package tpcds

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/stroppy-io/stroppy/v6/pkg/bench"
	"github.com/stroppy-io/stroppy/v6/pkg/bench/mpp"
	"github.com/stroppy-io/stroppy/v6/workloads/tpcds/dsqgen"
	"github.com/stroppy-io/stroppy/v6/workloads/tpcds/tpcdsgen"
)

var (
	// errCockroachUnsupported refuses TPC-DS on CockroachDB at define time rather than
	// failing eleven queries into a run that has already loaded its data. CRDB does not
	// implement ROLLUP, CUBE or GROUPING SETS (crdb#46280), and 11 of the 103 query
	// bodies use them — exactly the 11 that fail. Its bare ANALYZE is a smaller second
	// blocker, one an asset could fix; the queries cannot be.
	errCockroachUnsupported = errors.New("[tpcds] CockroachDB does not implement ROLLUP/CUBE/GROUPING SETS " +
		"(crdb#46280), which 11 of the 103 queries use, so TPC-DS is not supported there")
	errMariaDBDriver             = errors.New("sql-dialect mariadb requires the mysql driver")
	errScaleFactorMustBePositive = errors.New("SCALE_FACTOR must be positive")
	errQueryBenchmarkConflict    = errors.New("tpcds: --benchmark and --query-benchmark are mutually exclusive")
	errQueryBenchmarkOptions     = errors.New("tpcds: query benchmark needs built-in query assets, " +
		"generated streams, and no explicit --query-stream")
	errS3Driver = errors.New("[tpcds] the s3 driver only writes files; " +
		"load with tpcds/s3 and run queries with trino or impala")
	errUnknownDialect              = errors.New("dsqgen: unknown dialect")
	errSchemaDDL                   = errors.New("tpcds: malformed schema DDL")
	errSourceRows                  = errors.New("tpcds: source rows not visible")
	errIncompleteQuerySet          = errors.New("tpcds: generated query set is incomplete")
	errGeneratedStreamsUnsupported = errors.New("[tpcds] this driver runs the baked query set (power test) only; " +
		"STREAMS>1 and QUERY_STREAM need the in-process generator, which renders a complete " +
		"99-query set for postgres, mysql, yugabyte, tidb, trino, impala and ydb only")
)

type workload struct {
	schemaSQL  *bench.SQL
	querySQL   *bench.SQL
	driver     bench.DriverTypeName
	ydbColumn  bool
	sqlDialect string

	scaleFactor   float64
	loadWorkers   int
	loadReport    string
	loader        s3Workload
	useUnlogged   bool
	ydbStoreMode  string
	schemaFile    string
	sqlFile       string
	validateForce bool

	throughput bool
	streams    int
	seed       int64
	genStream  int // QUERY_STREAM value (<0 = unset → baked)

	validation       validationReport
	metrics          map[string]*queryMetrics
	benchmark        *benchmarkState
	maintenanceSQL   *bench.SQL
	stagingID        string
	maintenanceClaim int64
	maintenanceReset bool

	queryBenchmark   bool
	queryPerf        *queryPerfState
	queryRepetitions int
	queryCacheState  string
	queryWarmup      bool
	queryDatasetID   string
	queryS3StatsURL  string
}

type namedQuery struct {
	name string
	sql  string
}

var Test = bench.Test{Name: "tpcds", Define: define, Source: publication("Test")}

func init() { bench.Register(Test) }

// tpcdsSupported reports whether TPC-DS can run on dt at all.
//
// CockroachDB cannot: it does not implement ROLLUP, CUBE or GROUPING SETS (its issue
// #46280), and eleven of the 103 query bodies use one of them. Nothing an asset can do
// changes that, so the workload refuses at define time instead of failing mid-run.
// S3 is insert-only and cannot execute the schema or query steps; tpcds/s3 generates
// the data and a query engine reads it.
func tpcdsSupported(dt bench.DriverTypeName) bool {
	return dt != bench.DriverCRDB && dt != bench.DriverS3
}

