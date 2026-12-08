// Package tpcc owns Stroppy's TPC-C implementation, tests, and dialect SQL. It
// runs five transactions as ordered DML steps inside driver transactions, with
// 45/43/4/4/4 mix, full population, and §1.3.1 validation. PostgreSQL,
// MySQL, Picodata, and YDB dialect branches are supported.
package tpcc

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/stroppy-io/stroppy/v6/pkg/bench"
)

var txNames = []string{"new_order", "payment", "order_status", "delivery", "stock_level"}

var (
	errWarmupExecutor            = errors.New("tpcc: warmup requires constant-vus executor")
	errHistoryExhausted          = errors.New("history ID space exhausted")
	errProcsDriverUnsupported    = errors.New("tpcc/procs needs stored procedures; use tpcc/tx for this driver")
	errSQLSelectorsConflict      = errors.New("tpcc: sql-dialect and sql-file cannot be combined")
	errPicodataAllocationMissing = errors.New("tpcc: Picodata SQL requires workload_tx_new_order/allocate_order_id")
	errDistrictNotFound          = errors.New("new_order: district not found")
	errNewOrderCustomerMissing   = errors.New("new_order: customer not found")
	errNewOrderWarehouseMissing  = errors.New("new_order: warehouse not found")
	errItemNotFound              = errors.New("new_order: item not found")
	errNewOrderStockMissing      = errors.New("new_order: stock not found")

	// errRollbackSentinel marks the spec-mandated invalid-item rollback: the
	// transaction rolls back on a bogus item id and is reported as success.
	// isRollbackSentinel matches this value and the equivalent server-side raise.
	errRollbackSentinel = errors.New("tpcc_rollback:item_not_found")

	errPaymentNoCustomers     = errors.New("payment: no customers match c_last")
	errPaymentByNameNoRow     = errors.New("payment: by-name SELECT returned no row")
	errPaymentCustomerMissing = errors.New("payment: customer not found")
	errPaymentWarehouseMiss   = errors.New("payment: warehouse not found")
	errPaymentDistrictMiss    = errors.New("payment: district not found")
)

type workload struct {
	sql     *bench.SQL
	variant string // "tx" (DML steps) or "procs" (stored procedures)

	driverType     bench.DriverTypeName
	iso            bench.TxIsolationName
	isPicodata     bool
	isYdb          bool
	hasReturning   bool
	pacing         bool
	pgUnlogged     bool
	retryAttempts  int
	sqlFile        string
	loadWorkers    int
	loadOptions    bench.LoadOptions
	recovery       *bench.Load
	recoveryActive sync.Once
	recoveryErr    error

	warehouses       int64
	warehouseStart   int64
	wIDMax           int64
	loadItems        bool
	spreadWarehouses bool

	m *metrics

	measureStart    time.Time
	measureEnd      time.Time
	measureDuration time.Duration
	steady          *steady
	warmup          time.Duration

	approximationOnce          sync.Once
	historyOnce                sync.Once
	historyID                  atomic.Int64
	historyErr                 error
	vuStates                   []*vuState
	strict                     *terminalModel
	pace                       *pacing
	terminalPopulationMismatch bool
}

type metrics struct {
	newOrderTotal, paymentTotal, orderStatusTotal, deliveryTotal, stockLevelTotal *bench.CounterHandle
	rollbackDecided, rollbackDone                                                 *bench.CounterHandle
	paymentRemote, paymentByname, paymentBc                                       *bench.CounterHandle
	orderStatusByname                                                             *bench.CounterHandle
	remoteLineTotal, remoteLineRemote                                             *bench.CounterHandle
	retryAttempts, populationRetryAttempts                                        *bench.CounterHandle
	durations                                                                     map[string]*bench.HistogramHandle
}

var (
	Tx    = bench.Test{Name: "tpcc/tx", Define: defineTx, Source: publication("Tx")}
	Procs = bench.Test{Name: "tpcc/procs", Define: defineProcs, Source: publication("Procs")}
)

func init()                          { bench.Register(Tx); bench.Register(Procs) }
func defineTx(d *bench.Def) error    { return define(d, "tx") }
func defineProcs(d *bench.Def) error { return define(d, "procs") }

// procsDriverSupported reports whether the asset this driver resolves to carries
// stored procedures. Only the engines whose own dialect omits them are refused; the
// borrowing engines, and the recording and noop drivers used in tests, resolve to
// pg.sql and can describe the variant even though they never run it.
//
// TiDB was missing from this check and was accepted, then panicked on the first
// missing-procedure query after the load had already run.
func procsDriverSupported(dt bench.DriverTypeName) bool {
	switch dt {
	case bench.DriverPicodata, bench.DriverYDB, bench.DriverTiDB:
		return false
	default:
		return true
	}
}

