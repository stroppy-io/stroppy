// Package tpch owns Stroppy's TPC-H implementation, tests, dialect SQL, and
// answer data. It loads eight tables through the canonical generator and runs
// q1–q22 once with §2.4 pinned defaults, and SF=1 answer validation
// (postgres only). Supports pg/mysql/pico/ydb/trino/impala dialect files; date
// bounds are precomputed for pico/ydb and rendered as DATE literals for
// trino/impala.
package tpch

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/stroppy-io/stroppy/v6/pkg/bench"
	"github.com/stroppy-io/stroppy/v6/pkg/bench/mpp"
	"github.com/stroppy-io/stroppy/v6/pkg/driver"
	"github.com/stroppy-io/stroppy/v6/pkg/driver/sqldriver"
	"github.com/stroppy-io/stroppy/v6/workloads/tpch/tpchgen"
)

var (
	errScaleFactorMustBePositive = errors.New("SCALE_FACTOR must be finite and positive")
	errPicodataLimitsDriver      = errors.New("picodata query limits require the picodata driver")
)

type workload struct {
	sql               *bench.SQL
	schema            *bench.SQL // sql, except on the MPP dialect where the schema has its own file
	driverType        bench.DriverTypeName
	isGP              bool
	isPicodata        bool
	needsEndDates     bool
	scaleFactor       float64
	loadWorkers       int
	loadOptions       bench.LoadOptions
	recovery          *bench.Load
	useUnlogged       bool
	ydbColumn         bool
	ydbStoreMode      string
	sqlFile           string
	queryOptions      string
	reportRows        string
	selectedMode      string
	modeLoadCompleted time.Time
	iceberg           icebergBenchmark

	params         map[string]map[string]any // final per-query params (end dates + q1 cutoff precomputed)
	m              map[string]*queryMetrics
	validation     validationReport
	streams        []queryStream
	refresh        *refreshState
	refreshMetrics map[string]*queryMetrics
	queryFailures  atomic.Bool
}

type queryMetrics struct {
	duration     *bench.HistogramHandle
	runs         *bench.CounterHandle
	errors       *bench.CounterHandle
	elapsedTotal *bench.CounterHandle
}

var Test = bench.Test{Name: "tpch/tx", Define: define, Source: publication("Test")}

func init() { bench.Register(Test) }
func define(d *bench.Def) error {
	selection, settings, err := selectStreams(d)
	if err != nil {
		return err
	}

	w := &workload{}
	d.Report.Contribute("tpch.validation", 1, w.validationContribution)
	d.Report.Contribute("tpch.streams", 1, w.streamContribution)
	d.Report.Render("tpch.streams", renderStreams)
	w.scaleFactor, _ = d.Param.Float64("scale-factor", 1, "TPC-H scale factor.")
	w.loadWorkers, _ = d.Param.Int("load-workers", 0, "Workers used to load each table.")
	w.useUnlogged, _ = d.Param.Bool("pg-unlogged", false, "Use unlogged tables while loading.")

	w.loadOptions = bench.LoadParameters(&d.Param)
	if err := w.loadOptions.Validate(); err != nil {
		return err
	}

	if w.loadOptions.ID != "" && w.useUnlogged {
		return fmt.Errorf("%w: durable load recovery cannot use pg-unlogged", bench.ErrLoadRecovery)
	}

	w.ydbStoreMode, _ = d.Param.String("ydb-store-mode", "column", "YDB table store mode.")

	w.sqlFile, _ = d.Param.String("sql-file", "", "SQL dialect file override.")
	w.reportRows, _ = d.Param.String("report-rows", "sample",
		"Retained query rows in performance-mode reports: sample caps evidence, full keeps every row.",
		bench.OneOf("sample", "full"))
	dialect, _ := d.Param.String("sql-dialect", "",
		"Built-in SQL dialect: pg, or gp for Greenplum-family MPP servers; empty selects by driver.",
		bench.OneOf("", "pg", mpp.Dialect))

	if math.IsNaN(w.scaleFactor) || math.IsInf(w.scaleFactor, 0) || w.scaleFactor <= 0 {
		return fmt.Errorf("%w, got %v", errScaleFactorMustBePositive, w.scaleFactor)
	}

	db := d.Drivers.Declare("default", bench.DriverConfig{})

	w.driverType = db.Kind()
	w.iceberg.parameters(d, w.driverType, w.scaleFactor, w.loadWorkers)

	if w.loadOptions.ID != "" {
		switch w.driverType {
		case bench.DriverPostgres, bench.DriverCRDB, bench.DriverMySQL:
		default:
			return fmt.Errorf("%w: durable load recovery supports PostgreSQL, CockroachDB and MySQL only", bench.ErrLoadRecovery)
		}

		if dialect == mpp.Dialect {
			return fmt.Errorf("%w: durable load recovery does not support MPP tables", bench.ErrLoadRecovery)
		}
	}

	dialectChoice, err := mpp.Select(mpp.Request{
		Dialect: dialect, Driver: w.driverType, OwnSchema: w.sqlFile != "", Unlogged: w.useUnlogged,
	})
	if err != nil {
		return err
	}

	w.useUnlogged = w.useUnlogged && w.driverType == bench.DriverPostgres
	w.ydbColumn = w.driverType == bench.DriverYDB && w.ydbStoreMode == "column"
	w.isPicodata = w.driverType == bench.DriverPicodata
	w.needsEndDates = w.isPicodata || w.driverType == bench.DriverYDB || queryOnlyDriver(w.driverType)

	if err := w.loadSQL(d, dialectChoice.GP()); err != nil {
		return err
	}

	if selection.mode != "legacy" {
		w.m = w.initMetrics(&d.Metrics)
		w.params = w.buildParams()
		w.refreshMetrics = declareRefreshMetrics(&d.Metrics)

		return w.executeMode(d, dialectChoice, selectMode(selection))
	}

	if err := w.prepareExecution(d, selection); err != nil {
		return err
	}

	return w.executeLegacyGraph(d, dialectChoice, selection, settings)
}