//nolint:gocognit,cyclop,funlen // query choices precede schema-changing actions.
func define(d *bench.Def) error {
	settings := bench.RunParameters(&d.Param, bench.RunDefaults{})
	w := &workload{}
	benchmark, benchmarkInfo := d.Param.Bool("benchmark", false,
		"Run load, power, two throughput tests and data maintenance; report QphDS@SF.")

	queryBenchmark, _ := d.Param.Bool("query-benchmark", false,
		"Measure power and throughput queries on preloaded data; report query latency and rates only.")
	w.queryBenchmark = queryBenchmark
	w.queryRepetitions, _ = d.Param.Int("query-repetitions", 1,
		"Repeat each power or throughput stream this many times.", bench.Min(1))
	w.queryCacheState, _ = d.Param.String("cache-state", "unspecified",
		"Recorded engine cache state: cold, warm, or unspecified.", bench.OneOf("cold", "warm", "unspecified"))
	w.queryWarmup, _ = d.Param.Bool("query-warmup", false,
		"Run the power query stream once before measurement and discard its timings.")
	w.queryDatasetID, _ = d.Param.String("dataset-id", "",
		"Opaque dataset identifier recorded with the query benchmark report.")
	w.queryS3StatsURL, _ = d.Param.String("s3-metrics-url", "",
		"Optional S3 proxy stats URL; per-phase request and byte deltas are attached to the query report.")

	mode, modeInfo := d.Param.String("mode", "legacy", "Execution graph mode; legacy preserves benchmark selection.",
		bench.OneOf("legacy", "queries", "benchmark"))
	if modeInfo.Explicit() && mode != "legacy" {
		if benchmarkInfo.Explicit() && benchmark != (mode == "benchmark") {
			return errBenchmarkOptions
		}

		benchmark = mode == "benchmark"
	}

	if benchmark && queryBenchmark {
		return errQueryBenchmarkConflict
	}

	refreshSet, refreshInfo := d.Param.Int64("refresh-set", 1,
		"First maintenance set; required when continuing existing data.", bench.Min(int64(1)))
	streamDefault := benchmarkStreamDefault(benchmark || queryBenchmark)

	d.Report.Contribute("tpcds.validation", 1, w.validationContribution)
	w.scaleFactor, _ = d.Param.Float64("scale-factor", 1, "TPC-DS scale factor.")
	w.loadWorkers, _ = d.Param.Int("load-workers", 0, "Workers used to load each table.")
	w.useUnlogged, _ = d.Param.Bool("pg-unlogged", false, "Use unlogged tables while loading.")
	w.ydbStoreMode, _ = d.Param.String("ydb-store-mode", "column", "YDB table store mode.")
	w.streams, _ = d.Param.Int("streams", streamDefault, "Number of query streams.", bench.Min(1))
	w.seed, _ = d.Param.Int64("query-seed", 19620718, "Query generator seed.")
	stream, streamInfo := d.Param.Int("query-stream", 0, "Query stream to generate.")

	w.genStream = -1
	if streamInfo.Explicit() {
		w.genStream = stream
	}

	w.schemaFile, _ = d.Param.String("schema-file", "", "Schema SQL file override.")
	w.sqlFile, _ = d.Param.String("sql-file", "", "Query SQL file override.")
	dialect, _ := d.Param.String("sql-dialect", "",
		"Built-in SQL dialect: pg, gp (Greenplum family), mariadb (mysql driver); empty selects by driver.",
		bench.OneOf("", "pg", mpp.Dialect, "mariadb"))

	w.validateForce, _ = d.Param.Bool("validate-force", false, "Validate outside scale factor 1.")
	if w.scaleFactor <= 0 {
		return fmt.Errorf("%w, got %v", errScaleFactorMustBePositive, w.scaleFactor)
	}

	db := d.Drivers.Declare("default", bench.DriverConfig{})
	w.driver = db.Kind()

	if err := w.configureLoadReport(d, benchmark, refreshSet); err != nil {
		return err
	}

	if !tpcdsSupported(w.driver) {
		if w.driver == bench.DriverS3 {
			return errS3Driver
		}

		return errCockroachUnsupported
	}

	w.ydbColumn = w.driver == bench.DriverYDB && w.ydbStoreMode == "column"

	w.sqlDialect = dialect
	if dialect == "mariadb" {
		if w.driver != bench.DriverMySQL && w.driver != bench.DriverNoop && w.driver != bench.DriverRecording {
			return errMariaDBDriver
		}

		dialect = ""
	}

	dialectChoice, err := mpp.Select(mpp.Request{
		Dialect: dialect, Driver: w.driver, OwnSchema: w.schemaFile != "", Unlogged: w.useUnlogged,
	})
	if err != nil {
		return err
	}

	w.useUnlogged = w.useUnlogged && w.driver == bench.DriverPostgres

	w.throughput = w.streams > 1
	// Check only runs that execute generated queries: load-only runs need no generator.
	streamsWanted := (w.throughput || w.genStream >= 0) && d.Execution.Enabled("workload")

	if streamsWanted && !generatedStreamsSupported(w.driver) {
		return errGeneratedStreamsUnsupported
	}

	if streamsWanted && !benchmark {
		if _, err := w.streamQueries(max(w.genStream, 0)); err != nil {
			return err
		}
	}

	schemaFile, queryFile := w.sqlFiles(dialectChoice.GP())

	if err := w.loadSQL(d, schemaFile, queryFile); err != nil {
		return err
	}

	w.metrics = declareQueryMetrics(&d.Metrics, w.querySQL.Names(""))

	if w.queryBenchmark {
		return w.executeQueryBenchmark(d, dialectChoice.Step)
	}

	return w.executeGraph(d, dialectChoice, settings, benchmark, refreshSet, refreshInfo.Explicit())
}

