package tpcds

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"strings"

	"github.com/stroppy-io/stroppy/v6/pkg/bench"
	"github.com/stroppy-io/stroppy/v6/pkg/icebergs3"
	"github.com/stroppy-io/stroppy/v6/pkg/report"
)

var errLoadReport = errors.New("tpcds: invalid load-report")

// Generation and writing overlap across workers. Count elapsed setup and load
// steps, not worker times, verification scans or time between invocations.
func initialLoadSeconds(steps []report.Step) float64 {
	var seconds float64

	for _, name := range []string{"create_tables", "load_data", "verify"} {
		if len(steps) == 0 || steps[0].Name != name || steps[0].Status != string(bench.Completed) ||
			steps[0].Executions != 1 || steps[0].DurationSeconds <= 0 {
			return 0
		}

		if name != "verify" {
			seconds += steps[0].DurationSeconds
		}

		steps = steps[1:]
	}

	if math.IsInf(seconds, 0) || math.IsNaN(seconds) {
		return 0
	}

	return seconds
}

func (w *workload) configureLoadReport(d *bench.Def, benchmark bool, set int64) error {
	var info bench.ParamInfo

	w.loadReport, info = d.Param.String("load-report", "", "Verify a fresh tpcds/s3 JSON report and count its load time.")
	if err := w.loader.catalogParameters(d, w.driver, info.Explicit()); err != nil {
		return err
	}

	if !info.Explicit() {
		return nil
	}

	if strings.TrimSpace(w.loadReport) == "" {
		return fmt.Errorf("%w: path cannot be empty", errLoadReport)
	}

	if !benchmark || !queryOnlyDriver(w.driver) {
		return fmt.Errorf("%w: requires a Trino or Impala benchmark", errLoadReport)
	}

	if set != 1 {
		return errBenchmarkFresh
	}

	if w.driver == bench.DriverImpala && !strings.HasPrefix(w.loader.warehouse, "s3a://") {
		return fmt.Errorf("%w: Impala needs an s3a:// warehouse", errLoadReport)
	}

	for _, name := range []string{
		"generate_maintenance", "read_load_report", w.icebergSetup(), "prepare_maintenance",
		"power", "throughput_1", "maintenance_1", "throughput_2", "maintenance_2",
	} {
		if !d.Execution.Enabled(name) {
			return fmt.Errorf("%w: cannot exclude %s", errLoadReport, name)
		}
	}

	return w.loader.config().Validate()
}

func (w *workload) icebergSetup() string {
	if w.driver == bench.DriverImpala {
		return "provision_iceberg"
	}

	return "analyze"
}

// A load report is metadata, not a stream. Use the same 32 MiB inspection
// budget as report history, including when a file grows after the stat.
const maxLoadReportBytes = 32 << 20

func readLoadFile(ctx context.Context, path string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}

	if !info.Mode().IsRegular() || info.Size() > maxLoadReportBytes {
		return nil, fmt.Errorf("%w: expected a regular file up to 32 MiB", errLoadReport)
	}

	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()

	data, err := io.ReadAll(io.LimitReader(file, maxLoadReportBytes+1))
	if err != nil {
		return nil, err
	}

	if len(data) > maxLoadReportBytes {
		return nil, fmt.Errorf("%w: report exceeds 32 MiB", errLoadReport)
	}

	return data, ctx.Err()
}

func (w *workload) readLoadReport(ctx context.Context, b *bench.Bench) (err error) {
	data, err := readLoadFile(ctx, w.loadReport)
	if err != nil {
		return err
	}

	var run report.Run
	if err := json.Unmarshal(data, &run); err != nil {
		return err
	}

	if err := w.acceptLoadReport(&run); err != nil {
		return err
	}

	defer func() { err = errors.Join(err, w.loader.closeCatalog(ctx, b)) }()

	if err := w.loader.reopenTables(ctx); err != nil {
		return err
	}

	// Recreating a column with the same name and type changes its field ID
	// without changing the table UUID, data snapshot or row count.
	for _, entry := range w.loader.tables {
		snapshot := entry.Tbl.CurrentSnapshot()
		if snapshot.SchemaID == nil || *snapshot.SchemaID != entry.Tbl.Schema().ID {
			return fmt.Errorf("%w: schema changed since loading %s", errLoadReport, entry.Schema.Name)
		}
	}

	if w.driver == bench.DriverTrino {
		return w.checkTrinoLoad(ctx, b)
	}

	return nil
}

func (w *workload) acceptLoadReport(run *report.Run) error {
	if run.Kind != report.Kind || run.Workload != S3.Name || run.Status != report.StatusCompleted ||
		run.Driver != string(bench.DriverS3) {
		return fmt.Errorf("%w: expected a successful tpcds/s3 run", errLoadReport)
	}

	var data json.RawMessage

	for _, item := range run.WorkloadReports {
		if item.Kind != "tpcds.s3_load" {
			continue
		}

		if item.Status != report.WorkloadReportOK || item.Schema != 1 || data != nil || len(item.Data) == 0 {
			return errLoadReport
		}

		data = item.Data
	}

	var load s3LoadReport
	if data == nil || json.Unmarshal(data, &load) != nil {
		return fmt.Errorf("%w: missing or malformed tpcds.s3_load", errLoadReport)
	}

	if load.LoadSeconds <= 0 || load.LoadSeconds != initialLoadSeconds(run.Steps) || load.ScaleFactor != w.scaleFactor ||
		len(load.Tables) != len(tpcdsTables) {
		return fmt.Errorf("%w: need a complete measured fresh load at the selected scale", errLoadReport)
	}

	return w.loader.bindLoad(&load)
}