func (w *workload) executeLegacyGraph(
	d *bench.Def, dialectChoice *mpp.Selection, selection streamSelection, settings bench.RunSettings,
) error {
	g := d.Execution.Graph("tpch")

	var previous, setup []bench.NodeRef

	step := func(name string, action bench.Action, options ...bench.StepOption) bench.NodeRef {
		node := g.Node(name, dialectChoice.Step(action), options...).After(previous...)
		previous = []bench.NodeRef{node}
		setup = append(setup, node)

		return node
	}

	if queryOnlyDriver(w.driverType) {
		setup = w.queryOnlySetup(g, dialectChoice)
		if len(setup) > 0 {
			previous = []bench.NodeRef{setup[len(setup)-1]}
		}
	} else {
		for _, name := range []string{"drop_schema", "create_schema"} {
			section := sqlSection{w, name}
			step(name, section.Run)
		}

		if w.useUnlogged {
			section := sqlSection{w, "set_unlogged"}
			step(section.name, section.Run)
		}

		step("load_data", w.load)
		section := sqlSection{w, "create_indexes"}
		step(section.name, section.Run)

		if w.useUnlogged {
			loggedSection := sqlSection{w, "set_logged"}
			step(loggedSection.name, loggedSection.Run)
		}

		section = sqlSection{w, "analyze"}
		step(section.name, section.Run)
	}

	legacySetup := slices.Clone(setup)

	var (
		qualification bench.NodeRef
		legacy        []bench.NodeRef
	)

	switch {
	case !selection.enabled && queryOnlyDriver(w.driverType):
		legacy = append(legacy, step("workload", w.runQueries, settings.Policy()))
	case !selection.enabled:
		qualification = step("validate_answers", w.validate)
		legacy = append(legacy, qualification, step("workload", w.runQueries, settings.Policy()))
	case selection.refresh:
		legacy = w.declareRefreshStreams(g, dialectChoice, selection, previous)
	default:
		legacy = append(legacy, g.WorkerNode("workload", w.streamInitializer(dialectChoice),
			bench.OncePerWorker(selection.count), bench.RetainSession()).After(previous...))
	}

	g.Mode("legacy", "Preserve existing run and stream flags", append(legacySetup, legacy...)...)

	if !selection.enabled && !queryOnlyDriver(w.driverType) {
		g.Mode("qualification", "Qualification on unmodified data; no performance score",
			append(slices.Clone(legacySetup), qualification)...)
	}

	options := selectMode(selection)
	if !options.streamsExplicit {
		options.streams = max(1, minimumStreams(w.scaleFactor))
	}

	w.declarePerformanceModes(d, g, dialectChoice, options, legacySetup)

	return g.Run("legacy")
}

func (w *workload) prepareExecution(d *bench.Def, selection streamSelection) error {
	if err := w.iceberg.validate(w.driverType, selection.mode); err != nil {
		return err
	}

	w.m = w.initMetrics(&d.Metrics)

	w.params = w.buildParams()
	if err := w.prepareStreams(selection); err != nil {
		return err
	}

	return w.configureRefresh(d, selection)
}