//nolint:funlen,cyclop,gocognit // workload options and ordered phases stay visible.
func define(d *bench.Def, variant string) error {
	settings := bench.RunParameters(&d.Param, bench.RunDefaults{})
	w := &workload{variant: variant, vuStates: make([]*vuState, settings.Workers)}
	d.Report.Contribute("tpcc.compliance", 1, w.complianceContribution)
	d.Report.Render("tpcc.compliance", renderCompliance)
	warehouses, _ := d.Param.Int(
		"scale-factor",
		1,
		"Number of warehouses.",
		bench.Aliases("warehouses"),
	)
	w.warehouses = int64(max(warehouses, 1))
	w.terminalPopulationMismatch = int64(settings.Workers)/districtsPerWarehouse != w.warehouses ||
		settings.Workers%districtsPerWarehouse != 0
	start, _ := d.Param.Int("warehouse-start", 1, "First warehouse ID.")
	w.warehouseStart = int64(start)
	w.wIDMax = w.warehouseStart + w.warehouses - 1
	w.loadItems, _ = d.Param.Bool(
		"load-items",
		w.warehouseStart == 1,
		"Load shared item table.",
		bench.DerivedDefault("true when warehouse-start is 1"),
	)
	w.spreadWarehouses, _ = d.Param.Bool(
		"spread-warehouses", false,
		"Choose a home warehouse uniformly for each transaction; not fixed-terminal TPC-C.",
	)

	w.warmup, _ = d.Param.Duration(
		"warmup", 0, "Unmeasured traffic duration before the workload step.", bench.Min(time.Duration(0)),
	)
	if w.warmup > 0 && settings.Executor != "constant-vus" {
		return errWarmupExecutor
	}

	w.pacing, _ = d.Param.Bool("pacing", false, "Apply keying and think times.")
	w.retryAttempts, _ = d.Param.Int("retry-attempts", 3, "Maximum transaction attempts.")
	w.pgUnlogged, _ = d.Param.Bool("pg-unlogged", false, "Use unlogged tables while loading.")
	iso, _ := d.Param.String("tx-isolation", "", "Transaction isolation override.")
	w.sqlFile, _ = d.Param.String("sql-file", "", "SQL dialect file override.")

	dialect, _ := d.Param.String("sql-dialect", "", "Built-in SQL dialect; empty selects by driver.",
		bench.OneOf("", "pg", "mysql", "pico", "ydb", "ydb_no_indexes", "tidb", "crdb", "crdb24"))
	if dialect != "" && w.sqlFile != "" {
		return errSQLSelectorsConflict
	}

	w.loadWorkers, _ = d.Param.Int("load-workers", 1, "Workers used to load each table.")
	w.loadWorkers = max(w.loadWorkers, 1)

	w.loadOptions = bench.LoadParameters(&d.Param)
	if err := w.loadOptions.Validate(); err != nil {
		return err
	}

	if w.loadOptions.ID != "" && w.pgUnlogged {
		return fmt.Errorf("%w: durable load recovery cannot use pg-unlogged", bench.ErrLoadRecovery)
	}

	db := d.Drivers.Declare("default", bench.DriverConfig{})

	w.driverType = db.Kind()
	if w.loadOptions.ID != "" {
		switch w.driverType {
		case bench.DriverPostgres, bench.DriverCRDB, bench.DriverMySQL:
		default:
			return fmt.Errorf("%w: durable load recovery supports PostgreSQL, CockroachDB and MySQL only", bench.ErrLoadRecovery)
		}
	}

	w.iso = db.ResolveIsolation(bench.TxIsolationName(iso), resolveIsolation(w.driverType, ""))

	var err error

	switch {
	case w.sqlFile != "":
		w.sql, err = d.Queries.Override(w.sqlFile)
	case dialect != "":
		w.sql, err = loadEmbeddedSQL(dialect)
	default:
		w.sql, err = d.Queries.Load(files, sqlFile(w.driverType, ""))
	}

	if err != nil {
		return err
	}

	w.isPicodata = w.driverType == bench.DriverPicodata
	if err := w.validateSQL(); err != nil {
		return err
	}

	w.isYdb = w.driverType == bench.DriverYDB
	w.hasReturning = w.driverType == bench.DriverPostgres || w.driverType == bench.DriverYDB

	if err := w.defineTerminals(d, settings); err != nil {
		return err
	}

	w.m = w.initMetrics(&d.Metrics)
	w.initPacing(&d.Metrics, settings.Workers)
	g := d.Execution.Graph("tpcc")

	var previous []bench.NodeRef

	step := func(name string, action bench.Action, options ...bench.StepOption) bench.NodeRef {
		node := g.Node(name, action, options...).After(previous...)
		previous = []bench.NodeRef{node}

		return node
	}

	for _, name := range []string{"drop_schema", "create_schema"} {
		section := sqlSection{workload: w, name: name}
		step(name, section.Run)
	}

	if variant == "procs" {
		section := sqlSection{workload: w, name: "create_procedures"}
		step(section.name, section.Run)

		if w.strict != nil {
			terminalSection := sqlSection{workload: w, name: "create_terminal_procedures"}
			step(terminalSection.name, terminalSection.Run)
		}
	}

	unlogged := w.pgUnlogged && w.driverType == bench.DriverPostgres
	if unlogged {
		section := sqlSection{workload: w, name: "set_unlogged"}
		step(section.name, section.Run)
	}

	step("load_data", w.load)
	section := sqlSection{workload: w, name: "create_indexes"}
	step(section.name, section.Run)

	if unlogged {
		loggedSection := sqlSection{workload: w, name: "set_logged"}
		step(loggedSection.name, loggedSection.Run)
	}

	for _, name := range []string{"create_foreign_keys", "analyze"} {
		nextSection := sqlSection{workload: w, name: name}
		step(name, nextSection.Run)
	}

	step("validate_population", w.validate)

	if w.strict != nil {
		return w.runTerminalGraph(g, step, settings)
	}

	if w.warmup > 0 {
		step("warmup", w.Iterate,
			bench.ConstantWorkers(settings.Workers, w.warmup, settings.Drain))
	}

	if settings.Executor == "constant-vus" {
		w.measureDuration = settings.Duration
	}

	step("workload", w.Iterate, settings.Policy()).Before(func() {
		w.measureStart = time.Now()
		if w.pace != nil {
			end := time.Time{}
			if w.measureDuration > 0 {
				end = w.measureStart.Add(w.measureDuration)
			}

			w.pace.window(w.measureStart, end)
		}

		w.steady = w.initSteady()
	}).AfterResult(func(bench.Result) { w.measureEnd = time.Now() })

	return g.Run("")
}
func (w *workload) Name() string { return "tpcc/" + w.variant }

type sqlSection struct {
	workload *workload
	name     string
}

func (s sqlSection) Run(ctx context.Context, b *bench.Bench) error {
	if s.workload.loadOptions.ID != "" && s.name == "drop_schema" {
		return nil
	}

	creating := s.name == "create_schema" || s.name == "create_procedures" || s.name == "create_terminal_procedures"
	if s.workload.loadOptions.Resume && creating {
		return nil
	}

	finalizing := s.name == "create_indexes" || s.name == "create_foreign_keys" || s.name == "analyze"
	if s.workload.recovery != nil && finalizing {
		return s.workload.recovery.Finalize(ctx, s.name, s.workload.sql.Section(s.name))
	}

	names := s.workload.sql.Names(s.name)
	for i, q := range s.workload.sql.Section(s.name) {
		if s.name == "create_schema" {
			q = s.workload.renderDDL(q)
		}

		started := time.Now()
		if err := b.Exec(ctx, q, nil); err != nil {
			return fmt.Errorf("%s: statement %d (%q), driver %s, elapsed %s: %w",
				s.name, i+1, names[i], b.DriverTypeName(), time.Since(started), err)
		}
	}

	return nil
}

func (w *workload) load(ctx context.Context, b *bench.Bench) error {
	if w.loadOptions.ID != "" {
		return w.recoverLoad(ctx, b)
	}

	return w.loadData(ctx, b, time.Now().UTC().Unix()/86400)
}

func (w *workload) validate(ctx context.Context, b *bench.Bench) error {
	err := validatePopulation(
		ctx,
		b,
		w.warehouses,
		w.warehouseStart,
		w.wIDMax,
		w.retryAttempts,
		w.m.populationRetryAttempts,
	)
	if err == nil && w.recovery != nil {
		return w.recovery.Ready(ctx)
	}

	return err
}

func (w *workload) retryOptions(ctx context.Context) bench.RetryOptions {
	return bench.RetryOptions{
		MaxAttempts: w.retryAttempts,
		OnRetry:     func(int, error, bench.RetryDecision) { w.m.retryAttempts.Add(ctx, 1) },
	}
}

