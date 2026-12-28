package tpch

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/apache/iceberg-go/catalog"
	"github.com/apache/iceberg-go/table"
	"github.com/stretchr/testify/require"

	"github.com/stroppy-io/stroppy/v6/pkg/bench"
	"github.com/stroppy-io/stroppy/v6/pkg/bench/testkit"
	"github.com/stroppy-io/stroppy/v6/pkg/record"
	"github.com/stroppy-io/stroppy/v6/pkg/report"
)

func TestIcebergLoadEvidence(t *testing.T) {
	now := time.Now().UTC()
	load := s3LoadReport{
		Namespace: "tpch", ScaleFactor: 1, CatalogURI: "http://localhost:8181",
		Warehouse: "s3://warehouse", CompletedAt: &now,
	}
	loader := s3Workload{scaleFactor: 1, namespace: load.Namespace, warehouse: load.Warehouse, catalogURI: load.CatalogURI}
	_, err := loader.loadSchema()
	require.NoError(t, err)

	load.SchemaSHA256 = loader.report.SchemaSHA256

	for _, name := range tpchTables {
		load.Tables = append(load.Tables, s3TableStat{Name: name, UUID: name, Rows: 1, SnapshotID: 2})
	}

	for _, test := range []struct {
		name   string
		modify func(*s3LoadReport)
	}{
		{"append", func(s *s3LoadReport) { s.CompletedAt = nil }},
		{"scale", func(s *s3LoadReport) { s.ScaleFactor++ }},
		{"namespace", func(s *s3LoadReport) { s.Namespace = "other" }},
		{"schema", func(s *s3LoadReport) { s.SchemaSHA256 = "other" }},
		{"warehouse", func(s *s3LoadReport) { s.Warehouse = "s3://other" }},
		{"catalog", func(s *s3LoadReport) { s.CatalogURI = "http://localhost:8182" }},
		{"missing", func(s *s3LoadReport) { s.Tables = s.Tables[:7] }},
		{"duplicate", func(s *s3LoadReport) { s.Tables[1] = s.Tables[0] }},
		{"snapshot", func(s *s3LoadReport) { s.Tables[1].SnapshotID = 0 }},
		{"identity", func(s *s3LoadReport) { s.Tables[1].UUID = "" }},
	} {
		t.Run(test.name, func(t *testing.T) {
			i := icebergBenchmark{loader: loader}
			candidate := load
			candidate.Tables = append([]s3TableStat(nil), load.Tables...)
			test.modify(&candidate)
			require.ErrorIs(t, i.acceptLoad(&candidate), errBenchmarkMode)
			i.skipVerification = true
			require.ErrorIs(t, i.acceptLoad(&candidate), errBenchmarkMode)
		})
	}

	i := icebergBenchmark{loader: loader, loadReport: filepath.Join(t.TempDir(), "load.json")}
	require.NoError(t, i.acceptLoad(&load))
	require.Equal(t, "verified_report", i.verification())
	require.Equal(t, int64(2), i.loader.identities["orders"].SnapshotID)
	require.Equal(t, "lineitem", i.loader.identities["lineitem"].UUID)

	i.skipVerification = true
	require.Equal(t, "skipped", i.verification())

	data, err := json.Marshal(load)
	require.NoError(t, err)

	run := report.Run{Status: report.StatusFailed, Workload: S3.Name, WorkloadReports: []report.WorkloadReport{
		{Kind: "tpch.s3_load", Status: report.WorkloadReportOK, Data: data},
	}}
	for _, status := range []report.Status{report.StatusFailed, report.StatusCompleted} {
		run.Status = status
		contents, err := json.Marshal(&run)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(i.loadReport, contents, 0o600))

		err = i.readReport(t.Context(), nil)
		if status == report.StatusFailed {
			require.ErrorIs(t, err, errBenchmarkMode)
		} else {
			require.NoError(t, err)
		}
	}
}

func TestIcebergRefreshLiterals(t *testing.T) {
	for _, driver := range []bench.DriverTypeName{bench.DriverTrino, bench.DriverImpala} {
		require.False(t, refreshAtomic(driver))

		exec := &recordingRefreshExecutor{}
		require.NoError(t, insertRefreshRowsForDriver(t.Context(), exec, "orders", refreshOrderColumns,
			[][]any{{int64(9), int64(1), "O", 71.2, "1996-01-02", "1-URGENT", "Clerk", int64(0), "it's late"}}, driver))
		require.Len(t, exec.statements, 1)
		require.Empty(t, exec.statements[0].args)
		require.Contains(t, exec.statements[0].sql,
			"VALUES (9,1,'O',71.20,DATE '1996-01-02','1-URGENT','Clerk',0,'it''s late')")
	}
}

