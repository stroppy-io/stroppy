package tpcds

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/stroppy-io/stroppy/v6/pkg/bench"
	"github.com/stroppy-io/stroppy/v6/pkg/bench/mpp"
	"github.com/stroppy-io/stroppy/v6/pkg/bench/testkit"
	"github.com/stroppy-io/stroppy/v6/pkg/record"
	"github.com/stroppy-io/stroppy/v6/pkg/report"
)

func TestBenchmarkLoadReport(t *testing.T) {
	w := &workload{scaleFactor: 1, loader: s3Workload{
		catalogURI: "http://localhost:8181", warehouse: "s3://warehouse", namespace: "tpcds", fresh: true,
	}}
	l := &w.loader
	_, err := l.loadSchema()
	require.NoError(t, err)

	l.report.CatalogURI, l.report.Warehouse = l.catalogURI, l.warehouse
	l.report.CatalogWarehouse, l.report.Namespace = l.catalogWarehouseName(), l.namespace
	l.report.ScaleFactor = 1
	l.report.GenerateSeconds, l.report.WriteSeconds = 700, 900

	for _, name := range tpcdsTables {
		l.report.Tables = append(l.report.Tables, s3TableStat{
			Name: name, UUID: name, SnapshotID: 2, Rows: 42, Location: l.dataLocation(name),
		})
	}

	run := report.Run{Kind: report.Kind, Workload: S3.Name, Driver: string(bench.DriverS3), Status: report.StatusCompleted}
	for _, step := range []string{"create_tables", "load_data", "verify", "close_catalog"} {
		run.Steps = append(run.Steps, report.Step{
			Name: step, Status: string(bench.Completed), Executions: 1, DurationSeconds: 30,
		})
	}

	contribute := func() s3LoadReport {
		c, err := l.loadContribution(bench.ReportContext{Status: run.Status, Steps: run.Steps})
		require.NoError(t, err)

		return c.Data.(s3LoadReport)
	}
	load := contribute()
	require.InDelta(t, 60., load.LoadSeconds, 1e-10)

	l.fresh = false

	require.Zero(t, contribute().LoadSeconds)

	l.fresh = true

	setReport := func(value *s3LoadReport) {
		data, err := json.Marshal(value)
		require.NoError(t, err)

		run.WorkloadReports = []report.WorkloadReport{{
			Kind: "tpcds.s3_load", Schema: 1, Status: report.WorkloadReportOK, Data: data,
		}}
	}
	setReport(&load)
	require.NoError(t, w.acceptLoadReport(&run))
	require.Len(t, l.identities, 24)

	for i := range 3 {
		run.Steps[i].Status = string(bench.Skipped)

		require.Zero(t, contribute().LoadSeconds)
		require.ErrorIs(t, w.acceptLoadReport(&run), errLoadReport)
		run.Steps[i].Status = string(bench.Completed)
	}

	run.Status = report.StatusCompletedWithErrors
	require.ErrorIs(t, w.acceptLoadReport(&run), errLoadReport)
	run.Status = report.StatusCompleted

	for name, mutate := range map[string]func(*s3LoadReport){
		"append or old report": func(v *s3LoadReport) { v.LoadSeconds = 0 },
		"inconsistent time":    func(v *s3LoadReport) { v.LoadSeconds++ },
		"wrong scale":          func(v *s3LoadReport) { v.ScaleFactor++ },
		"wrong namespace":      func(v *s3LoadReport) { v.Namespace += "2" },
		"different catalog":    func(v *s3LoadReport) { v.CatalogURI += "/other" },
		"different selector":   func(v *s3LoadReport) { v.CatalogWarehouse = "other" },
		"different schema":     func(v *s3LoadReport) { v.SchemaSHA256 = "other" },
		"missing table":        func(v *s3LoadReport) { v.Tables = v.Tables[:23] },
		"duplicate table":      func(v *s3LoadReport) { v.Tables[1] = v.Tables[0] },
		"missing UUID":         func(v *s3LoadReport) { v.Tables[0].UUID = "" },
		"missing snapshot":     func(v *s3LoadReport) { v.Tables[0].SnapshotID = 0 },
		"wrong location":       func(v *s3LoadReport) { v.Tables[0].Location += "/other" },
	} {
		t.Run(name, func(t *testing.T) {
			bad := load
			bad.Tables = append([]s3TableStat(nil), load.Tables...)
			mutate(&bad)
			setReport(&bad)
			require.ErrorIs(t, w.acceptLoadReport(&run), errLoadReport)
		})
	}
}