//nolint:gocognit // graph declarations follow driver capabilities.
func (w *workload) executeGraph(
	d *bench.Def, dialectChoice *mpp.Selection, settings bench.RunSettings,
	benchmark bool, refreshSet int64, refreshExplicit bool,
) error {
	g := d.Execution.Graph("tpcds")

	var previous, members []bench.NodeRef

	step := func(name string, action bench.Action, options ...bench.StepOption) bench.NodeRef {
		node := g.Node(name, dialectChoice.Step(action), options...).After(previous...)
		previous = []bench.NodeRef{node}
		members = append(members, node)

		return node
	}
	benchmarkWork := w

	if !benchmark {
		candidate := *w
		benchmarkWork = &candidate
	}

	benchmarkErr := benchmarkWork.configureBenchmark(d, settings, refreshSet, refreshExplicit, benchmark)
	if benchmark && benchmarkErr != nil {
		return benchmarkErr
	}
	defer func() {
		if benchmarkWork.benchmark != nil && benchmarkWork.benchmark.directory != "" {
			_ = os.RemoveAll(benchmarkWork.benchmark.directory)
		}
	}()

	if w.loadReport != "" {
		step("read_load_report", w.readLoadReport)
	}

	var maintenance bench.NodeRef
	if benchmarkErr == nil {
		maintenance = g.Node("generate_maintenance", dialectChoice.Step(benchmarkWork.generateMaintenance)).
			AfterSuccess(previous...)
		if benchmark {
			previous = []bench.NodeRef{maintenance}
		}
	}

	// Query-only engines read tables provisioned by tpcds/s3. Dropping them
	// before an ordinary query run would destroy that provisioning, so only
	// load-capable drivers get a destructive setup step.
	if !queryOnlyDriver(w.driver) {
		step("drop_schema", w.drop)
	}

	if w.loadReport != "" {
		step(w.icebergSetup(), w.prepareIceberg)
	} else {
		step("create_schema", w.create)

		if w.driver == bench.DriverImpala {
			// External-table metadata is cached by file path; refresh it after a
			// tpcds/s3 reload so queries do not open files the reset removed.
			step("refresh_schema", w.refreshSchema)
		}

		if benchmark && w.driver == bench.DriverImpala {
			// Impala's external tables are read-only: DELETE and UPDATE need
			// managed Iceberg v2 tables. Provision them from the external copy
			// before maintenance measures anything.
			step("provision_iceberg", w.provisionIceberg)
		}
	}

	if queryOnlyDriver(w.driver) {
		// Keep the SF=1 answer gate available for preloaded datasets through
		// the same step name the load path registers.
		if w.genStream < 0 && !w.throughput && answerValidationSupported(w.driver) {
			step("validate_answers", w.validate)
		}
	} else {
		w.executeLoad(step)
	}

	setup := slices.Clone(members)
	query := g.Node("workload", dialectChoice.Step(w.work), settings.Policy()).After(previous...)
	g.Mode("queries", "Query workload with optional setup and qualification", append(slices.Clone(setup), query)...)

	benchmarkMembers := append([]bench.NodeRef{maintenance}, setup...)

	if benchmarkErr == nil {
		benchmarkStep := func(name string, action bench.Action, options ...bench.StepOption) bench.NodeRef {
			node := g.Node(name, dialectChoice.Step(action), options...).After(previous...)
			previous = []bench.NodeRef{node}
			benchmarkMembers = append(benchmarkMembers, node)

			return node
		}
		benchmarkWork.declareBenchmark(g, benchmarkStep, dialectChoice.Step, &previous, &benchmarkMembers)
		g.Mode("benchmark", "Power, two throughput tests and data maintenance", benchmarkMembers...)
	} else {
		g.Mode("benchmark", "Power, two throughput tests and data maintenance").Require(benchmarkErr)
	}

	selected := "queries"
	if benchmark {
		selected = "benchmark"
	}

	return g.Run(selected)
}