// renderDDL expands the ydb.sql {partition_keys}/{partition_count} tablet-split
// placeholders from the warehouse range (one tablet per warehouse in
// [warehouseStart, wIDMax]). No-op on dialects whose SQL lacks the tokens.
func (w *workload) renderDDL(s string) string {
	if !strings.Contains(s, "{partition_") {
		return s
	}

	var keys string
	if w.warehouses <= 1 {
		keys = "(" + strconv.FormatInt(w.warehouseStart+1, 10) + ")"
	} else {
		parts := make([]string, 0, w.warehouses)
		for i := w.warehouseStart + 1; i <= w.wIDMax; i++ {
			parts = append(parts, "("+strconv.FormatInt(i, 10)+")")
		}

		keys = strings.Join(parts, ", ")
	}

	count := strconv.FormatInt(max(w.warehouses, 1), 10)
	s = strings.ReplaceAll(s, "{partition_keys}", keys)

	return strings.ReplaceAll(s, "{partition_count}", count)
}

// initSteady allocates the paced steady-state tracker, or nil for unpaced runs.
func (w *workload) initSteady() *steady {
	if !w.pacing {
		return nil
	}

	return newSteady(w.measureStart, steadySlotWidth, steadySlotCount)
}

// initMetrics wires the per-transaction counters and duration trends.
func (w *workload) initMetrics(b *bench.MetricDeclarations) *metrics {
	durations := make(map[string]*bench.HistogramHandle, len(txNames))
	for _, name := range txNames {
		durations[name] = b.Histogram("tpcc_"+name+"_duration",
			bench.LabelValues("phase", "warmup", "measurement", "drain"),
			bench.LabelValues("outcome", "success", "error", "canceled"))
	}

	return &metrics{
		newOrderTotal:           b.Counter("tpcc_new_order_total"),
		paymentTotal:            b.Counter("tpcc_payment_total"),
		orderStatusTotal:        b.Counter("tpcc_order_status_total"),
		deliveryTotal:           b.Counter("tpcc_delivery_total"),
		stockLevelTotal:         b.Counter("tpcc_stock_level_total"),
		rollbackDecided:         b.Counter("tpcc_rollback_decided"),
		rollbackDone:            b.Counter("tpcc_rollback_done"),
		paymentRemote:           b.Counter("tpcc_payment_remote"),
		paymentByname:           b.Counter("tpcc_payment_byname"),
		paymentBc:               b.Counter("tpcc_payment_bc"),
		orderStatusByname:       b.Counter("tpcc_order_status_byname"),
		remoteLineTotal:         b.Counter("tpcc_remote_line_total"),
		remoteLineRemote:        b.Counter("tpcc_remote_line_remote"),
		retryAttempts:           b.Counter("tpcc_retry_attempts"),
		populationRetryAttempts: b.Counter("tpcc_population_retry_attempts"),
		durations:               durations,
	}
}

// loadData loads warehouse, district, customer, item, stock, orders,
// order_line, and new_order through typed insert requests.
func (w *workload) loadData(ctx context.Context, b *bench.Bench, loadDays int64) error {
	total := 7.0
	if w.loadItems {
		total++
	}

	finished := 0.0

	load := func(ctx context.Context, b *bench.Bench, request *insertRequest) (*bench.InsertResult, error) {
		b.Progress(ctx, bench.ProgressUpdate{Activity: request.Table, Unit: "tables", Current: finished, Total: &total})

		result, err := insertRows(ctx, b, request)
		if err == nil {
			finished++
		}

		return result, err
	}
	if _, err := load(
		ctx,
		b,
		warehouseRequest(w.warehouses, w.warehouseStart, w.loadWorkers),
	); err != nil {
		return err
	}

	if _, err := load(
		ctx,
		b,
		districtRequest(w.warehouses, w.warehouseStart, w.loadWorkers),
	); err != nil {
		return err
	}

	if _, err := load(
		ctx,
		b,
		customerRequest(w.warehouses, w.warehouseStart, loadDays, w.loadWorkers),
	); err != nil {
		return err
	}

	if w.loadItems {
		if _, err := load(ctx, b, itemRequest(w.loadWorkers)); err != nil {
			return err
		}
	}

	if _, err := load(
		ctx,
		b,
		stockRequest(w.warehouses, w.warehouseStart, w.loadWorkers),
	); err != nil {
		return err
	}

	if _, err := load(
		ctx,
		b,
		ordersRequest(w.warehouses, w.warehouseStart, loadDays, w.loadWorkers),
	); err != nil {
		return err
	}

	if _, err := load(
		ctx,
		b,
		orderLineRequest(w.warehouses, w.warehouseStart, loadDays, w.loadWorkers),
	); err != nil {
		return err
	}

	if _, err := load(
		ctx,
		b,
		newOrderRequest(w.warehouses, w.warehouseStart, w.loadWorkers),
	); err != nil {
		return err
	}

	return nil
}

func (w *workload) Iterate(ctx context.Context, b *bench.Bench) error {
	if err := w.activateLoad(ctx, b); err != nil {
		return bench.Fatal(err)
	}

	if w.isPicodata {
		w.approximationOnce.Do(func() {
			b.Log.Warn("Picodata tpcc/tx is a non-transactional approximation, not compliant TPC-C; " +
				"failed operations can leave partial writes and unused order IDs, and stock updates are not isolated")
		})
	}

	if err := w.initializeHistory(ctx, b); err != nil {
		return bench.Fatal(err)
	}
	//nolint:gosec // worker is nonnegative and bounded by allocated worker state.
	vs := w.vuState(uint64(b.Worker()+1), w.warehouseStart, w.warehouses)
	if w.spreadWarehouses {
		vs.homeWID = vs.warehouseStart + vs.homeWh.Int64N(vs.warehouses)
	}

	idx := weightedPick(vs.picker, txWeights)
	name := txNames[idx]

	return w.runPaced(ctx, b, vs, name, func() error {
		if w.variant == "procs" {
			return w.iterateProcs(ctx, b, vs, idx)
		}

		switch idx {
		case 0:
			return w.newOrder(ctx, b, vs)
		case 1:
			return w.payment(ctx, b, vs)
		case 2:
			return w.orderStatus(ctx, b, vs)
		case 3:
			return w.delivery(ctx, b, vs)
		default:
			return w.stockLevel(ctx, b, vs)
		}
	})
}

func (w *workload) runPaced(
	ctx context.Context, b *bench.Bench, vs *vuState, name string, operation func() error,
) error {
	if w.pacing {
		if err := w.pacedWait(ctx, name, 0, float64(keyingTime[name])); err != nil {
			return err
		}
	}

	started := time.Now()

	err := b.LogicalOperation(operation)
	if w.pace != nil {
		w.pace.response(transactionIndex(name), vs.homeWID, started, time.Now(), errors.Join(err, ctx.Err()))
	}

	phase := w.completionPhase()
	if w.m != nil {
		w.m.durations[name].Record(ctx, float64(time.Since(started).Milliseconds()),
			bench.LabelValue("phase", phase), bench.LabelValue("outcome", operationOutcome(ctx, err)))
	}

	if err == nil && ctx.Err() == nil && name == "new_order" && phase == "measurement" {
		w.recordSteady()
	}

	if !w.pacing || bench.IsFatalError(err) || ctx.Err() != nil ||
		errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}

	// Thinking is terminal idle time, not part of the completed operation.
	_ = w.pacedWait(ctx, name, 1, thinkTime(vs.picker, thinkTimeMean[name]))

	return err
}