func TestIcebergRefreshRejectsFilteredSetup(t *testing.T) {
	catalog, err := bench.NewCatalog(Test)
	require.NoError(t, err)

	for _, test := range []struct{ mode, omitted string }{
		{"full", "read_load_report"},
		{"full", "provision_iceberg"},
		{"full", "cleanup_iceberg"},
		{"full", "full/run_2/power_rf2"},
		{"power", "power/run_1/power_rf2"},
		{"throughput", "throughput/run_1/throughput_refresh"},
	} {
		_, err := catalog.ResolveRun(Test.Name, bench.RunOptions{
			Drivers: map[string]bench.DriverConfig{"default": {Kind: bench.DriverImpala}},
			Params:  bench.ParamInputs{CLI: map[string]string{"mode": test.mode, "load-report": "load.json"}},
			NoSteps: []string{test.omitted},
		})
		require.ErrorIs(t, err, errBenchmarkMode, test.omitted)
	}
}

func TestIcebergFreshLoadChecksEveryNameBeforeCreating(t *testing.T) {
	var checked []string

	err := checkFreshTables(t.Context(), "tpch", func(_ context.Context, id table.Identifier) (*table.Table, error) {
		checked = append(checked, id[1])
		if id[1] == "lineitem" {
			return &table.Table{}, nil
		}

		return nil, catalog.ErrNoSuchTable
	})
	require.ErrorIs(t, err, errS3Configuration)
	require.Equal(t, tpchTables[:], checked)
}

func TestIcebergCleanupAfterLostCreateReply(t *testing.T) {
	i := icebergBenchmark{database: "test_copy", loader: s3Workload{warehouse: "s3a://warehouse"}}
	recorder := &record.Recorder{}
	recorder.Reply("CREATE DATABASE test_copy LOCATION 's3a://warehouse/test_copy'",
		record.Response{Err: context.DeadlineExceeded})

	test := bench.Test{Name: "impala-copy", Define: func(d *bench.Def) error {
		d.Execution.Step("provision", i.createDatabase)
		d.Execution.Step("teardown", i.cleanup, bench.Always(time.Minute))

		return d.Execution.Err()
	}}
	_, err := testkit.Record(t.Context(), test, recorder, bench.RunOptions{})
	require.ErrorIs(t, err, context.DeadlineExceeded)

	var sql []string

	for _, op := range recorder.Operations() {
		if op.SQL != "" {
			sql = append(sql, op.SQL)
		}
	}

	require.Equal(t, []string{
		"CREATE DATABASE test_copy LOCATION 's3a://warehouse/test_copy'", "USE default",
		"DROP DATABASE IF EXISTS test_copy",
	}, sql)
}

func TestIcebergCustomerKeyBound(t *testing.T) {
	catalog, err := bench.NewCatalog(Test, S3)
	require.NoError(t, err)

	for _, name := range []string{Test.Name, S3.Name} {
		params := map[string]string{"scale-factor": "10000"}

		options := bench.RunOptions{Params: bench.ParamInputs{CLI: params}}
		if name == Test.Name {
			params["mode"] = "full"
			options.Drivers = map[string]bench.DriverConfig{"default": {Kind: bench.DriverImpala}}
		}

		_, err = catalog.ResolveRun(name, options)
		require.NoError(t, err)

		params["scale-factor"] = "30000"
		_, err = catalog.ResolveRun(name, options)
		require.ErrorIs(t, err, errS3Configuration)
	}
}

func TestIcebergSchemaMismatchStopsBeforeReset(t *testing.T) {
	recorder := &record.Recorder{}
	recorder.Reply("SELECT current_schema", record.Response{Rows: [][]any{{"other"}}})

	test := bench.Test{Name: "trino-schema", Define: func(d *bench.Def) error {
		w := &workload{driverType: bench.DriverTrino}
		w.iceberg.loader = s3Workload{reset: true, namespace: "tpch", catalogURI: "http://127.0.0.1:0"}
		g := d.Execution.Graph("trino")
		g.Mode("full", "full", w.iceberg.setup(d, g, w)...)

		return g.Run("full")
	}}
	run, err := testkit.Record(t.Context(), test, recorder, bench.RunOptions{})
	require.ErrorContains(t, err, "Trino schema must match namespace")

	for _, step := range run.Steps {
		if step.Name == "create_tables" {
			require.Equal(t, "blocked", step.Status)
		}
	}
}

func TestIcebergCleanupReopensInvalidSession(t *testing.T) {
	i := icebergBenchmark{database: "test_copy", created: true}

	const first = "DROP TABLE IF EXISTS test_copy.region"

	recorder := &record.Recorder{}
	recorder.Reply(first, record.Response{Err: bench.ErrSessionInvalidated})
	recorder.Reply(first, record.Response{})

	test := bench.Test{Name: "impala-cleanup", Define: func(d *bench.Def) error {
		d.Execution.Step("cleanup", i.cleanup)

		return d.Execution.Err()
	}}
	_, err := testkit.Record(t.Context(), test, recorder, bench.RunOptions{})
	require.NoError(t, err)

	var sessions []uint64

	for _, op := range recorder.Operations() {
		if op.SQL == first || op.SQL == "DROP DATABASE IF EXISTS test_copy" {
			sessions = append(sessions, op.Session)
		}
	}

	require.Len(t, sessions, 3)
	require.NotEqual(t, sessions[0], sessions[1])
	require.Equal(t, sessions[1], sessions[2])
}