func (w *workload) sqlFiles(gp bool) (schemaFile, queryFile string) {
	schemaFile, queryFile = dialectFiles(w.driver, gp, w.schemaFile, w.sqlFile)
	if w.sqlDialect == "mariadb" {
		if w.schemaFile == "" {
			schemaFile = "schema.mysql.sql"
		}

		if w.sqlFile == "" {
			queryFile = "mariadb.sql"
		}
	}

	return schemaFile, queryFile
}

// A verified load must not be copied or maintained by local SQL that happens
// to share an embedded filename.
func (w *workload) builtinSQL(d *bench.Def, name string) (*bench.SQL, error) {
	if w.loadReport == "" {
		return d.Queries.Load(files, name)
	}

	data, err := files.ReadFile(name)
	if err != nil {
		return nil, err
	}

	return bench.ParseSQL(string(data)), nil
}

func (w *workload) loadSQL(d *bench.Def, schemaFile, queryFile string) error {
	var err error
	if w.schemaFile != "" {
		w.schemaSQL, err = d.Queries.Override(schemaFile)
	} else {
		w.schemaSQL, err = w.builtinSQL(d, schemaFile)
	}

	if err != nil {
		return err
	}

	if w.sqlFile != "" {
		w.querySQL, err = d.Queries.Override(queryFile)
	} else {
		w.querySQL, err = w.builtinSQL(d, queryFile)
	}

	return err
}

func (w *workload) executeLoad(step func(string, bench.Action, ...bench.StepOption) bench.NodeRef) {
	if w.useUnlogged {
		step("set_unlogged", w.unlogged)
	}

	step("load_data", w.load)
	section := schemaSection{w, "create_indexes"}
	step(section.name, section.Run)

	if w.useUnlogged {
		step("set_logged", w.logged)
	}

	step("analyze", w.analyzeAction)

	if !w.throughput && w.genStream < 0 && answerValidationSupported(w.driver) {
		step("validate_answers", w.validate)
	}
}

func (w *workload) drop(ctx context.Context, b *bench.Bench) error {
	// Invalidate YDB continuation before the first independently committed
	// drop. Only a completed benchmark load can issue a new marker.
	if w.benchmark != nil || w.driver == bench.DriverYDB {
		if err := b.Exec(ctx, "DROP TABLE IF EXISTS stroppy_tpcds_refresh", nil); err != nil {
			return err
		}
	}

	return w.dropSchema(ctx, b)()
}

func (w *workload) create(ctx context.Context, b *bench.Bench) error {
	if w.driver == bench.DriverYDB && w.schemaFile != "" {
		if err := b.Exec(ctx, "DROP TABLE IF EXISTS stroppy_tpcds_refresh", nil); err != nil {
			return err
		}
	}

	if err := w.createSchema(ctx, b)(); err != nil {
		return err
	}

	if w.benchmark != nil && !engineMaintenance(w.driver) && w.benchmark.FirstSet == 1 {
		return b.Exec(ctx, "DROP TABLE IF EXISTS stroppy_tpcds_refresh", nil)
	}

	return nil
}