func (l *s3Workload) bindLoad(load *s3LoadReport) error {
	if _, err := l.loadSchema(); err != nil {
		return err
	}

	if load.Namespace != l.namespace || load.SchemaSHA256 != l.report.SchemaSHA256 ||
		load.CatalogURI != icebergs3.RedactURL(l.catalogURI) || load.Warehouse != icebergs3.RedactURL(l.warehouse) ||
		load.CatalogWarehouse != icebergs3.RedactURL(l.catalogWarehouseName()) {
		return fmt.Errorf("%w: catalog, warehouse, namespace or schema mismatch", errLoadReport)
	}

	l.identities = make(map[string]icebergs3.TableIdentity, len(tpcdsTables))
	for index, stat := range load.Tables {
		if stat.Name != tpcdsTables[index] || stat.UUID == "" || stat.SnapshotID <= 0 || stat.Rows <= 0 ||
			stat.Location != l.dataLocation(stat.Name) {
			return fmt.Errorf("%w: missing or invalid identity for %s", errLoadReport, tpcdsTables[index])
		}

		l.identities[stat.Name] = icebergs3.TableIdentity{UUID: stat.UUID, SnapshotID: stat.SnapshotID}
	}

	l.report = *load

	return nil
}

func (w *workload) checkTrinoLoad(ctx context.Context, b *bench.Bench) error {
	schema, err := b.QueryValue[string](ctx, "SELECT current_schema", nil)
	if err != nil {
		return err
	}

	if schema != w.loader.namespace {
		return fmt.Errorf("%w: Trino schema must match namespace", errLoadReport)
	}

	for index, stat := range w.loader.report.Tables {
		id, err := b.QueryValue[int64](ctx, `SELECT snapshot_id FROM "`+stat.Name+`$refs" WHERE name='main'`, nil)
		if err != nil {
			return err
		}

		if id != stat.SnapshotID {
			return fmt.Errorf("%w: Trino snapshot differs for %s", errLoadReport, stat.Name)
		}

		if err := icebergs3.CheckTrinoMetadata(ctx, b, stat.Name, w.loader.tables[index].Tbl.MetadataLocation()); err != nil {
			return err
		}

		rows, err := b.QueryValue[int64](ctx, "SELECT COUNT(*) FROM "+stat.Name, nil)
		if err != nil {
			return err
		}

		if rows != stat.Rows {
			return fmt.Errorf("%w: Trino row count differs for %s", errLoadReport, stat.Name)
		}
	}

	return nil
}

func (w *workload) prepareIceberg(ctx context.Context, b *bench.Bench) error {
	if w.driver == bench.DriverImpala {
		if err := w.provisionVerifiedIceberg(ctx, b); err != nil {
			return err
		}
	} else if err := w.analyzeAction(ctx, b); err != nil {
		return err
	}

	w.benchmark.S3LoadSeconds = w.loader.report.LoadSeconds

	return nil
}

func (w *workload) provisionVerifiedIceberg(ctx context.Context, b *bench.Bench) (err error) {
	session, err := b.Session(ctx)
	if err != nil {
		return err
	}

	database, err := session.QueryValue[string](ctx, "SELECT current_database()", nil)
	if err != nil {
		return err
	}

	tables, err := session.RawRows(ctx, "SHOW TABLES", nil)
	if err != nil {
		return err
	}

	if database == "" || strings.EqualFold(database, "default") || len(tables) != 0 {
		return fmt.Errorf("%w: select an empty dedicated Impala database in the URL", errLoadReport)
	}

	// Wait for copies to reach all coordinators, but do not let a pooled
	// connection impose this wait on subsequent maintenance statements.
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), attemptCleanupTimeout)
		defer cancel()

		err = errors.Join(err, session.Exec(cleanup, "SET SYNC_DDL=''", nil))
	}()

	if err := session.Exec(ctx, "SET SYNC_DDL=1", nil); err != nil {
		return err
	}

	for i := range w.loader.report.Tables {
		stat := &w.loader.report.Tables[i]
		if err := w.copyImpalaSnapshot(ctx, session, stat); err != nil {
			return fmt.Errorf("provision %s in %s: %w", stat.Name, database, err)
		}
	}

	w.maintenanceReset = true

	return nil
}

func (w *workload) copyImpalaSnapshot(ctx context.Context, session *bench.Session, stat *s3TableStat) error {
	ddl, ok := w.schemaSQL.Query("create_schema", stat.Name)
	if !ok {
		return errSchemaDDL
	}

	columns, err := schemaColumns(ddl)
	if err != nil {
		return err
	}

	source := "stroppy_snapshot_" + stat.Name
	ddl = strings.Replace(ddl, "CREATE EXTERNAL TABLE IF NOT EXISTS "+stat.Name, "CREATE EXTERNAL TABLE "+source, 1)

	ddl = strings.Replace(ddl, "'tpcds.", "'"+w.loader.namespace+".", 1)
	if err := session.Exec(ctx, ddl, nil); err != nil {
		return err
	}

	location := w.loader.config().TableLocation(stat.Name)
	if err := icebergs3.VerifyImpalaSource(ctx, session, source, location, stat.SnapshotID); err != nil {
		return err
	}

	if err := session.Exec(ctx, impalaTargetDDL(stat.Name, columns), nil); err != nil {
		return err
	}

	copySQL := fmt.Sprintf("INSERT INTO %s SELECT * FROM %s FOR SYSTEM_VERSION AS OF %d",
		stat.Name, source, stat.SnapshotID)
	if err := session.Exec(ctx, copySQL, nil); err != nil {
		return err
	}

	rows, err := session.QueryValue[int64](ctx, "SELECT COUNT(*) FROM "+stat.Name, nil)
	if err != nil {
		return err
	}

	if rows != stat.Rows {
		return fmt.Errorf("%w: Impala row count differs from load", errLoadReport)
	}

	return nil
}