func (w *workload) completionPhase() string {
	if w.measureStart.IsZero() {
		return "warmup"
	}

	if w.measureDuration > 0 && time.Since(w.measureStart) >= w.measureDuration {
		return "drain"
	}

	return "measurement"
}

func operationOutcome(ctx context.Context, err error) string {
	if ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return "canceled"
	}

	if err != nil {
		return "error"
	}

	return "success"
}

func (w *workload) Teardown(context.Context, *bench.Bench) error {
	w.measureEnd = time.Now()

	return nil
}

// recordSteady buckets a New-Order completion into the paced steady-state time
// series, for the report's 3σ spread check. No-op on unpaced runs.
func (w *workload) recordSteady() {
	if w.steady != nil {
		w.steady.record(time.Now())
	}
}

// q fetches one named query, panicking on a missing section/query (a schema drift).
func (w *workload) q(section, name string) string {
	s, ok := w.sql.Query(section, name)
	if !ok {
		panic(fmt.Sprintf("tpcc: missing query %s/%s", section, name))
	}

	return s
}

// --- new_order ---

func (w *workload) newOrder(ctx context.Context, b *bench.Bench, vs *vuState) error {
	w.m.newOrderTotal.Add(ctx, 1)

	wID := vs.homeWID
	dID := vs.ri(vs.noDID, 1, districtsPerWarehouse)
	cID := vs.nurand(vs.noCID, 1023, 1, customersPerDistrict, vs.noCIDSalt)
	olCnt := vs.ri(vs.noOlCnt, 5, 15)

	lineIID := make([]int64, olCnt)
	lineQty := make([]int64, olCnt)
	lineSupply := make([]int64, olCnt)
	allLocal := int64(1)

	for i := range olCnt {
		lineIID[i] = vs.nurand(vs.noItem, 8191, 1, items, vs.noItemSalt)
		lineQty[i] = vs.ri(vs.noQty, 1, 10)

		w.m.remoteLineTotal.Add(ctx, 1)

		if w.warehouses > 1 && vs.ri(vs.noRemoteLine, 1, 100) <= 1 {
			w.m.remoteLineRemote.Add(ctx, 1)

			lineSupply[i] = vs.pickRemoteWh()
			allLocal = 0
		} else {
			lineSupply[i] = wID
		}
	}

	forceRollback := vs.ri(vs.noRollback, 1, 100) <= 1 && w.iso != bench.IsoNone
	if forceRollback {
		w.m.rollbackDecided.Add(ctx, 1)

		lineIID[olCnt-1] = items + 1 // nonexistent item → sentinel rollback
	}

	if err := b.Retry(ctx, w.retryOptions(ctx), func() error {
		tx, err := b.Begin(ctx, bench.BeginOpts{Isolation: w.iso, Name: "new_order"})
		if err != nil {
			return err
		}

		if err := w.newOrderBody(ctx, tx, wID, dID, cID, olCnt, allLocal,
			lineIID, lineQty, lineSupply, forceRollback); err != nil {
			return finishNewOrder(err, tx.Rollback(ctx))
		}

		return tx.Commit(ctx)
	}); err != nil {
		return err
	}

	return nil
}

// finishNewOrder maps a new-order body error and its rollback error to the
// transaction result. The spec-mandated invalid-item rollback (sentinel body
// error) counts as success only when the rollback completed; any rollback error
// is propagated so an unknown transaction outcome is never reported as success.
func finishNewOrder(bodyErr, rollbackErr error) error {
	if rollbackErr != nil {
		if isRollbackSentinel(bodyErr) {
			return fmt.Errorf("new_order: rollback after spec rollback: %w", rollbackErr)
		}

		return errors.Join(bodyErr, rollbackErr)
	}

	if isRollbackSentinel(bodyErr) {
		return nil
	}

	return bodyErr
}