func (w *workload) unlogged(ctx context.Context, b *bench.Bench) error {
	return w.setUnlogged(ctx, b, "UNLOGGED")()
}

func (w *workload) logged(ctx context.Context, b *bench.Bench) error {
	return w.setUnlogged(ctx, b, "LOGGED")()
}

func (w *workload) analyzeAction(ctx context.Context, b *bench.Bench) error {
	return w.analyze(ctx, b)()
}

type schemaSection struct {
	workload *workload
	name     string
}

func (s schemaSection) Run(ctx context.Context, b *bench.Bench) error {
	return s.workload.runSection(ctx, b, s.workload.schemaSQL, s.name)
}

const (
	impalaIcebergDatabase  = "tpcds_iceberg"
	impalaIcebergWarehouse = "s3a://warehouse/impala"
)

// provisionIceberg copies the tpcds/s3 Parquet tables into managed Iceberg v2
// tables. Impala's external tables are read-only, so maintenance deletes and
// updates need the managed copies.
//
//nolint:gocognit // provisioning walks all tables and their catalog waits.
func (w *workload) provisionIceberg(ctx context.Context, b *bench.Bench) error {
	if err := w.execEngineRetry(ctx, b, "CREATE DATABASE IF NOT EXISTS "+impalaIcebergDatabase+
		" LOCATION '"+impalaIcebergWarehouse+"'"); err != nil {
		return fmt.Errorf("provision database: %w", err)
	}

	w.maintenanceReset = true

	for _, source := range []string{
		"s_purchase", "s_purchase_lineitem", "s_store_returns",
		"s_catalog_order", "s_catalog_order_lineitem", "s_catalog_returns",
		"s_web_order", "s_web_order_lineitem", "s_web_returns", "s_inventory",
		"stroppy_tpcds_refresh",
	} {
		if err := w.execEngineRetry(ctx, b, "DROP TABLE IF EXISTS "+source); err != nil {
			return fmt.Errorf("provision staging drop %s: %w", source, err)
		}
	}

	for _, table := range tpcdsTables {
		ddl, found := w.schemaSQL.Query("create_schema", table)
		if !found {
			return fmt.Errorf("%w: %s", errSchemaDDL, table)
		}

		columns, err := schemaColumns(ddl)
		if err != nil {
			return fmt.Errorf("%s: %w", table, err)
		}

		source := "default.stroppy_snapshot_" + table
		sourceDDL := strings.Replace(ddl,
			"CREATE EXTERNAL TABLE IF NOT EXISTS "+table,
			"CREATE EXTERNAL TABLE IF NOT EXISTS "+source, 1)

		if err := w.execEngineRetry(ctx, b, sourceDDL); err != nil {
			return fmt.Errorf("provision %s source create: %w", table, err)
		}

		if err := w.refreshEngine(ctx, b, source); err != nil {
			return fmt.Errorf("provision %s source refresh: %w", table, err)
		}

		if err := w.waitEngineRowsPositive(ctx, b, source); err != nil {
			return fmt.Errorf("provision %s source rows: %w", table, err)
		}

		target := impalaIcebergDatabase + "." + table
		if err := w.execEngineRetry(ctx, b, "DROP TABLE IF EXISTS "+target); err != nil {
			return fmt.Errorf("provision %s drop: %w", table, err)
		}

		if err := w.execEngineRetry(ctx, b, impalaTargetDDL(target, columns)); err != nil {
			return fmt.Errorf("provision %s create: %w", table, err)
		}

		if err := w.refreshEngine(ctx, b, target); err != nil {
			return fmt.Errorf("provision %s target refresh: %w", table, err)
		}

		if err := b.Exec(ctx, "INSERT INTO "+target+" SELECT * FROM "+source, nil); err != nil {
			return fmt.Errorf("provision %s copy: %w", table, err)
		}

		if err := w.waitEngineRowsPositive(ctx, b, target); err != nil {
			return fmt.Errorf("provision %s target rows: %w", table, err)
		}

		if err := w.refreshEngine(ctx, b, target); err != nil {
			return fmt.Errorf("provision %s refresh: %w", table, err)
		}
	}

	return nil
}

