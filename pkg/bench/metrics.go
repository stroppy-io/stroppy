package bench

import (
	"sync"
	"sync/atomic"
	"time"

	"github.com/stroppy-io/stroppy/v6/pkg/config"
	"github.com/stroppy-io/stroppy/v6/pkg/driver/insertprogress"
)

const (
	millisPerSecond = 1000.0
	percentScale    = 100.0
	medianP         = 0.5
	p90             = 0.9
	p95             = 0.95
	p99             = 0.99
)

var frameworkMetricNames = map[string]bool{
	"transactions_total":                true,
	"run_query_operations_total":        true,
	"run_query_errors_total":            true,
	"insert_rows_total":                 true,
	"load_recovered_rows_total":         true,
	"insert_progress_rows_total":        true,
	"insert_progress_rows_per_second":   true,
	"run_query_duration":                true,
	"insert_operations_total":           true,
	"insert_errors_total":               true,
	"insert_duration":                   true,
	"iteration_duration":                true,
	"iterations_total":                  true,
	"terminal_errors_total":             true,
	"failed_iterations_total":           true,
	"failed_queries_total":              true,
	"retry_attempts_total":              true,
	"tx_total_duration":                 true,
	"tx_commits_total":                  true,
	"tx_errors_total":                   true,
	"tx_queries_per_tx":                 true,
	"tps":                               true,
	"iterations_per_second":             true,
	"queries_per_second":                true,
	"measurement_seconds":               true,
	"successful_transactions_total":     true,
	"progress_ratio":                    true,
	"progress_elapsed_seconds":          true,
	"progress_step_elapsed_seconds":     true,
	"progress_current":                  true,
	"progress_total":                    true,
	"progress_source_ratio":             true,
	"progress_activity_elapsed_seconds": true,
	"progress_activity_active":          true,
	"progress_events_total":             true,
}

type txMetrics struct {
	mu         sync.Mutex
	registered atomic.Bool

	transactions      *metric
	queryOperations   *metric
	queryErrors       *metric
	insertRows        *metric
	loadRecoveredRows *metric
	progressRows      *metric
	progressRPS       *metric
	queryDuration     *metric
	insertOperations  *metric
	insertErrors      *metric
	insertDuration    *metric
	iterationDur      *metric
	iterations        *metric
	terminalErrors    *metric
	failedIterations  *metric
	failedQueries     *metric
	retryAttempts     *metric
	txTotalDuration   *metric
	txCommits         *metric
	txErrors          *metric
	txQueriesPerTx    *metric
	stepAttrs         attributeCache
	tableAttrs        attributeCache
	txAttrs           attributeCache
	errorAttrs        attributeCache
	progressAttrs     attributeCache
}

type attributeCache struct {
	values   sync.Map
	size     atomic.Int64
	overflow atomic.Pointer[metricAttributes]
}

type tableAttributeKey struct {
	step  string
	table string
}

type txAttributeKey struct {
	step      string
	action    string
	name      string
	isolation string
}

type progressAttributeKey struct {
	step, table, method, event, rowKind string
}