//nolint:gocognit,gocyclo,cyclop,funlen,maintidx // TPC-C spec transaction; complexity is inherent to the spec.
func (w *workload) newOrderBody(
	ctx context.Context, tx *bench.Tx,
	wID, dID, cID, olCnt, allLocal int64,
	lineIID, lineQty, lineSupply []int64,
	forceRollback bool,
) error {
	custRow, err := tx.RawRow(ctx, w.q("workload_tx_new_order", "get_customer"), map[string]any{
		"c_id": cID, "d_id": dID, "w_id": wID,
	})
	if err != nil {
		return err
	}

	if custRow == nil {
		return fmt.Errorf("%w: (%d,%d,%d)", errNewOrderCustomerMissing, wID, dID, cID)
	}

	whRow, err := tx.RawRow(
		ctx,
		w.q("workload_tx_new_order", "get_warehouse"),
		map[string]any{"w_id": wID},
	)
	if err != nil {
		return err
	}

	if whRow == nil {
		return fmt.Errorf("%w: %d", errNewOrderWarehouseMissing, wID)
	}

	districtQuery := "get_district"
	if w.isPicodata {
		districtQuery = "allocate_order_id"
	}

	distRow, err := tx.RawRow(ctx, w.q("workload_tx_new_order", districtQuery), map[string]any{
		"d_id": dID, "w_id": wID,
	})
	if err != nil {
		return err
	}

	if distRow == nil {
		return fmt.Errorf("%w: (%d,%d)", errDistrictNotFound, wID, dID)
	}

	oID := toInt64(distRow[0])

	if !w.isPicodata {
		if err := tx.Exec(ctx, w.q("workload_tx_new_order", "update_district"), map[string]any{
			"d_id": dID, "w_id": wID,
		}); err != nil {
			return err
		}
	}

	if err := tx.Exec(ctx, w.q("workload_tx_new_order", "insert_order"), map[string]any{
		"o_id": oID, "d_id": dID, "w_id": wID, "c_id": cID,
		"ol_cnt": olCnt, "all_local": allLocal,
	}); err != nil {
		return err
	}

	if err := tx.Exec(ctx, w.q("workload_tx_new_order", "insert_new_order"), map[string]any{
		"o_id": oID, "d_id": dID, "w_id": wID,
	}); err != nil {
		return err
	}

	// Batch item read (IN list).
	uniqueIDs := uniqueInt64s(lineIID)

	itemRows, err := w.batchRead(
		ctx,
		tx,
		"workload_tx_new_order",
		"get_items_batch",
		"{item_ids}",
		wID,
		uniqueIDs,
		true,
	)
	if err != nil {
		return err
	}

	itemMap := map[int64][]any{}
	for _, r := range itemRows {
		itemMap[toInt64(r[0])] = r
	}

	if forceRollback && !itemMapHas(itemMap, lineIID[olCnt-1]) {
		for _, iid := range lineIID[:olCnt-1] {
			if !itemMapHas(itemMap, iid) {
				return fmt.Errorf("%w: %d", errItemNotFound, iid)
			}
		}

		w.m.rollbackDone.Add(ctx, 1)

		return errRollbackSentinel
	}

	// Batch stock read, grouped by supply warehouse.
	type stockKey struct{ wh, iid int64 }

	stockMap := map[stockKey][]any{}
	stockByWh := map[int64]map[int64]struct{}{}

	for i, iid := range lineIID {
		if !itemMapHas(itemMap, iid) {
			continue
		}

		sw := lineSupply[i]
		if stockByWh[sw] == nil {
			stockByWh[sw] = map[int64]struct{}{}
		}

		stockByWh[sw][iid] = struct{}{}
	}

	for sw, iids := range stockByWh {
		ids := make([]int64, 0, len(iids))
		for iid := range iids {
			ids = append(ids, iid)
		}

		rows, err := w.batchRead(
			ctx,
			tx,
			"workload_tx_new_order",
			"get_stocks_batch",
			"{item_ids}",
			sw,
			ids,
			false,
		)
		if err != nil {
			return err
		}

		for _, r := range rows {
			stockMap[stockKey{sw, toInt64(r[0])}] = r
		}
	}

	for olNumber := int64(1); olNumber <= olCnt; olNumber++ {
		iid := lineIID[olNumber-1]
		olQuantity := lineQty[olNumber-1]
		supplyWID := lineSupply[olNumber-1]

		itemRow, ok := itemMap[iid]
		if !ok {
			return fmt.Errorf("%w: %d", errItemNotFound, iid)
		}

		iPrice := toFloat64(itemRow[1])

		stockRow, ok := stockMap[stockKey{supplyWID, iid}]
		if !ok {
			return fmt.Errorf("%w: (%d,%d)", errNewOrderStockMissing, supplyWID, iid)
		}

		sQuantityOld := toInt64(stockRow[1])
		distCol := int(dID) + 2

		distInfo := ""
		if distCol < len(stockRow) {
			distInfo = toStr(stockRow[distCol])
		}

		newQuantity := sQuantityOld - olQuantity
		if newQuantity < 10 {
			newQuantity += 91
		}

		stockRow[1] = newQuantity // in-tx cache mutation for duplicate (wh,iid) pairs

		remoteCnt := int64(0)
		if supplyWID != wID {
			remoteCnt = 1
		}

		if err := tx.Exec(ctx, w.q("workload_tx_new_order", "update_stock"), map[string]any{
			"quantity": newQuantity, "ol_quantity": olQuantity,
			"remote_cnt": remoteCnt, "i_id": iid, "w_id": supplyWID,
		}); err != nil {
			return err
		}

		amount := math.Round(float64(olQuantity)*iPrice*100) / 100
		if err := tx.Exec(ctx, w.q("workload_tx_new_order", "insert_order_line"), map[string]any{
			"o_id": oID, "d_id": dID, "w_id": wID, "ol_number": olNumber,
			"i_id": iid, "supply_w_id": supplyWID, "quantity": olQuantity,
			"amount": amount, "dist_info": distInfo,
		}); err != nil {
			return err
		}
	}

	return nil
}

// batchRead issues a get_items_batch / get_stocks_batch query whose {item_ids}
// placeholder is either client-interpolated (pg/mysql/pico) or bound as a list (ydb).
func (w *workload) batchRead(
	ctx context.Context, tx *bench.Tx,
	section, query, placeholder string,
	wID int64, ids []int64, isItem bool,
) ([][]any, error) {
	tmpl := w.q(section, query)
	if w.isYdb {
		args := map[string]any{"item_ids": idsToIntAny(ids)}
		if !isItem {
			args["w_id"] = wID // stock query scopes by s_w_id; item query is global
		}

		return tx.RawRows(ctx, tmpl, args)
	}

	rendered := strings.ReplaceAll(tmpl, placeholder, joinInt64s(ids))
	if isItem {
		return tx.RawRows(ctx, rendered, nil) // get_items_batch has no :w_id
	}

	return tx.RawRows(ctx, rendered, map[string]any{"w_id": wID})
}

// --- payment ---

//nolint:gocognit,cyclop // TPC-C spec transaction; complexity is inherent to the spec.
func (w *workload) payment(ctx context.Context, b *bench.Bench, vs *vuState) error {
	w.m.paymentTotal.Add(ctx, 1)

	wID := vs.homeWID
	dID := vs.ri(vs.payDID, 1, districtsPerWarehouse)
	amount := vs.rf(vs.payHAmount, 1, 5000)
	hData := vs.ascii(vs.payHData, 12, 24)

	hID, err := vs.nextHid()
	if err != nil {
		return err
	}

	isRemote := w.warehouses > 1 && vs.ri(vs.payRemote, 1, 100) <= 15
	if isRemote {
		w.m.paymentRemote.Add(ctx, 1)
	}

	cWID := wID
	if isRemote {
		cWID = vs.pickRemoteWh()
	}

	cDID := dID
	if isRemote {
		cDID = vs.ri(vs.payCDID, 1, districtsPerWarehouse)
	}

	isByName := vs.ri(vs.payByName, 1, 100) <= 60

	var cLastPick string
	if isByName {
		cLastPick = cLast(int(vs.nurand(vs.nurand255, 255, 0, 999, vs.nurand255Salt)))
	}

	cIDPick := vs.nurand(vs.payCID, 1023, 1, customersPerDistrict, vs.payCIDSalt) // always drained

	var wasBC bool

	err = b.Retry(ctx, w.retryOptions(ctx), func() error {
		wasBC = false

		return b.BeginTx(ctx, bench.BeginOpts{Isolation: w.iso, Name: "payment"}, func(tx *bench.Tx) error {
			wName, err := w.paymentUpdateWarehouse(ctx, tx, wID, amount)
			if err != nil {
				return err
			}

			dName, err := w.paymentUpdateDistrict(ctx, tx, wID, dID, amount)
			if err != nil {
				return err
			}

			var (
				cID               int64
				cCredit, cDataOld string
			)

			if isByName { //nolint:nestif // TPC-C by-name customer lookup branch
				cnt, err := tx.QueryValue[any](ctx, w.q("workload_tx_payment", "count_customers_by_name"), map[string]any{
					"w_id": cWID, "d_id": cDID, "c_last": cLastPick,
				})
				if err != nil {
					return err
				}

				nameCount := toInt64(cnt)
				if nameCount == 0 {
					return fmt.Errorf(
						"%w=%q in (%d,%d)",
						errPaymentNoCustomers,
						cLastPick,
						cWID,
						cDID,
					)
				}

				offset := (nameCount - 1) / 2

				nameRow, err := w.customerByName(
					ctx,
					tx,
					"workload_tx_payment",
					cWID,
					cDID,
					cLastPick,
					offset,
				)
				if err != nil {
					return err
				}

				if nameRow == nil {
					return fmt.Errorf("%w for c_last=%q", errPaymentByNameNoRow, cLastPick)
				}

				cID = toInt64(nameRow[0])
				cCredit = strings.TrimSpace(toStr(nameRow[10]))
				cDataOld = toStr(nameRow[15])
			} else {
				cID = cIDPick

				custRow, err := tx.RawRow(ctx, w.q("workload_tx_payment", "get_customer_by_id"), map[string]any{
					"w_id": cWID, "d_id": cDID, "c_id": cID,
				})
				if err != nil {
					return err
				}

				if custRow == nil {
					return fmt.Errorf("%w: %d", errPaymentCustomerMissing, cID)
				}

				cCredit = strings.TrimSpace(toStr(custRow[9]))
				cDataOld = toStr(custRow[14])
			}

			if cCredit == "BC" {
				cDataNew := fmt.Sprintf(
					"%d %d %d %d %d %s|%s",
					cID,
					cDID,
					cWID,
					dID,
					wID,
					fmtAmount(amount),
					cDataOld,
				)
				if len(cDataNew) > 500 {
					cDataNew = cDataNew[:500]
				}

				if err := tx.Exec(ctx, w.q("workload_tx_payment", "update_customer_bc"), map[string]any{
					"w_id": cWID, "d_id": cDID, "c_id": cID,
					"amount": amount, "c_data_new": cDataNew,
				}); err != nil {
					return err
				}

				wasBC = true
			} else {
				if err := tx.Exec(ctx, w.q("workload_tx_payment", "update_customer"), map[string]any{
					"w_id": cWID, "d_id": cDID, "c_id": cID, "amount": amount,
				}); err != nil {
					return err
				}
			}

			hDataFull := wName + "    " + dName
			if len(hDataFull) > 24 {
				hDataFull = hDataFull[:24]
			}

			if hDataFull == "" {
				hDataFull = hData
			}

			return tx.Exec(ctx, w.q("workload_tx_payment", "insert_history"), map[string]any{
				"h_id": hID, "h_c_id": cID, "h_c_d_id": cDID, "h_c_w_id": cWID,
				"h_d_id": dID, "h_w_id": wID, "h_amount": amount, "h_data": hDataFull,
			})
		})
	})

	if isByName {
		w.m.paymentByname.Add(ctx, 1)
	}

	if wasBC {
		w.m.paymentBc.Add(ctx, 1)
	}

	return err
}