func (w *workload) waitEngineRowsPositive(ctx context.Context, b *bench.Bench, table string) error {
	deadline := time.Now().Add(engineCatalogWait)

	for {
		count, err := b.QueryValue[int64](ctx, "SELECT COUNT(*) FROM "+table, nil)
		if err == nil && count > 0 {
			return nil
		}

		if time.Now().After(deadline) {
			return errors.Join(fmt.Errorf("%w: table %s has no visible rows", errSourceRows, table), err)
		}

		select {
		case <-ctx.Done():
			return errors.Join(ctx.Err(), err)
		case <-time.After(250 * time.Millisecond):
		}
	}
}

func impalaTargetDDL(target, columns string) string {
	columns = strings.ReplaceAll(columns, "DECIMAL(7,2)", "DECIMAL(38,2)")
	columns = strings.ReplaceAll(columns, "wr_order_number INT", "wr_order_number BIGINT")

	return "CREATE TABLE " + target + " (" + columns + ") STORED AS ICEBERG TBLPROPERTIES('format-version'='2')"
}

func schemaColumns(ddl string) (string, error) {
	stored := strings.Index(ddl, "STORED AS")

	open := strings.Index(ddl, "(")
	if stored < 0 || open < 0 {
		return "", errSchemaDDL
	}

	end := strings.LastIndex(ddl[:stored], ")")
	if end <= open {
		return "", errSchemaDDL
	}

	return strings.TrimSpace(ddl[open+1 : end]), nil
}

func (w *workload) refreshSchema(ctx context.Context, b *bench.Bench) error {
	for _, table := range tpcdsTables {
		if w.schemaFile == "" {
			rows, err := b.RawRows(ctx, "SHOW CREATE TABLE "+table, nil)
			if err != nil {
				return err
			}

			if !strings.Contains(strings.ToUpper(fmt.Sprint(rows)), "STORED AS ICEBERG") {
				return fmt.Errorf("%w: %s must be recreated as an Iceberg catalog table", errSchemaDDL, table)
			}
		}

		if err := b.Exec(ctx, "REFRESH "+table, nil); err != nil {
			return fmt.Errorf("refresh %s: %w", table, err)
		}
	}

	return nil
}

func (w *workload) load(ctx context.Context, b *bench.Bench) error {
	// A load-only BulkUpsert can restore rows removed by earlier refreshes.
	if w.driver == bench.DriverYDB {
		if err := b.Exec(ctx, "DROP TABLE IF EXISTS stroppy_tpcds_refresh", nil); err != nil {
			return err
		}
	}

	total := float64(len(tpcdsTables))
	for index, table := range tpcdsTables {
		b.Progress(ctx, bench.ProgressUpdate{Activity: table, Unit: "tables", Current: float64(index), Total: &total})

		source, err := tpcdsgen.NewBatchSource(table, w.scaleFactor)
		if err != nil {
			return err
		}

		if _, err = b.Insert(ctx, table, source, bench.LoadWorkers(max(w.loadWorkers, 1))); err != nil {
			return fmt.Errorf("load %s: %w", table, err)
		}

		b.Progress(ctx, bench.ProgressUpdate{Activity: table, Unit: "tables", Current: float64(index + 1), Total: &total})
	}

	if w.driver == bench.DriverYDB && w.benchmark != nil {
		return w.completeYDBLoad(ctx, b)
	}

	return nil
}

func (w *workload) validate(ctx context.Context, b *bench.Bench) error {
	w.validation = validateAnswers(
		ctx,
		b,
		w.schemaSQL,
		w.querySQL,
		w.querySQL.Names(""),
		w.scaleFactor,
		w.driver,
		w.validateForce,
	)

	return nil
}

// Picodata still needs its baked rewrites for constructs in generated streams.
func generatedStreamsSupported(dt bench.DriverTypeName) bool {
	switch dt {
	case bench.DriverPostgres, bench.DriverMySQL, bench.DriverYugabyte, bench.DriverTiDB,
		bench.DriverTrino, bench.DriverImpala, bench.DriverYDB:
		return true
	default:
		return false
	}
}