func (m *txMetrics) ensureRegistered(vu *VU) {
	if m.registered.Load() {
		return
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	if m.registered.Load() {
		return
	}

	r := vu.root.registry
	newMetric := func(name string, typ metricType) *metric {
		mm, err := r.NewMetric(name, typ)
		if err != nil {
			invalid("framework metric "+name, err)
		}

		return mm
	}

	m.transactions = newMetric("transactions_total", Counter)
	m.queryOperations = newMetric("run_query_operations_total", Counter)
	m.queryErrors = newMetric("run_query_errors_total", Counter)
	m.insertRows = newMetric("insert_rows_total", Counter)
	m.loadRecoveredRows = newMetric("load_recovered_rows_total", Counter)
	m.progressRows = newMetric("insert_progress_rows_total", Counter)
	m.progressRPS = newMetric("insert_progress_rows_per_second", Gauge)
	m.queryDuration = newMetric("run_query_duration", Trend)
	m.insertOperations = newMetric("insert_operations_total", Counter)
	m.insertErrors = newMetric("insert_errors_total", Counter)
	m.insertDuration = newMetric("insert_duration", Trend)
	m.iterationDur = newMetric("iteration_duration", Trend)
	m.iterations = newMetric("iterations_total", Counter)
	m.terminalErrors = newMetric("terminal_errors_total", Counter)
	m.failedIterations = newMetric("failed_iterations_total", Counter)
	m.failedQueries = newMetric("failed_queries_total", Counter)
	m.retryAttempts = newMetric("retry_attempts_total", Counter)
	m.txTotalDuration = newMetric("tx_total_duration", Trend)
	m.txCommits = newMetric("tx_commits_total", Counter)
	m.txErrors = newMetric("tx_errors_total", Counter)

	m.txQueriesPerTx = newMetric("tx_queries_per_tx", Trend)
	for _, metric := range []*metric{m.failedIterations, m.failedQueries, m.terminalErrors, m.retryAttempts} {
		m.emit(vu, metric, 0, metricAttributes{})
	}

	m.registered.Store(true)
}

func (m *txMetrics) emit(vu *VU, metric *metric, value float64, attrs metricAttributes) {
	if metric != nil {
		metric.addWriter(vu.Context(), value, attrs, vu.metricWriter)
	}
}

func overflowAttributes(cache *attributeCache) metricAttributes {
	if attrs := cache.overflow.Load(); attrs != nil {
		return *attrs
	}

	attrs := attributes("otel.metric.overflow", "true")
	if cache.overflow.CompareAndSwap(nil, &attrs) {
		return attrs
	}

	return *cache.overflow.Load()
}

func cachedAttributes[K comparable](cache *attributeCache, key K, tags ...string) metricAttributes {
	if cached, ok := cache.values.Load(key); ok {
		attrs, valid := cached.(metricAttributes)
		if valid {
			return attrs
		}
	}

	// Only cache misses need a heap-owned copy of the key.
	return storeAttributes(cache, key, tags...)
}

func storeAttributes(cache *attributeCache, key any, tags ...string) metricAttributes {
	if cache.size.Add(1) > metricCardinalityLimit {
		cache.size.Add(-1)

		return overflowAttributes(cache)
	}

	attrs := attributes(tags...)

	cached, loaded := cache.values.LoadOrStore(key, attrs)
	if loaded {
		cache.size.Add(-1)
	}

	result, valid := cached.(metricAttributes)
	if !valid {
		return attrs
	}

	return result
}

func (m *txMetrics) workerStepAttributes(vu *VU) metricAttributes {
	if vu.metricStepAttrs.set != nil {
		return vu.metricStepAttrs
	}

	return m.stepAttributes(vu.stepTag)
}

func (m *txMetrics) stepAttributes(step string) metricAttributes {
	if step == "" {
		return cachedAttributes(&m.stepAttrs, step)
	}

	return cachedAttributes(&m.stepAttrs, step, "step", step)
}

func (m *txMetrics) tableAttributes(step, table string) metricAttributes {
	key := tableAttributeKey{step: step, table: table}
	if step == "" {
		return cachedAttributes(&m.tableAttrs, key, "table_name", table)
	}

	return cachedAttributes(&m.tableAttrs, key, "step", step, "table_name", table)
}

func (m *txMetrics) txAttributes(step, action, name, isolation string) metricAttributes {
	key := txAttributeKey{
		step:      step,
		action:    action,
		name:      name,
		isolation: isolation,
	}

	return cachedAttributes(
		&m.txAttrs, key,
		"step", step,
		"tx_action", action,
		"tx_name", name,
		"tx_isolation", isolation,
	)
}

func (m *txMetrics) errorAttributes(group errorGroup) metricAttributes {
	return cachedAttributes(
		&m.errorAttrs,
		group,
		"operation", group.operation,
		"error_class", string(group.kind),
	)
}

func (m *txMetrics) progressAttributes(snapshot *insertprogress.Snapshot, step string) metricAttributes {
	key := progressAttributeKey{
		step: step, table: snapshot.Table, method: snapshot.Method,
		event: string(snapshot.Event), rowKind: snapshot.RowKind,
	}

	return cachedAttributes(
		&m.progressAttrs, key,
		"step", step,
		"table_name", snapshot.Table,
		"method", snapshot.Method,
		"event", string(snapshot.Event),
		"row_kind", snapshot.RowKind,
	)
}

func (m *txMetrics) recordQueryResult(vu *VU, elapsed time.Duration, queryErr error) {
	m.ensureRegistered(vu)
	attrs := m.workerStepAttributes(vu)
	m.emit(vu, m.queryOperations, 1, attrs)

	if queryErr != nil {
		m.emit(vu, m.queryErrors, 1, attrs)

		return
	}

	if window := vu.measurement(); window != nil {
		window.writer(vu.worker).queries.Add(1)
	}

	m.emit(vu, m.queryDuration, elapsed.Seconds()*millisPerSecond, attrs)
}

func (m *txMetrics) recordInsertResult(vu *VU, table string, elapsed time.Duration, insertErr error) {
	m.ensureRegistered(vu)

	if table == "" {
		table = "unknown"
	}

	attrs := m.tableAttributes(vu.stepTag, table)
	m.emit(vu, m.insertOperations, 1, attrs)

	if insertErr != nil {
		m.emit(vu, m.insertErrors, 1, attrs)

		return
	}

	m.emit(vu, m.insertDuration, elapsed.Seconds()*millisPerSecond, attrs)
}

func (m *txMetrics) recordIteration(vu *VU, elapsed time.Duration) {
	m.ensureRegistered(vu)
	attrs := m.workerStepAttributes(vu)
	m.emit(vu, m.iterationDur, elapsed.Seconds()*millisPerSecond, attrs)
	m.emit(vu, m.iterations, 1, attrs)
}

func (m *txMetrics) recordTerminalError(vu *VU, scope terminalErrorScope, group errorGroup) {
	m.ensureRegistered(vu)
	attrs := m.errorAttributes(group)
	m.emit(vu, m.terminalErrors, 1, attrs)

	switch scope {
	case terminalErrorIteration:
		m.emit(vu, m.failedIterations, 1, attrs)
	case terminalErrorQuery:
		m.emit(vu, m.failedQueries, 1, attrs)
	}
}

func (m *txMetrics) recordRetry(vu *VU) {
	m.ensureRegistered(vu)
	m.emit(vu, m.retryAttempts, 1, metricAttributes{})
}

func (m *txMetrics) recordTxEnd(
	vu *VU,
	action, name string,
	isolation config.TxIsolationLevel,
	elapsed time.Duration,
	queries int,
	committed bool,
) {
	m.ensureRegistered(vu)

	attrs := m.txAttributes(vu.stepTag, action, name, txIsolationName(isolation))
	if committed {
		m.emit(vu, m.txCommits, 1, attrs)
	} else {
		m.emit(vu, m.txErrors, 1, attrs)
	}

	m.emit(vu, m.txTotalDuration, elapsed.Seconds()*millisPerSecond, attrs)
	m.emit(vu, m.txQueriesPerTx, float64(queries), attrs)
}

func (m *txMetrics) recordInsertProgress(vu *VU, snapshot *insertprogress.Snapshot) {
	m.ensureRegistered(vu)

	attrs := m.progressAttributes(snapshot, vu.stepTag)
	if snapshot.DeltaRows > 0 {
		m.emit(vu, m.progressRows, float64(snapshot.DeltaRows), attrs)
	}

	m.emit(vu, m.progressRPS, snapshot.CurrentRowsPerSecond, attrs)
}

func (m *txMetrics) recordInsert(vu *VU, table string, rows int64) {
	m.ensureRegistered(vu)

	if table == "" {
		table = "unknown"
	}

	if rows < 0 {
		rows = 0
	}

	m.emit(
		vu,
		m.insertRows,
		float64(rows),
		m.tableAttributes(vu.stepTag, table),
	)
}

func (m *txMetrics) record(vu *VU, action, name string, isolation config.TxIsolationLevel) {
	m.ensureRegistered(vu)
	m.emit(
		vu,
		m.transactions,
		1,
		m.txAttributes(vu.stepTag, action, name, txIsolationName(isolation)),
	)
}

func txIsolationName(isolation config.TxIsolationLevel) string {
	switch isolation {
	case config.TxIsolationLevelUnspecified:
		return "db_default"
	case config.TxIsolationLevelReadUncommitted:
		return "read_uncommitted"
	case config.TxIsolationLevelReadCommitted:
		return "read_committed"
	case config.TxIsolationLevelRepeatableRead:
		return "repeatable_read"
	case config.TxIsolationLevelSerializable:
		return "serializable"
	case config.TxIsolationLevelConnectionOnly:
		return "conn"
	case config.TxIsolationLevelNone:
		return "none"
	default:
		return ""
	}
}