func (w *workload) paymentUpdateWarehouse(
	ctx context.Context, tx *bench.Tx, wID int64, amount float64,
) (string, error) {
	if w.hasReturning {
		row, err := tx.RawRow(ctx, w.q("workload_tx_payment", "update_get_warehouse"), map[string]any{
			"w_id": wID, "amount": amount,
		})
		if err != nil {
			return "", err
		}

		if row == nil {
			return "", fmt.Errorf("%w: %d", errPaymentWarehouseMiss, wID)
		}

		return toStr(row[0]), nil
	}

	if err := tx.Exec(ctx, w.q("workload_tx_payment", "update_warehouse"), map[string]any{
		"w_id": wID, "amount": amount,
	}); err != nil {
		return "", err
	}

	row, err := tx.RawRow(
		ctx,
		w.q("workload_tx_payment", "get_warehouse"),
		map[string]any{"w_id": wID},
	)
	if err != nil {
		return "", err
	}

	if row == nil {
		return "", fmt.Errorf("%w: %d", errPaymentWarehouseMiss, wID)
	}

	return toStr(row[0]), nil
}

func (w *workload) paymentUpdateDistrict(
	ctx context.Context, tx *bench.Tx, wID, dID int64, amount float64,
) (string, error) {
	if w.hasReturning {
		row, err := tx.RawRow(ctx, w.q("workload_tx_payment", "update_get_district"), map[string]any{
			"w_id": wID, "d_id": dID, "amount": amount,
		})
		if err != nil {
			return "", err
		}

		if row == nil {
			return "", fmt.Errorf("%w: (%d,%d)", errPaymentDistrictMiss, wID, dID)
		}

		return toStr(row[0]), nil
	}

	if err := tx.Exec(ctx, w.q("workload_tx_payment", "update_district"), map[string]any{
		"w_id": wID, "d_id": dID, "amount": amount,
	}); err != nil {
		return "", err
	}

	row, err := tx.RawRow(
		ctx,
		w.q("workload_tx_payment", "get_district"),
		map[string]any{"w_id": wID, "d_id": dID},
	)
	if err != nil {
		return "", err
	}

	if row == nil {
		return "", fmt.Errorf("%w: (%d,%d)", errPaymentDistrictMiss, wID, dID)
	}

	return toStr(row[0]), nil
}

// customerByName resolves the median customer by c_last. Picodata has no OFFSET, so
// it fetches all rows and picks the median client-side; other drivers use :offset.
func (w *workload) customerByName(
	ctx context.Context, tx *bench.Tx, section string,
	wID, dID int64, cLast string, offset int64,
) ([]any, error) {
	if w.isPicodata {
		rows, err := tx.RawRows(ctx, w.q(section, "get_customer_by_name"), map[string]any{
			"w_id": wID, "d_id": dID, "c_last": cLast,
		})
		if err != nil {
			return nil, err
		}

		if int(offset) >= len(rows) {
			return nil, nil
		}

		return rows[offset], nil
	}

	return tx.RawRow(ctx, w.q(section, "get_customer_by_name"), map[string]any{
		"w_id": wID, "d_id": dID, "c_last": cLast, "offset": offset,
	})
}

// --- order_status (read-only) ---

//nolint:gocognit // TPC-C spec transaction; complexity is inherent to the spec.
func (w *workload) orderStatus(ctx context.Context, b *bench.Bench, vs *vuState) error {
	w.m.orderStatusTotal.Add(ctx, 1)

	wID := vs.homeWID
	dID := vs.ri(vs.osDID, 1, districtsPerWarehouse)
	cIDPick := vs.nurand(vs.osCID, 1023, 1, customersPerDistrict, vs.osCIDSalt)
	isByName := vs.ri(vs.osByName, 1, 100) <= 60

	var cLastPick string
	if isByName {
		cLastPick = cLast(int(vs.nurand(vs.nurand255, 255, 0, 999, vs.nurand255Salt)))
	}

	bynameObserved := false
	err := b.Retry(ctx, w.retryOptions(ctx), func() error {
		bynameObserved = false

		return b.BeginTx(ctx, bench.BeginOpts{Isolation: w.iso, Name: "order_status"}, func(tx *bench.Tx) error {
			var cID int64

			if isByName { //nolint:nestif // TPC-C by-name customer lookup branch
				cnt, err := tx.QueryValue[any](ctx, w.q("workload_tx_order_status", "count_customers_by_name"), map[string]any{
					"w_id": wID, "d_id": dID, "c_last": cLastPick,
				})
				if err != nil {
					return err
				}

				if toInt64(cnt) == 0 {
					return nil
				}

				offset := (toInt64(cnt) - 1) / 2

				nameRow, err := w.customerByName(
					ctx,
					tx,
					"workload_tx_order_status",
					wID,
					dID,
					cLastPick,
					offset,
				)
				if err != nil {
					return err
				}

				if nameRow == nil {
					return nil
				}

				cID = toInt64(nameRow[len(nameRow)-1])
				bynameObserved = true
			} else {
				cID = cIDPick

				custRow, err := tx.RawRow(ctx, w.q("workload_tx_order_status", "get_customer_by_id"), map[string]any{
					"c_id": cID, "d_id": dID, "w_id": wID,
				})
				if err != nil {
					return err
				}

				if custRow == nil {
					return nil
				}
			}

			lastRow, err := tx.RawRow(ctx, w.q("workload_tx_order_status", "get_last_order"), map[string]any{
				"d_id": dID, "w_id": wID, "c_id": cID,
			})
			if err != nil {
				return err
			}

			if lastRow == nil {
				return nil
			}

			oID := toInt64(lastRow[0])
			_, err = tx.RawRows(ctx, w.q("workload_tx_order_status", "get_order_lines"), map[string]any{
				"o_id": oID, "d_id": dID, "w_id": wID,
			})

			return err
		})
	})

	if bynameObserved {
		w.m.orderStatusByname.Add(ctx, 1)
	}

	return err
}