func (w *workload) work(ctx context.Context, b *bench.Bench) error {
	queries, err := w.resolveQueries(b)
	if err != nil {
		return err
	}

	total := float64(len(queries))
	for index, q := range queries {
		if ctx.Err() != nil {
			return ctx.Err()
		}

		b.Progress(ctx, bench.ProgressUpdate{
			Activity: queryProgressName(q.name), Unit: "queries", Current: float64(index), Total: &total,
		})

		start := time.Now()
		err := b.Exec(ctx, q.sql, nil)
		elapsed := time.Since(start)

		b.Progress(ctx, bench.ProgressUpdate{
			Activity: queryProgressName(q.name), Unit: "queries", Current: float64(index + 1), Total: &total,
		})

		w.metrics[q.name].record(ctx, elapsed, err != nil)

		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}

			b.RecordError(q.name, err)

			continue
		}

		b.Log.Info("query completed", "query", q.name, "elapsed", elapsed)
	}

	return nil
}

// resolveQueries returns this VU's query list. Throughput: VU N runs generated stream N.
// Explicit QUERY_STREAM: that stream. Otherwise the baked canonical set.
func (w *workload) resolveQueries(b *bench.Bench) ([]namedQuery, error) {
	if w.genStream < 0 && !w.throughput {
		names := w.querySQL.Names("")

		out := make([]namedQuery, 0, len(names))
		for _, name := range names {
			if body, ok := w.querySQL.Query("", name); ok {
				out = append(out, namedQuery{name, body})
			}
		}

		return out, nil
	}

	var streamIdx int
	if w.throughput {
		streamIdx = b.Worker()
	} else {
		streamIdx = w.genStream
	}

	return w.streamQueries(streamIdx)
}

// streamQueries renders one query stream for this workload's dialect.
//
// The definition-time preflight and the workload step both need it, and each of them
// remembering the mapping is how #218 happened: the dialect was translated at one call
// site and the kind itself passed at the other, so a run that reached only the second
// failed on a dialect dsqgen has never heard of.
func (w *workload) streamQueries(stream int) ([]namedQuery, error) {
	dialect := dsqgenDialect(w.driver)
	if w.sqlDialect == "mariadb" {
		dialect = "mariadb"
	}

	queries, err := generateStream(dialect, w.scaleFactor, w.seed, stream)
	if w.driver == bench.DriverYDB && !w.ydbColumn {
		// The legacy row-table planner rejects CTEs and aggregate ordering.
		for i := range queries {
			queries[i].sql = `PRAGMA YqlSelect="force";` + "\n" + queries[i].sql
		}
	}

	return queries, err
}

// dsqgenDialect maps a driver kind to the dialect name dsqgen knows. The borrowed
// engines speak one of the two protocols, and passing the kind itself — "tidb",
// "yugabyte" — fails at define time because dsqgen has no such dialect. #218.
func dsqgenDialect(dt bench.DriverTypeName) string {
	switch dt {
	case bench.DriverMySQL, bench.DriverTiDB:
		return "mysql"
	case bench.DriverTrino:
		return "trino"
	case bench.DriverImpala:
		return "impala"
	case bench.DriverYDB:
		return "ydb"
	default:
		return "postgres"
	}
}

// generateStream renders one TPC-DS query stream in process.
func generateStream(dialect string, scale float64, seed int64, stream int) ([]namedQuery, error) {
	d, ok := dsqgen.DialectByName(dialect)
	if !ok {
		return nil, fmt.Errorf("%w %q", errUnknownDialect, dialect)
	}

	res, err := dsqgen.Generate(d, scale, seed, stream)
	if err != nil {
		return nil, err
	}

	if len(res.Skipped) > 0 {
		return nil, fmt.Errorf(
			"%w: %s",
			errIncompleteQuerySet,
			strings.Join(res.Skipped, "; "),
		)
	}

	if len(res.Queries) != 99 {
		return nil, fmt.Errorf(
			"%w: expected 99 queries, got %d",
			errIncompleteQuerySet,
			len(res.Queries),
		)
	}

	suffix := []string{"_a", "_b", "_c"}

	out := make([]namedQuery, 0, len(res.Queries))
	for _, q := range res.Queries {
		stmts := dsqgen.SplitStatements(q.SQL)

		var n int

		for _, s := range stmts {
			if s == "" {
				continue
			}

			name := canonicalQueryName(q.Name)
			if len(stmts) > 1 && n < len(suffix) {
				name += suffix[n]
			}

			out = append(out, namedQuery{name, s})
			n++
		}
	}

	return out, nil
}

