package tpch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"

	"github.com/apache/iceberg-go/catalog"
	"github.com/apache/iceberg-go/table"
	"github.com/google/uuid"

	"github.com/stroppy-io/stroppy/v6/pkg/bench"
	"github.com/stroppy-io/stroppy/v6/pkg/icebergs3"
	"github.com/stroppy-io/stroppy/v6/pkg/report"
	"github.com/stroppy-io/stroppy/v6/workloads/tpch/dbgen"
)

type icebergBenchmark struct {
	loader           s3Workload
	loadReport       string
	skipVerification bool
	impalaCatalog    string
	database         string
	created          bool
}

func (i *icebergBenchmark) parameters(d *bench.Def, driver bench.DriverTypeName, scale float64, workers int) {
	i.loader.parameters(d, driver)

	i.loader.scaleFactor, i.loader.workers = scale, workers
	if workers == 0 {
		i.loader.workers = 4
	}

	i.loader.reset, _ = d.Param.Bool("iceberg-reset", false, "Replace existing TPC-H Iceberg tables on a combined load.")
	i.loadReport, _ = d.Param.String("load-report", "", "Use the existing Iceberg dataset from this tpch/s3 JSON report.")
	i.skipVerification, _ = d.Param.Bool("skip-load-verification", false,
		"Trust the load report without checking the live snapshots.")
	i.impalaCatalog, _ = d.Param.String("impala-catalog", "tpch_rest", "Impala REST catalog for Iceberg refresh modes.")
}