// --- delivery ---

func (w *workload) delivery(ctx context.Context, b *bench.Bench, vs *vuState) error {
	w.m.deliveryTotal.Add(ctx, 1)

	wID := vs.homeWID
	carrierID := vs.ri(vs.dCarrier, 1, 10)

	_, err := w.deliverOrders(ctx, b, wID, carrierID)

	return err
}

//nolint:gocognit // TPC-C spec transaction; complexity is inherent to the spec.
func (w *workload) deliverOrders(ctx context.Context, b *bench.Bench, wID, carrierID int64) ([]deliveredOrder, error) {
	var delivered []deliveredOrder

	err := b.Retry(ctx, w.retryOptions(ctx), func() error {
		delivered = nil

		return b.BeginTx(ctx, bench.BeginOpts{Isolation: w.iso, Name: "delivery"}, func(tx *bench.Tx) error {
			for dID := int64(1); dID <= districtsPerWarehouse; dID++ {
				minRow, err := tx.RawRow(ctx, w.q("workload_tx_delivery", "get_min_new_order"), map[string]any{
					"d_id": dID, "w_id": wID,
				})
				if err != nil {
					return err
				}

				if len(minRow) == 0 || minRow[0] == nil {
					continue
				}

				oID := toInt64(minRow[0])
				if err := tx.Exec(ctx, w.q("workload_tx_delivery", "delete_new_order"), map[string]any{
					"o_id": oID, "d_id": dID, "w_id": wID,
				}); err != nil {
					return err
				}

				orderRow, err := tx.RawRow(ctx, w.q("workload_tx_delivery", "get_order"), map[string]any{
					"o_id": oID, "d_id": dID, "w_id": wID,
				})
				if err != nil {
					return err
				}

				if orderRow == nil {
					continue
				}

				cID := toInt64(orderRow[0])

				if err := tx.Exec(ctx, w.q("workload_tx_delivery", "update_order"), map[string]any{
					"carrier_id": carrierID, "o_id": oID, "d_id": dID, "w_id": wID,
				}); err != nil {
					return err
				}

				if err := tx.Exec(ctx, w.q("workload_tx_delivery", "update_order_line"), map[string]any{
					"o_id": oID, "d_id": dID, "w_id": wID,
				}); err != nil {
					return err
				}

				sumRow, err := tx.RawRow(ctx, w.q("workload_tx_delivery", "get_order_line_amount"), map[string]any{
					"o_id": oID, "d_id": dID, "w_id": wID,
				})
				if err != nil {
					return err
				}

				olTotal := int64(0)
				if len(sumRow) > 0 && sumRow[0] != nil {
					olTotal = toInt64(sumRow[0])
				}

				if err := tx.Exec(ctx, w.q("workload_tx_delivery", "update_customer"), map[string]any{
					"amount": olTotal, "c_id": cID, "d_id": dID, "w_id": wID,
				}); err != nil {
					return err
				}

				delivered = append(delivered, deliveredOrder{District: dID, Order: oID})
			}

			return nil
		})
	})
	if err != nil {
		return nil, err
	}

	return delivered, nil
}

// --- stock_level (read-only) ---

//nolint:gocognit // TPC-C spec transaction; complexity is inherent to the spec.
func (w *workload) stockLevel(ctx context.Context, b *bench.Bench, vs *vuState) error {
	w.m.stockLevelTotal.Add(ctx, 1)

	wID := vs.homeWID
	dID := vs.stockDistrict()
	threshold := vs.ri(vs.slThreshold, 10, 20)

	return b.Retry(ctx, w.retryOptions(ctx), func() error {
		return b.BeginTx(ctx, bench.BeginOpts{Isolation: w.iso, Name: "stock_level"}, func(tx *bench.Tx) error {
			nextOIDv, err := tx.QueryValue[any](ctx, w.q("workload_tx_stock_level", "get_district"), map[string]any{
				"w_id": wID, "d_id": dID,
			})
			if err != nil {
				return err
			}

			if nextOIDv == nil {
				return nil
			}

			nextOID := toInt64(nextOIDv)

			olRows, err := tx.RawRows(ctx, w.q("workload_tx_stock_level", "get_window_items"), map[string]any{
				"w_id": wID, "d_id": dID,
				"min_o_id": nextOID - 20, "next_o_id": nextOID,
			})
			if err != nil {
				return err
			}

			if len(olRows) == 0 {
				return nil
			}

			ids := make([]int64, 0, len(olRows))
			for _, r := range olRows {
				if len(r) > 0 && r[0] != nil {
					ids = append(ids, toInt64(r[0]))
				}
			}

			if len(ids) == 0 {
				return nil
			}

			tmpl := w.q("workload_tx_stock_level", "stock_count_in")
			if w.isYdb {
				_, err = tx.QueryValue[any](ctx, tmpl, map[string]any{
					"w_id": wID, "threshold": threshold, "ids": idsToIntAny(ids),
				})

				return err
			}

			rendered := strings.ReplaceAll(tmpl, "{ids}", joinInt64s(ids))
			_, err = tx.QueryValue[any](
				ctx,
				rendered,
				map[string]any{"w_id": wID, "threshold": threshold},
			)

			return err
		})
	})
}

func (w *workload) initializeHistory(ctx context.Context, b *bench.Bench) error {
	w.historyOnce.Do(func() {
		row, err := b.RawRow(ctx, "SELECT COALESCE(MAX(h_id), 0) FROM history", nil)
		if err != nil {
			w.historyErr = fmt.Errorf("initialize history IDs: %w", err)

			return
		}

		var last int64
		if len(row) > 0 {
			last = toInt64(row[0])
		}

		if last == math.MaxInt64 {
			w.historyErr = errHistoryExhausted

			return
		}

		w.historyID.Store(max(last, 0))
	})

	return w.historyErr
}