func (w *workload) loadSQL(d *bench.Def, gp bool) error {
	motionRows, _ := d.Param.Uint64("pico-motion-row-max", 0,
		"Picodata per-query intermediate-row limit; 0 keeps the server setting.", bench.Max(uint64(1<<63-1)))
	opcodes, _ := d.Param.Uint64("pico-vdbe-opcode-max", 0,
		"Picodata per-query opcode limit; 0 keeps the server setting.", bench.Max(uint64(1<<63-1)))

	w.queryOptions = picodataQueryOptions(motionRows, opcodes)
	if w.queryOptions != "" && w.driverType != bench.DriverPicodata {
		return errPicodataLimitsDriver
	}

	var err error
	if w.sqlFile != "" {
		w.sql, err = d.Queries.Override(w.sqlFile)
	} else {
		w.sql, err = d.Queries.Load(files, sqlFile(w.driverType, ""))
	}

	if err != nil {
		return err
	}

	w.schema = w.sql

	w.isGP = gp
	if gp {
		w.schema, err = d.Queries.Load(files, "schema.gp.sql")
	}

	if w.driverType == bench.DriverImpala && w.sqlFile == "" {
		w.schema, err = d.Queries.Load(files, "schema.impala.sql")
	}

	return err
}

type sqlSection struct {
	workload *workload
	name     string
}

func (w *workload) queryOnlySetup(g *bench.Graph, dialect *mpp.Selection) []bench.NodeRef {
	if w.driverType != bench.DriverImpala {
		return nil
	}

	create := g.Node("create_schema", dialect.Step(sqlSection{w, "create_schema"}.Run))
	refresh := g.Node("refresh_schema", dialect.Step(w.refreshSchema)).After(create)

	return []bench.NodeRef{create, refresh}
}

func (w *workload) refreshSchema(ctx context.Context, b *bench.Bench) error {
	for _, table := range tpchTables {
		if w.sqlFile == "" {
			rows, err := b.RawRows(ctx, "SHOW CREATE TABLE "+table, nil)
			if err != nil {
				return err
			}

			if err := validateImpalaRegistration(table, fmt.Sprint(rows)); err != nil {
				return err
			}
		}

		if err := b.Exec(ctx, "REFRESH "+table, nil); err != nil {
			return fmt.Errorf("refresh %s: %w", table, err)
		}
	}

	return nil
}

func validateImpalaRegistration(table, ddl string) error {
	if !strings.Contains(strings.ToUpper(ddl), "STORED AS ICEBERG") {
		return fmt.Errorf("%w: %s must be registered as an Iceberg catalog table", errS3Schema, table)
	}

	if !strings.Contains(ddl, "'iceberg.catalog'='tpch_rest'") ||
		!strings.Contains(ddl, "'iceberg.table_identifier'='tpch."+table+"'") {
		return fmt.Errorf("%w: %s must be registered against tpch_rest as tpch.%s",
			errS3Schema, table, table)
	}

	return nil
}

func (s sqlSection) Run(ctx context.Context, b *bench.Bench) error {
	if s.workload.loadOptions.ID != "" && s.name == "drop_schema" {
		return nil
	}

	if s.workload.loadOptions.Resume && s.name == "create_schema" {
		return nil
	}

	if s.workload.recovery != nil && (s.name == "create_indexes" || s.name == "analyze") {
		if err := s.workload.recovery.Finalize(ctx, s.name, s.workload.schema.Section(s.name)); err != nil {
			return err
		}

		if s.name == "analyze" {
			return s.workload.recovery.Ready(ctx)
		}

		return nil
	}

	section := s.name
	if section == "create_schema" && s.workload.ydbColumn {
		section = "create_schema_column"
	}

	names := s.workload.schema.Names(section)
	for i, q := range s.workload.schema.Section(section) {
		started := time.Now()
		if err := b.Exec(ctx, q, nil); err != nil {
			return fmt.Errorf("%s: statement %d (%q), driver %s, elapsed %s: %w",
				section, i+1, names[i], b.DriverTypeName(), time.Since(started), err)
		}
	}

	return nil
}

func (w *workload) load(ctx context.Context, b *bench.Bench) error {
	if w.loadOptions.ID != "" {
		return w.recoverLoad(ctx, b)
	}

	total := float64(len(tpchTables))
	for index, table := range tpchTables {
		b.Progress(ctx, bench.ProgressUpdate{Activity: table, Unit: "tables", Current: float64(index), Total: &total})

		source, err := tpchgen.NewBatchSource(table, w.scaleFactor)
		if err != nil {
			return err
		}

		if _, err = b.Insert(ctx, table, source, bench.LoadWorkers(max(w.loadWorkers, 1))); err != nil {
			return err
		}
	}

	return nil
}