func (i *icebergBenchmark) validate(driver bench.DriverTypeName, mode string) error {
	if !queryOnlyDriver(driver) || mode == "legacy" || mode == "qualification" || !modeExecutesRefresh(mode) {
		if i.loadReport != "" || i.skipVerification || i.loader.reset {
			return inputModeError("Iceberg load options need Trino or Impala power, throughput or full mode")
		}

		return nil
	}

	if i.skipVerification && i.loadReport == "" {
		return inputModeError("skip-load-verification requires load-report")
	}

	if i.loader.reset && i.loadReport != "" {
		return inputModeError("iceberg-reset cannot be combined with load-report")
	}

	if driver == bench.DriverImpala {
		if !regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`).MatchString(i.impalaCatalog) {
			return inputModeError("impala-catalog must be a simple identifier")
		}

		if strings.ContainsAny(i.loader.warehouse, "'\\") || !strings.HasPrefix(i.loader.warehouse, "s3a://") {
			return inputModeError("Impala needs an s3a:// warehouse without quotes or backslashes")
		}
	}

	return i.loader.validate()
}

func (i *icebergBenchmark) verification() string {
	if i.skipVerification {
		return "skipped"
	}

	if i.loadReport != "" {
		return "verified_report"
	}

	return "combined"
}

func (i *icebergBenchmark) validateSelection(d *bench.Def, driver bench.DriverTypeName, options modeOptions) error {
	if options.firstSet != 1 {
		return errRefreshFresh
	}

	names := []string{"create_tables", "load_data", "verify"}
	if i.loadReport != "" {
		names = []string{"read_load_report"}
	}

	if driver == bench.DriverImpala {
		names = append(names, "provision_iceberg", "cleanup_iceberg")
		if i.loader.reset {
			names = append(names, "check_schema")
		}
	} else {
		names = append(names, "check_schema", "prepare_iceberg")
	}

	return validateRequiredSelection(d, options.name, names)
}

func (i *icebergBenchmark) setup(d *bench.Def, g *bench.Graph, w *workload) []bench.NodeRef {
	var setup []bench.NodeRef

	step := func(name string, action bench.Action) {
		node := g.Node(name, action)
		if len(setup) > 0 {
			node.AfterSuccess(setup[len(setup)-1])
		}

		setup = append(setup, node)
	}
	if w.driverType == bench.DriverTrino {
		step("check_schema", i.checkTrinoSchema)
	} else if i.loader.reset {
		step("check_schema", func(ctx context.Context, b *bench.Bench) error {
			return i.checkResetTarget(ctx, func(name string, tbl *table.Table) error {
				return i.checkImpalaSource(ctx, b, w.schema, name, tbl)
			})
		})
	}

	if i.loadReport != "" {
		step("read_load_report", i.readReport)
	} else {
		i.loader.declareReport(d)
		i.loader.fresh = true
		step("create_tables", i.loader.createTables)
		step("load_data", i.loader.load)
		step("verify", i.loader.verify)
	}

	prepare := "prepare_iceberg"
	if w.driverType == bench.DriverImpala {
		prepare = "provision_iceberg"
	}

	step(prepare, func(ctx context.Context, b *bench.Bench) error {
		if i.loader.report.CompletedAt == nil {
			return inputModeError("Iceberg benchmark requires a fresh load")
		}

		w.modeLoadCompleted = *i.loader.report.CompletedAt

		b.Log.Warn("Iceberg refreshes are non-atomic; reload or reconcile after a failure")

		if w.driverType == bench.DriverImpala {
			return i.provision(ctx, b, w.schema)
		}

		return i.checkTrino(ctx, b)
	})

	return setup
}

func (i *icebergBenchmark) readReport(ctx context.Context, b *bench.Bench) error {
	data, err := os.ReadFile(i.loadReport)
	if err != nil {
		return err
	}

	var run report.Run
	if err := json.Unmarshal(data, &run); err != nil {
		return err
	}

	if run.Status != report.StatusCompleted || run.Workload != S3.Name {
		return inputModeError("load-report must be a successful tpch/s3 run")
	}

	for _, item := range run.WorkloadReports {
		if item.Kind != "tpch.s3_load" || item.Status != report.WorkloadReportOK {
			continue
		}

		var load s3LoadReport
		if err := json.Unmarshal(item.Data, &load); err != nil {
			return err
		}

		if err := i.acceptLoad(&load); err != nil {
			return err
		}

		if i.skipVerification {
			return nil
		}

		return i.loader.verify(ctx, b)
	}

	return inputModeError("missing tpch.s3_load in load-report")
}

func (i *icebergBenchmark) acceptLoad(load *s3LoadReport) error {
	l := &i.loader
	if load.CompletedAt == nil || load.CompletedAt.IsZero() || load.ScaleFactor != l.scaleFactor ||
		load.Namespace != l.namespace || len(load.Tables) != len(tpchTables) {
		return inputModeError("load-report needs a fresh load at the selected scale and namespace")
	}

	if _, err := l.loadSchema(); err != nil {
		return err
	}

	if load.CatalogURI != icebergs3.RedactURL(l.catalogURI) ||
		load.CatalogWarehouse != icebergs3.RedactURL(l.config().CatalogWarehouseName()) ||
		load.Warehouse != icebergs3.RedactURL(l.warehouse) || load.SchemaSHA256 != l.report.SchemaSHA256 {
		return inputModeError("Iceberg catalog, warehouse or schema differs from load-report")
	}

	l.identities = make(map[string]icebergs3.TableIdentity, len(tpchTables))
	for index, stat := range load.Tables {
		if stat.Name != tpchTables[index] || stat.UUID == "" || stat.SnapshotID == 0 || stat.Rows <= 0 {
			return inputModeError("incomplete Iceberg table identity in load-report")
		}

		l.identities[stat.Name] = icebergs3.TableIdentity{UUID: stat.UUID, SnapshotID: stat.SnapshotID}
	}

	l.report, l.provisioned, l.fresh = *load, true, true

	return nil
}

func (i *icebergBenchmark) checkTrinoSchema(ctx context.Context, b *bench.Bench) error {
	namespace, err := b.QueryValue[string](ctx, "SELECT current_schema", nil)
	if err != nil {
		return err
	}

	if namespace != i.loader.namespace {
		return inputModeError("Trino schema must match namespace")
	}

	if i.loader.reset {
		return i.checkResetTarget(ctx, func(name string, tbl *table.Table) error {
			return checkTrinoMetadata(ctx, b, name, tbl.MetadataLocation())
		})
	}

	return nil
}

// A schema name can exist in several catalogs. Verify every existing target
// through the engine before allowing the REST catalog to replace any table.
func (i *icebergBenchmark) checkResetTarget(ctx context.Context, check func(string, *table.Table) error) (err error) {
	if err := i.loader.connect(ctx); err != nil {
		return err
	}
	defer func() { err = errors.Join(err, i.loader.closeCatalog(ctx, nil)) }()

	cfg := i.loader.config()
	// A previous reset may have moved every public name aside. Automatic
	// recovery would restore and purge data before the engine could identify it.
	for id, err := range i.loader.catalog.ListTables(ctx, table.Identifier{cfg.Namespace}) {
		if errors.Is(err, catalog.ErrNoSuchNamespace) {
			return nil
		}

		if err != nil {
			return err
		}

		if len(id) == 2 && strings.HasPrefix(id[1], "__stroppy_reset_") {
			return inputModeError("interrupted reset; recover with tpch/s3 before running the benchmark")
		}
	}

	for _, name := range tpchTables {
		tbl, err := cfg.ReuseTable(ctx, i.loader.catalog, name)
		if errors.Is(err, catalog.ErrNoSuchTable) {
			continue
		}

		if err != nil {
			return err
		}

		if err := check(name, tbl); err != nil {
			return err
		}
	}

	return nil
}

// A schema change can replace the metadata file without changing the snapshot.
func checkTrinoMetadata(ctx context.Context, b *bench.Bench, name, expected string) error {
	query := `SELECT file FROM "` + name + `$metadata_log_entries" ORDER BY "timestamp" DESC, file DESC LIMIT 1`

	file, err := b.QueryValue[string](ctx, query, nil)
	if err != nil {
		return err
	}

	if file == "" || file != expected {
		return inputModeError("Trino metadata differs from the REST catalog for " + name)
	}

	return nil
}

func (i *icebergBenchmark) checkTrino(ctx context.Context, b *bench.Bench) error {
	if i.skipVerification {
		if err := i.bindTrustedTables(ctx, b); err != nil {
			return err
		}

		for _, stat := range i.loader.report.Tables {
			if err := checkTrinoMetadata(ctx, b, stat.Name, stat.metadataLocation); err != nil {
				return err
			}
		}

		// Even a trusted load must not replay a partially committed RF1. Its
		// first order survives every supported RF2 set (1..999).
		key := dbgen.SparseKey(1, 1)

		rows, err := b.QueryValue[int64](ctx, fmt.Sprintf("SELECT COUNT(*) FROM orders WHERE o_orderkey=%d", key), nil)
		if err != nil {
			return err
		}

		if rows != 0 {
			return inputModeError("RF1 already started; reload or reconcile the Iceberg dataset")
		}

		return nil
	}

	for _, stat := range i.loader.report.Tables {
		id, err := b.QueryValue[int64](ctx, `SELECT snapshot_id FROM "`+stat.Name+`$refs" WHERE name='main'`, nil)
		if err != nil {
			return err
		}

		if id != stat.SnapshotID {
			return inputModeError("Trino snapshot differs from the load for " + stat.Name)
		}

		if err := checkTrinoMetadata(ctx, b, stat.Name, stat.metadataLocation); err != nil {
			return err
		}
	}

	return nil
}

// Trust waives snapshot freshness, not table identity. Resolve the current
// metadata for the engine without requiring the original snapshot or scanning rows.
func (i *icebergBenchmark) bindTrustedTables(ctx context.Context, b *bench.Bench) (err error) {
	if err := i.loader.connect(ctx); err != nil {
		return err
	}
	defer func() { err = errors.Join(err, i.loader.closeCatalog(ctx, b)) }()

	cfg := i.loader.config()
	for index := range i.loader.report.Tables {
		stat := &i.loader.report.Tables[index]

		tbl, err := cfg.ReuseTable(ctx, i.loader.catalog, stat.Name)
		if err != nil {
			return err
		}

		identity := icebergs3.IdentityOf(tbl)
		if identity.UUID != stat.UUID {
			return inputModeError("Iceberg table UUID differs from load-report for " + stat.Name)
		}

		if identity.SnapshotID == 0 {
			return inputModeError("missing current Iceberg snapshot for " + stat.Name)
		}

		stat.metadataLocation = tbl.MetadataLocation()
		stat.liveSnapshot = identity.SnapshotID
	}

	return nil
}

// A load balancer can place each query and refresh session on a different
// coordinator. Wait for catalog visibility before releasing the next phase.
func impalaWriteSession(ctx context.Context, b *bench.Bench) (*bench.Session, error) {
	session, err := b.Session(ctx)
	if err != nil {
		return nil, err
	}

	if err := session.Exec(ctx, "SET SYNC_DDL=1", nil); err != nil {
		return nil, err
	}

	return session, nil
}

// A fresh database keeps query and refresh sessions on the same managed copies
// without dropping existing registrations or writing through the REST sources.
func (i *icebergBenchmark) provision(ctx context.Context, b *bench.Bench, schema *bench.SQL) error {
	if i.skipVerification {
		if err := i.bindTrustedTables(ctx, b); err != nil {
			return err
		}
	}

	session, err := i.managedSession(ctx, b)
	if err != nil {
		return err
	}

	for _, stat := range i.loader.report.Tables {
		source, err := i.registerSource(ctx, session, schema, stat.Name)
		if err != nil {
			return err
		}

		snapshot := stat.SnapshotID
		if i.skipVerification {
			snapshot = stat.liveSnapshot
		}

		location := i.loader.config().TableLocation(stat.Name)
		if err := verifyImpalaSource(ctx, session, source, location, snapshot); err != nil {
			return err
		}

		target := i.database + "." + stat.Name
		from := fmt.Sprintf("%s FOR SYSTEM_VERSION AS OF %d", source, snapshot)

		create := "CREATE TABLE " + target + " STORED AS ICEBERG TBLPROPERTIES ('format-version'='2') " +
			"AS SELECT * FROM " + from
		if err := i.createImpalaObject(ctx, session, create); err != nil {
			return fmt.Errorf("copy %s: %w", stat.Name, err)
		}

		if i.skipVerification {
			continue
		}

		rows, err := session.QueryValue[int64](ctx, "SELECT COUNT(*) FROM "+target, nil)
		if err != nil {
			return err
		}

		if rows != stat.Rows {
			return inputModeError("Impala row count differs from load for " + stat.Name)
		}
	}

	return nil
}

func (i *icebergBenchmark) managedSession(ctx context.Context, b *bench.Bench) (*bench.Session, error) {
	if !i.created {
		i.database = "stroppy_tpch_" + strings.ReplaceAll(uuid.NewString(), "-", "")
		if err := i.createDatabase(ctx, b); err != nil {
			return nil, err
		}

		return b.Session(ctx)
	}

	return impalaWriteSession(ctx, b)
}

func (i *icebergBenchmark) registerSource(
	ctx context.Context, session *bench.Session, schema *bench.SQL, name string,
) (string, error) {
	ddl, ok := schema.Query("create_schema", name)
	if !ok {
		return "", fmt.Errorf("%w: missing %s", errS3Schema, name)
	}

	source := i.database + ".source_" + name
	ddl = strings.Replace(ddl, "CREATE EXTERNAL TABLE IF NOT EXISTS "+name, "CREATE EXTERNAL TABLE "+source, 1)
	ddl = strings.Replace(ddl, "'tpch_rest'", "'"+i.impalaCatalog+"'", 1)
	ddl = strings.Replace(ddl, "'tpch.", "'"+i.loader.namespace+".", 1)

	return source, i.createImpalaObject(ctx, session, ddl)
}

func (i *icebergBenchmark) checkImpalaSource(
	ctx context.Context, b *bench.Bench, schema *bench.SQL, name string, tbl *table.Table,
) error {
	snapshot := tbl.CurrentSnapshot()
	if snapshot == nil {
		return inputModeError("cannot verify an empty Impala target before reset; recover with tpch/s3")
	}

	session, err := i.managedSession(ctx, b)
	if err != nil {
		return err
	}

	source, err := i.registerSource(ctx, session, schema, name)
	if err != nil {
		return err
	}

	if err := verifyImpalaSource(ctx, session, source, tbl.Location(), snapshot.SnapshotID); err != nil {
		return err
	}

	// Do not retain the old registration across replacement of the REST table.
	return session.Exec(ctx, "DROP TABLE "+source, nil)
}

func verifyImpalaSource(
	ctx context.Context, session *bench.Session, source, expectedLocation string, snapshotID int64,
) error {
	rows, err := session.RawRows(ctx, "DESCRIBE FORMATTED "+source, nil)
	if err != nil {
		return err
	}

	var location string

	for _, row := range rows {
		if len(row) >= 2 && strings.TrimSpace(fmt.Sprint(row[0])) == "Location:" {
			location = strings.TrimSpace(fmt.Sprint(row[1]))

			break
		}
	}

	if location == "" || strings.TrimRight(location, "/") != strings.TrimRight(expectedLocation, "/") {
		return inputModeError("Impala location differs from REST for " + source)
	}

	// Time travel alone would also accept a fork that retained the old snapshot.
	history, err := session.RawRows(ctx, "DESCRIBE HISTORY "+source, nil)
	if err != nil {
		return err
	}

	if len(history) == 0 || len(history[len(history)-1]) < 2 ||
		fmt.Sprint(history[len(history)-1][1]) != strconv.FormatInt(snapshotID, 10) {
		return inputModeError("Impala current snapshot differs from REST for " + source)
	}

	return nil
}

// Keep the unique name even if the server commits CREATE but the reply is lost.
// Only drop tables after a confirmed CREATE; an ambiguous database must be empty.
func (i *icebergBenchmark) createDatabase(ctx context.Context, b *bench.Bench) error {
	session, err := impalaWriteSession(ctx, b)
	if err != nil {
		return err
	}

	ddl := "CREATE DATABASE " + i.database + " LOCATION '" + i.databaseLocation() + "'"
	if err := i.createImpalaObject(ctx, session, ddl); err != nil {
		return err
	}

	i.created = true

	return nil
}

func (i *icebergBenchmark) databaseLocation() string {
	return strings.TrimRight(i.loader.warehouse, "/") + "/" + i.database
}

func (i *icebergBenchmark) createImpalaObject(ctx context.Context, session *bench.Session, ddl string) error {
	if err := session.Exec(ctx, ddl, nil); err != nil {
		return fmt.Errorf("creation may finish after cleanup; reconcile database %s at %s: %w",
			i.database, i.databaseLocation(), err)
	}

	return nil
}

func (i *icebergBenchmark) cleanup(ctx context.Context, b *bench.Bench) (err error) {
	if i.database == "" {
		return nil
	}

	defer func() {
		if err != nil {
			err = fmt.Errorf("cleanup failed; reconcile database %s at %s: %w", i.database, i.databaseLocation(), err)
		}
	}()

	// A lost HS2 reply can leave the drop committed. Repeating IF EXISTS on a
	// fresh session is safe, but a failed refresh statement is never retried.
	for attempt := 0; ; attempt++ {
		session, err := b.Session(ctx)
		if err != nil {
			return err
		}

		err = i.dropCopies(ctx, session)
		if !errors.Is(err, bench.ErrSessionInvalidated) {
			return err
		}

		closeErr := session.Close(ctx)
		if attempt > 0 || ctx.Err() != nil {
			return errors.Join(err, closeErr)
		}
	}
}

func (i *icebergBenchmark) dropCopies(ctx context.Context, session *bench.Session) error {
	// Pooled sessions may still select the private database and wait for every
	// coordinator on each DROP. All readers have already joined at cleanup.
	if err := session.Exec(ctx, "SET SYNC_DDL=0", nil); err != nil {
		return err
	}

	if err := session.Exec(ctx, "USE default", nil); err != nil {
		return err
	}

	var err error

	if i.created {
		for _, name := range tpchTables {
			for _, prefix := range []string{"", "source_"} {
				err = errors.Join(err, session.Exec(ctx, "DROP TABLE IF EXISTS "+i.database+"."+prefix+name, nil))
				if errors.Is(err, bench.ErrSessionInvalidated) {
					return err
				}
			}
		}
	}

	return errors.Join(err, session.Exec(ctx, "DROP DATABASE IF EXISTS "+i.database, nil))
}