// --- per-VU state + tx-time generators ---

type vuState struct {
	homeWID        int64
	warehouses     int64
	warehouseStart int64

	picker *rand.Rand
	homeWh *rand.Rand

	noDID, noOlCnt, noQty, noRemoteLine, noRollback *rand.Rand
	noCID, noItem                                   *rand.Rand
	noCIDSalt, noItemSalt                           uint64

	payDID, payCDID, payHAmount, payHData, payRemote, payByName *rand.Rand
	payCID                                                      *rand.Rand
	payCIDSalt                                                  uint64

	osDID, osByName *rand.Rand
	osCID           *rand.Rand
	osCIDSalt       uint64

	dCarrier *rand.Rand

	slDID, slThreshold *rand.Rand
	stockDID           int64

	nurand255     *rand.Rand
	nurand255Salt uint64
	remoteWh      *rand.Rand

	hid *atomic.Int64
}

func (w *workload) vuState(vuid uint64, warehouseStart, warehouses int64) *vuState {
	if w.vuStates[vuid-1] != nil {
		return w.vuStates[vuid-1]
	}

	newRand := func(slot string) *rand.Rand {
		s := seedOf(slot, vuid)

		return rand.New(rand.NewPCG(s, s)) //nolint:gosec // G404: workload data RNG, cryptographic strength not required
	}
	vs := &vuState{
		homeWID:        warehouseStart + (int64(vuid)-1)%warehouses, //nolint:gosec // G115: scale-bound, no overflow
		warehouses:     warehouses,
		warehouseStart: warehouseStart,
		picker:         newRand("picker"),
		homeWh:         newRand("home.warehouse"),
		noDID:          newRand("neword.d_id"),
		noCID:          newRand("neword.c_id"),
		noOlCnt:        newRand("neword.ol_cnt"),
		noItem:         newRand("neword.item_id"),
		noQty:          newRand("neword.quantity"),
		noRemoteLine:   newRand("neword.remote_line"),
		noRollback:     newRand("neword.rollback"),
		payDID:         newRand("payment.d_id"),
		payCDID:        newRand("payment.c_d_id"),
		payCID:         newRand("payment.c_id"),
		payHAmount:     newRand("payment.h_amount"),
		payHData:       newRand("payment.h_data"),
		payRemote:      newRand("payment.remote"),
		payByName:      newRand("payment.byname"),
		osDID:          newRand("ostat.d_id"),
		osCID:          newRand("ostat.c_id"),
		osByName:       newRand("ostat.byname"),
		dCarrier:       newRand("delivery.o_carrier_id"),
		slDID:          newRand("slev.d_id"),
		slThreshold:    newRand("slev.threshold"),
		nurand255:      newRand("nurand255"),
		remoteWh:       newRand("remoteWh"),
		noCIDSalt:      seedOf("neword.c_id", vuid),
		noItemSalt:     seedOf("neword.item_id", vuid),
		payCIDSalt:     seedOf("payment.c_id", vuid),
		osCIDSalt:      seedOf("ostat.c_id", vuid),
		nurand255Salt:  seedOf("nurand255", vuid),
	}
	vs.hid = &w.historyID
	w.vuStates[vuid-1] = vs

	return vs
}

func (v *vuState) nextHid() (int64, error) {
	for {
		last := v.hid.Load()
		if last == math.MaxInt64 {
			return 0, bench.Fatal(errHistoryExhausted)
		}

		if v.hid.CompareAndSwap(last, last+1) {
			return last + 1, nil
		}
	}
}

// pickRemoteWh returns a uniform warehouse other than homeWID (only when W>1).
// It draws from [1, W-1], shifts into the global warehouse range, and skips homeWID.
func (v *vuState) pickRemoteWh() int64 {
	alt := v.ri(v.remoteWh, 1, int(v.warehouses-1)) + v.warehouseStart - 1
	if alt >= v.homeWID {
		alt++
	}

	return alt
}

// ri draws a uniform int in [lo,hi].
func (v *vuState) ri(r *rand.Rand, lo, hi int) int64 { return int64(r.IntN(hi-lo+1) + lo) }

// rf draws a uniform float in [lo,hi).
func (v *vuState) rf(r *rand.Rand, lo, hi float64) float64 { return lo + r.Float64()*(hi-lo) }

// ascii draws a random [min,max]-length ASCII string over [a-zA-Z].
func (v *vuState) ascii(r *rand.Rand, minLen, maxLen int) string {
	n := v.ri(r, minLen, maxLen)

	const alphabet = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ"

	b := make([]byte, n)
	for i := range b {
		b[i] = alphabet[r.IntN(len(alphabet))]
	}

	return string(b)
}

// nurand is the §2.1.6 non-uniform draw (helpers.go), wrapped here as a method.
func (v *vuState) nurand(r *rand.Rand, paramA, lo, hi int, cSalt uint64) int64 {
	return int64(nurand(r, paramA, lo, hi, cSalt))
}

// --- helpers ---

func itemMapHas(m map[int64][]any, iid int64) bool {
	_, ok := m[iid]

	return ok
}

func uniqueInt64s(in []int64) []int64 {
	seen := map[int64]struct{}{}

	out := make([]int64, 0, len(in))
	for _, v := range in {
		if _, ok := seen[v]; !ok {
			seen[v] = struct{}{}
			out = append(out, v)
		}
	}

	return out
}

func joinInt64s(in []int64) string {
	var b strings.Builder

	for i, v := range in {
		if i > 0 {
			b.WriteByte(',')
		}

		fmt.Fprintf(&b, "%d", v)
	}

	return b.String()
}

func idsToIntAny(in []int64) []any {
	out := make([]any, len(in))
	for i, v := range in {
		out[i] = v
	}

	return out
}

func toStr(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case []byte:
		return string(x)
	case nil:
		return ""
	default:
		return fmt.Sprint(v)
	}
}

func fmtAmount(amount float64) string {
	// Keep the transaction amount at the schema's two-decimal scale.
	return fmt.Sprintf("%.2f", amount)
}

func sleepSeconds(ctx context.Context, s float64) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	if s <= 0 {
		return nil
	}

	timer := time.NewTimer(time.Duration(s * float64(time.Second)))
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return ctx.Err()
	}
}

// thinkTime draws a negative-exponential delay truncated at 10× the mean.
func thinkTime(r *rand.Rand, mean float64) float64 {
	if mean <= 0 {
		return 0
	}

	t := -math.Log(1-r.Float64()) * mean
	if capVal := 10 * mean; t > capVal {
		t = capVal
	}

	return t
}

// seedOf mirrors tpcc_common.seedOf: a per-VU, per-slot offset so concurrent VUs
// draw independent sequences.
func seedOf(slot string, vuid uint64) uint64 {
	var h uint32
	for _, c := range slot {
		h = h*131 + uint32(c) //nolint:gosec // G115: value bounded by scale factor, no overflow path
	}

	return (vuid * 0x9e3779b9) ^ uint64(h)
}