// --- setup helpers ---

func (w *workload) runSection(ctx context.Context, b *bench.Bench, sql *bench.SQL, section string) error {
	names := sql.Names(section)
	for i, q := range sql.Section(section) {
		started := time.Now()
		if err := b.Exec(ctx, q, nil); err != nil {
			return fmt.Errorf("%s: statement %d (%q), driver %s, elapsed %s: %w",
				section, i+1, names[i], b.DriverTypeName(), time.Since(started), err)
		}
	}

	return nil
}

func (w *workload) dropSchema(ctx context.Context, b *bench.Bench) func() error {
	// Trino's tables live in the Iceberg catalog; no SQL drop is issued.
	if w.driver == bench.DriverTrino {
		return func() error { return nil }
	}

	return func() error {
		// Impala external tables, ydb and picodata have no CASCADE; drop from the
		// schema file's drop_schema section.
		if w.driver == bench.DriverImpala || w.driver == bench.DriverYDB || w.driver == bench.DriverPicodata {
			return w.runSection(ctx, b, w.schemaSQL, "drop_schema")
		}
		// pg/mysql: reverse load order, CASCADE (mysql accepts/ignores the keyword).
		for i := len(tpcdsTables) - 1; i >= 0; i-- {
			if err := b.Exec(
				ctx,
				fmt.Sprintf("DROP TABLE IF EXISTS %s CASCADE", tpcdsTables[i]),
				nil,
			); err != nil {
				return fmt.Errorf("drop_schema: %w", err)
			}
		}

		return nil
	}
}

func (w *workload) createSchema(ctx context.Context, b *bench.Bench) func() error {
	// Trino tables are created by tpcds/s3 in the REST catalog.
	if w.driver == bench.DriverTrino {
		return func() error { return nil }
	}

	return func() error {
		section := "create_schema"
		if w.ydbColumn {
			section = "create_schema_column"
		}

		return w.runSection(ctx, b, w.schemaSQL, section)
	}
}

func (w *workload) setUnlogged(ctx context.Context, b *bench.Bench, mode string) func() error {
	return func() error {
		for _, table := range tpcdsTables {
			if err := b.Exec(ctx, fmt.Sprintf("ALTER TABLE %s SET %s", table, mode), nil); err != nil {
				return fmt.Errorf("set_%s %s: %w", strings.ToLower(mode), table, err)
			}
		}

		return nil
	}
}

func (w *workload) analyze(ctx context.Context, b *bench.Bench) func() error {
	return func() error {
		switch w.driver {
		case bench.DriverPostgres, bench.DriverYugabyte:
			return b.Exec(ctx, "ANALYZE", nil)
		case bench.DriverCRDB, bench.DriverTrino:
			// CockroachDB rejects a bare ANALYZE and takes one table at a time. TPC-DS is
			// otherwise unsupported there — its rollup queries are unimplemented (CRDB
			// issue #46280) — but this keeps the step honest if someone tries.
			for _, table := range tpcdsTables {
				if err := b.Exec(ctx, "ANALYZE "+table, nil); err != nil {
					return fmt.Errorf("analyze %s: %w", table, err)
				}
			}
		case bench.DriverMySQL, bench.DriverTiDB:
			for _, table := range tpcdsTables {
				if err := b.Exec(ctx, "ANALYZE TABLE "+table, nil); err != nil {
					return fmt.Errorf("analyze %s: %w", table, err)
				}
			}
		case bench.DriverPicodata, bench.DriverYDB, bench.DriverNoop, bench.DriverCSV,
			bench.DriverS3, bench.DriverRecording, bench.DriverImpala:
			// no ANALYZE; planner runs on index stats from create_indexes.
		}

		return nil
	}
}