func TestVerifiedIcebergScore(t *testing.T) {
	for _, driver := range []bench.DriverTypeName{bench.DriverTrino, bench.DriverImpala} {
		setup := "analyze"
		if driver == bench.DriverImpala {
			setup = "provision_iceberg"
		}

		w, snapshot := benchmarkReportFixture()
		w.driver = driver
		w.benchmark.S3LoadSeconds = 2700

		snapshot.Steps = nil
		for _, name := range []string{"read_load_report", setup, "prepare_maintenance"} {
			snapshot.Steps = append(snapshot.Steps, report.Step{Name: name, Status: "completed", DurationSeconds: 900})
		}

		c, err := w.benchmarkContribution(snapshot)
		require.NoError(t, err)

		value := c.Data.(benchmarkState)
		require.True(t, value.SequenceValid)
		require.InDelta(t, .05, value.TLD, 1e-10)
		require.NotNil(t, value.Score)
		require.InDelta(t, 418., *value.Score, 1e-10)
		require.NotContains(t, value.Reason, "no measured")

		snapshot.Steps[1].Status = "skipped"
		c, err = w.benchmarkContribution(snapshot)
		require.NoError(t, err)
		require.Nil(t, c.Data.(benchmarkState).Score)
	}
}

func TestLoadReportParameterSafety(t *testing.T) {
	unsetProcessEnv(t, "LOAD_REPORT", "WAREHOUSE")

	catalog, err := bench.NewCatalog(Test)
	require.NoError(t, err)

	drivers := map[string]bench.DriverConfig{"": {Kind: bench.DriverImpala}}
	for _, inputs := range []bench.ParamInputs{
		{CLI: map[string]string{"benchmark": "true", "load-report": ""}},
		{
			CLI:            map[string]string{"benchmark": "true"},
			WorkloadConfig: map[string]json.RawMessage{"loadReport": json.RawMessage(`""`)},
		},
	} {
		_, err := catalog.Resolve(Test.Name, inputs, drivers)
		require.ErrorIs(t, err, errLoadReport)
	}

	desc, err := catalog.Resolve(Test.Name, bench.ParamInputs{CLI: map[string]string{
		"benchmark": "true", "load-report": "load.json",
	}}, drivers)
	require.NoError(t, err)
	require.Equal(t, "s3a://warehouse", desc.Values["warehouse"].Value)

	t.Setenv("WAREHOUSE", "s3://example:sentinel@host/bucket")

	for _, name := range []string{"CATALOG_URI", "CATALOG_WAREHOUSE", "CATALOG_OAUTH2_SERVER_URI", "S3_ENDPOINT"} {
		t.Setenv(name, "https://example:sentinel@localhost/path?token=sentinel")
	}

	run, err := testkit.Run(t.Context(), Test, bench.RunOptions{Steps: []string{"create_schema"}})
	require.NoError(t, err)
	data, err := json.Marshal(run)
	require.NoError(t, err)
	require.NotContains(t, string(data), "sentinel")
}

func TestCatalogSelectorsRequireLoadReport(t *testing.T) {
	unsetProcessEnv(t, "LOAD_REPORT")

	catalog, err := bench.NewCatalog(Test)
	require.NoError(t, err)
	t.Setenv("NAMESPACE", "other")

	for _, driver := range []bench.DriverTypeName{bench.DriverTrino, bench.DriverImpala} {
		drivers := map[string]bench.DriverConfig{"": {Kind: driver}}
		inputs := bench.ParamInputs{CLI: map[string]string{"benchmark": "true"}}
		desc, err := catalog.Resolve(Test.Name, inputs, drivers)
		require.NoError(t, err)
		require.NotContains(t, desc.Values, "namespace")

		inputs.WorkloadConfig = map[string]json.RawMessage{"namespace": json.RawMessage(`"other"`)}
		_, err = catalog.Resolve(Test.Name, inputs, drivers)
		require.ErrorContains(t, err, "namespace")

		inputs.WorkloadConfig = nil
		inputs.CLI["namespace"] = "other"
		_, err = catalog.Resolve(Test.Name, inputs, drivers)
		require.ErrorContains(t, err, "namespace")
	}
}