func (w *workload) validate(ctx context.Context, b *bench.Bench) error {
	w.validation = validateAnswers(ctx, b, w.sql, w.params, w.scaleFactor, w.driverType)

	return nil
}

// initMetrics wires the per-query duration/counters (22 × 4).
func (w *workload) initMetrics(b *bench.MetricDeclarations) map[string]*queryMetrics {
	m := make(map[string]*queryMetrics, len(queryNames))
	for _, name := range queryNames {
		m[name] = &queryMetrics{
			duration:     b.Histogram("tpch_" + name + "_duration"),
			runs:         b.Counter("tpch_" + name + "_runs"),
			errors:       b.Counter("tpch_" + name + "_errors"),
			elapsedTotal: b.Counter("tpch_" + name + "_elapsed_total"),
		}
	}

	return m
}

// buildParams assembles per-query params: base §2.4 values, with pico/ydb and
// query-only end dates plus the q1 picodata shipdate_cutoff precomputed once.
func (w *workload) buildParams() map[string]map[string]any {
	return w.prepareParams(queryParams(w.scaleFactor))
}

func (w *workload) queryContext(ctx context.Context) context.Context {
	if literalParamsDriver(w.driverType) {
		return driver.WithLiteralSQL(ctx)
	}

	return ctx
}

func (w *workload) prepareParams(base map[string]map[string]any) map[string]map[string]any {
	params := make(map[string]map[string]any, len(queryNames))

	for _, name := range queryNames {
		p := map[string]any{}
		for k, v := range base[name] {
			p[k] = v
		}

		p = withEndDates(p, w.needsEndDates)
		if name == "q1" && (w.isPicodata || literalParamsDriver(w.driverType)) {
			delta, _ := p["delta"].(int)
			p["shipdate_cutoff"] = shiftDate("1998-12-01", -delta, 0, 0)
		}

		if body, ok := w.queryBody(name); ok {
			p = sqldriver.ReferencedArgs(body, p)
		}

		params[name] = p
	}

	return params
}

func (w *workload) queryBody(name string) (string, bool) {
	if w.sql == nil {
		return "", false
	}

	body, ok := w.sql.Query(name, "body")
	if !ok {
		return "", false
	}

	if w.queryOptions != "" {
		body = picodataSQL(body, w.queryOptions)
	}

	return body, true
}

// runQueries executes q1..q22 once each with pinned defaults, draining rows and
// recording per-query timing/error metrics. Rows are discarded (throughput pass).
func (w *workload) runQueries(ctx context.Context, b *bench.Bench) error {
	lg := b.Log
	total := 0.0

	for _, name := range queryNames {
		if _, ok := w.sql.Query(name, "body"); ok {
			total++
		}
	}

	finished := 0.0

	for _, name := range queryNames {
		body, ok := w.queryBody(name)
		if !ok {
			lg.Info("query skipped", "query", name)

			continue
		}

		b.Progress(ctx, bench.ProgressUpdate{Activity: name, Unit: "queries", Current: finished, Total: &total})

		start := time.Now()

		args := w.params[name]

		body, args, renderErr := w.queryArgs(body, args)
		if renderErr != nil {
			return renderErr
		}

		queryCtx := w.queryContext(ctx)

		_, err := b.RawRows(queryCtx, body, args)
		elapsed := time.Since(start).Milliseconds()
		finished++
		b.Progress(ctx, bench.ProgressUpdate{Activity: name, Unit: "queries", Current: finished, Total: &total})
		w.recordAttempt(ctx, name, float64(elapsed), err != nil)

		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}

			b.RecordError(name, err)

			continue
		}

		lg.Info("query completed", "query", name, "milliseconds", elapsed)
	}

	return nil
}

func (w *workload) recordAttempt(ctx context.Context, name string, elapsedMs float64, failed bool) {
	qm := w.m[name]
	if qm == nil {
		return
	}

	qm.runs.Add(ctx, 1)
	qm.duration.Record(ctx, elapsedMs)
	qm.elapsedTotal.Add(ctx, elapsedMs)

	if failed {
		qm.errors.Add(ctx, 1)
	}
}

func (*workload) Teardown(_ context.Context, b *bench.Bench) error {
	return nil
}