func TestRejectedLoadReportBlocksGeneration(t *testing.T) {
	unsetProcessEnv(t, "WAREHOUSE")

	for _, driver := range []bench.DriverTypeName{bench.DriverTrino, bench.DriverImpala} {
		recorder := &record.Recorder{}
		path := filepath.Join(t.TempDir(), "missing.json")
		test := bench.Test{Name: "missing-load", Define: func(d *bench.Def) error {
			w := &workload{driver: driver, scaleFactor: 0.01, loadReport: path, streams: 4, genStream: -1, throughput: true}
			settings := bench.RunParameters(&d.Param, bench.RunDefaults{})

			return w.executeGraph(d, &mpp.Selection{}, settings, true, 1, true)
		}}
		run, err := testkit.Record(t.Context(), test, recorder, bench.RunOptions{})
		require.ErrorIs(t, err, os.ErrNotExist)

		statuses := map[string]string{}
		for _, step := range run.Steps {
			statuses[step.Name] = step.Status
		}

		require.Equal(t, "failed", statuses["read_load_report"])
		require.Equal(t, "blocked", statuses["generate_maintenance"])
		require.Equal(t, "blocked", statuses["prepare_maintenance"])
		require.Empty(t, recorder.Operations())
	}
}

func TestScoredIcebergUsesEmbeddedSQL(t *testing.T) {
	t.Chdir(t.TempDir())
	home := t.TempDir()
	t.Setenv("HOME", home)
	require.NoError(t, os.Mkdir(filepath.Join(home, ".stroppy"), 0o700))

	shadow := []byte("--+ LF_I\n--= rows\nSELECT 1 WHERE FALSE;")
	require.NoError(t, os.WriteFile("maintenance.trino.sql", shadow, 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(home, ".stroppy", "schema.impala.sql"), shadow, 0o600))

	for _, driver := range []bench.DriverTypeName{bench.DriverTrino, bench.DriverImpala} {
		for _, path := range []string{"", "load.json"} {
			w := &workload{driver: driver, scaleFactor: 1, streams: 4, genStream: -1, loadReport: path}
			d := &bench.Def{}
			schema, queries := w.sqlFiles(false)
			require.NoError(t, w.loadSQL(d, schema, queries))

			settings := bench.RunSettings{Executor: "shared-iterations", Workers: 1, Iterations: 1}
			require.NoError(t, w.configureBenchmark(d, settings, 1, true, false))

			asset, name := w.maintenanceSQL, maintenanceSQLFile(driver)
			if driver == bench.DriverImpala {
				asset, name = w.schemaSQL, schema
			}

			if path == "" {
				require.Equal(t, bench.ParseSQL(string(shadow)), asset)
			} else {
				embedded, err := files.ReadFile(name)
				require.NoError(t, err)
				require.Equal(t, bench.ParseSQL(string(embedded)), asset)
			}
		}
	}
}

func TestLoadReportFileLimits(t *testing.T) {
	_, err := readLoadFile(t.Context(), os.DevNull)
	require.ErrorIs(t, err, errLoadReport)

	path := filepath.Join(t.TempDir(), "oversized.json")
	require.NoError(t, os.WriteFile(path, nil, 0o600))
	require.NoError(t, os.Truncate(path, maxLoadReportBytes+1))
	_, err = readLoadFile(t.Context(), path)
	require.ErrorIs(t, err, errLoadReport)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	_, err = readLoadFile(ctx, path)
	require.ErrorIs(t, err, context.Canceled)
}

func TestLoadReportRequiresWholeFreshBenchmark(t *testing.T) {
	unsetProcessEnv(t, "WAREHOUSE")

	catalog, err := bench.NewCatalog(Test)
	require.NoError(t, err)

	for _, driver := range []bench.DriverTypeName{bench.DriverTrino, bench.DriverImpala} {
		setup := "analyze"
		if driver == bench.DriverImpala {
			setup = "provision_iceberg"
		}

		params := map[string]string{"load-report": "load.json", "benchmark": "true"}
		options := bench.RunOptions{
			Drivers: map[string]bench.DriverConfig{"": {Kind: driver}}, Params: bench.ParamInputs{CLI: params},
		}
		_, err := catalog.ResolveRun(Test.Name, options)
		require.NoError(t, err)

		for _, step := range []string{"read_load_report", setup, "prepare_maintenance", "throughput_1", "maintenance_2"} {
			options.NoSteps = []string{step}
			_, err = catalog.ResolveRun(Test.Name, options)
			require.ErrorContains(t, err, step)
		}

		options.NoSteps = nil
		params["refresh-set"] = "2"
		_, err = catalog.ResolveRun(Test.Name, options)
		require.ErrorIs(t, err, errBenchmarkFresh)

		params["benchmark"] = "false"
		_, err = catalog.ResolveRun(Test.Name, options)
		require.ErrorIs(t, err, errLoadReport)
	}
}

func TestImpalaProvisionRestoresSession(t *testing.T) {
	schema, err := files.ReadFile("schema.impala.sql")
	require.NoError(t, err)

	for _, fail := range []bool{false, true} {
		w := &workload{driver: bench.DriverImpala, schemaSQL: bench.ParseSQL(string(schema)), benchmark: &benchmarkState{}}
		w.loader.warehouse, w.loader.namespace = "s3a://warehouse", "fresh"
		w.loader.report.LoadSeconds = 12
		w.loader.report.Tables = []s3TableStat{{Name: "income_band", Rows: 20, SnapshotID: 73}}
		recorder := &record.Recorder{}
		recorder.Reply("SELECT current_database()", record.Response{Rows: [][]any{{"empty_db"}}})
		recorder.Reply("DESCRIBE FORMATTED stroppy_snapshot_income_band", record.Response{
			Rows: [][]any{{"Location:", "s3a://warehouse/fresh/income_band"}},
		})
		recorder.Reply("DESCRIBE HISTORY stroppy_snapshot_income_band", record.Response{Rows: [][]any{{"date", 73}}})

		const copySQL = "INSERT INTO income_band SELECT * FROM stroppy_snapshot_income_band FOR SYSTEM_VERSION AS OF 73"
		if fail {
			recorder.Reply(copySQL, record.Response{Err: errors.New("copy failed")})
		}

		recorder.Reply("SELECT COUNT(*) FROM income_band", record.Response{Rows: [][]any{{20}}})

		test := bench.Test{Name: "impala-copy", Define: func(d *bench.Def) error {
			d.Execution.Step("provision_iceberg", w.prepareIceberg)

			return d.Execution.Err()
		}}

		_, err := testkit.Record(t.Context(), test, recorder, bench.RunOptions{})
		if fail {
			require.ErrorContains(t, err, "copy failed")
			require.Zero(t, w.benchmark.S3LoadSeconds)
		} else {
			require.NoError(t, err)
			require.Positive(t, w.benchmark.S3LoadSeconds)
		}

		var statements []string

		for _, op := range recorder.Operations() {
			switch op.SQL {
			case "SET SYNC_DDL=1", copySQL, "SET SYNC_DDL=''":
				statements = append(statements, op.SQL)
			}
		}

		require.Equal(t, []string{"SET SYNC_DDL=1", copySQL, "SET SYNC_DDL=''"}, statements)
	}
}

func TestIcebergSetupFailureWithholdsLoad(t *testing.T) {
	for _, driver := range []bench.DriverTypeName{bench.DriverTrino, bench.DriverImpala} {
		recorder := &record.Recorder{}
		w := &workload{driver: driver, benchmark: &benchmarkState{}}
		w.loader.report.LoadSeconds = 123

		if driver == bench.DriverImpala {
			recorder.Reply("SELECT current_database()", record.Response{Rows: [][]any{{"occupied"}}})
			recorder.Reply("SHOW TABLES", record.Response{Rows: [][]any{{"unrelated"}}})
		} else {
			recorder.Reply("ANALYZE web_returns", record.Response{Err: errors.New("stats unavailable")})
		}

		test := bench.Test{Name: "measured", Define: func(d *bench.Def) error {
			d.Execution.Step(w.icebergSetup(), w.prepareIceberg)

			return d.Execution.Err()
		}}

		_, err := testkit.Record(t.Context(), test, recorder, bench.RunOptions{})
		if driver == bench.DriverImpala {
			require.ErrorContains(t, err, "empty dedicated Impala database")
		} else {
			require.ErrorContains(t, err, "stats unavailable")
		}

		require.Zero(t, w.benchmark.S3LoadSeconds)

		for _, op := range recorder.Operations() {
			require.NotContains(t, op.SQL, "DROP")
			require.NotContains(t, op.SQL, "CREATE")
		}
	}
}
