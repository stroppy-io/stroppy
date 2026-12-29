package tpch

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/apache/iceberg-go/catalog"
	"github.com/apache/iceberg-go/table"
	"github.com/stretchr/testify/require"

	"github.com/stroppy-io/stroppy/v6/pkg/bench"
	"github.com/stroppy-io/stroppy/v6/pkg/bench/mpp"
	"github.com/stroppy-io/stroppy/v6/pkg/bench/testkit"
	"github.com/stroppy-io/stroppy/v6/pkg/icebergs3"
	"github.com/stroppy-io/stroppy/v6/pkg/record"
	"github.com/stroppy-io/stroppy/v6/pkg/report"
)

func TestIcebergLoadEvidence(t *testing.T) {
	now := time.Now().UTC()
	load := s3LoadReport{
		Namespace: "tpch", ScaleFactor: 1, CatalogURI: "http://localhost:8181",
		Warehouse: "s3://warehouse", CatalogWarehouse: "s3://warehouse", CompletedAt: &now,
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
		{"selector", func(s *s3LoadReport) { s.CatalogWarehouse = "other" }},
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

func TestImpalaResetCannotSkipBinding(t *testing.T) {
	catalog, err := bench.NewCatalog(Test)
	require.NoError(t, err)
	_, err = catalog.ResolveRun(Test.Name, bench.RunOptions{
		Drivers: map[string]bench.DriverConfig{"default": {Kind: bench.DriverImpala}},
		Params:  bench.ParamInputs{CLI: map[string]string{"mode": "full", "iceberg-reset": "true"}},
		NoSteps: []string{"check_schema"},
	})
	require.ErrorContains(t, err, "check_schema")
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
	require.ErrorContains(t, err, "s3a://warehouse/test_copy")
	require.ErrorContains(t, err, "reconcile")

	var sql []string

	for _, op := range recorder.Operations() {
		if op.SQL != "" {
			sql = append(sql, op.SQL)
		}
	}

	require.Equal(t, []string{
		"SET SYNC_DDL=1", "CREATE DATABASE test_copy LOCATION 's3a://warehouse/test_copy'",
		"SET SYNC_DDL=0", "USE default",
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

func requireBlockedCreateTables(t *testing.T, run *report.Run) {
	t.Helper()

	for _, step := range run.Steps {
		if step.Name == "create_tables" {
			require.Equal(t, "blocked", step.Status)

			return
		}
	}

	t.Fatal("missing create_tables step")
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

	requireBlockedCreateTables(t, run)
}

func TestImpalaCleanupFailureNamesDatabase(t *testing.T) {
	i := icebergBenchmark{database: "test_copy", loader: s3Workload{warehouse: "s3a://warehouse"}}
	recorder := &record.Recorder{}
	recorder.Reply("SET SYNC_DDL=0", record.Response{Err: context.DeadlineExceeded})

	test := bench.Test{Name: "impala-cleanup", Define: func(d *bench.Def) error {
		d.Execution.Step("provision", i.createDatabase)
		d.Execution.Step("teardown", i.cleanup, bench.Always(time.Minute))

		return d.Execution.Err()
	}}
	_, err := testkit.Record(t.Context(), test, recorder, bench.RunOptions{})
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.ErrorContains(t, err, "reconcile database test_copy at s3a://warehouse/test_copy")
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

	var sessions, configured []uint64

	for _, op := range recorder.Operations() {
		if op.SQL == "SET SYNC_DDL=0" {
			configured = append(configured, op.Session)
		}

		if op.SQL == first || op.SQL == "DROP DATABASE IF EXISTS test_copy" {
			sessions = append(sessions, op.Session)
		}
	}

	require.Len(t, sessions, 3)
	require.NotEqual(t, sessions[0], sessions[1])
	require.Equal(t, sessions[1], sessions[2])
	require.Equal(t, sessions[:2], configured)
}

func bindingCatalog(t *testing.T, warehouse string) string {
	t.Helper()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("unexpected catalog mutation: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)

			return
		}

		w.Header().Set("Content-Type", "application/json")

		if r.URL.Path == "/v1/namespaces/tpch/tables" {
			_, _ = w.Write([]byte(`{"identifiers":[{"namespace":["tpch"],"name":"region"}]}`))

			return
		}

		if r.URL.Path == "/v1/config" {
			_, _ = w.Write([]byte(`{"defaults":{},"overrides":{}}`))

			return
		}

		_, _ = fmt.Fprintf(w, `{"metadata-location":"%s/tpch/region/metadata/expected.json",
			"metadata":{"format-version":2,"table-uuid":"dc3c93ef-b8ff-4806-a579-45b60930a584",
			"location":"%s/tpch/region","last-updated-ms":1,"last-column-id":1,
			"last-sequence-number":1,"current-snapshot-id":42,
			"snapshots":[{"snapshot-id":42,"timestamp-ms":1,"sequence-number":1,"schema-id":0,
			"summary":{"operation":"append"},"manifest-list":"%s/tpch/region/metadata/snap.avro"}],
			"snapshot-log":[{"timestamp-ms":1,"snapshot-id":42}],
			"schemas":[{"type":"struct","schema-id":0,"fields":[{"id":1,"name":"id","required":false,"type":"int"}]}],
			"current-schema-id":0,"partition-specs":[{"spec-id":0,"fields":[]}],"default-spec-id":0,
			"last-partition-id":999,"sort-orders":[{"order-id":0,"fields":[]}],"default-sort-order-id":0}}`,
			warehouse, warehouse, warehouse)
	}))
	t.Cleanup(server.Close)

	return server.URL
}

func TestIcebergCatalogMismatchBeforeReset(t *testing.T) {
	uri := bindingCatalog(t, "s3://warehouse")

	recorder := &record.Recorder{}
	recorder.Reply("SELECT current_schema", record.Response{Rows: [][]any{{"tpch"}}})
	recorder.Reply(`SELECT file FROM "region$metadata_log_entries" ORDER BY "timestamp" DESC, file DESC LIMIT 1`,
		record.Response{Rows: [][]any{{"s3://other/tpch/region/metadata/other.json"}}})

	test := bench.Test{Name: "trino-catalog", Define: func(d *bench.Def) error {
		w := &workload{driverType: bench.DriverTrino}
		w.iceberg.loader = s3Workload{reset: true, namespace: "tpch", catalogURI: uri, warehouse: "s3://warehouse"}
		g := d.Execution.Graph("trino")
		g.Mode("full", "full", w.iceberg.setup(d, g, w)...)

		return g.Run("full")
	}}
	run, err := testkit.Record(t.Context(), test, recorder, bench.RunOptions{})
	require.ErrorContains(t, err, "Trino metadata differs")
	requireBlockedCreateTables(t, run)
}

func TestFailedIcebergLoadDoesNotClaimVerification(t *testing.T) {
	path := filepath.Join(t.TempDir(), "missing.json")
	recorder := &record.Recorder{}
	recorder.Reply("SELECT current_schema", record.Response{Rows: [][]any{{"tpch"}}})

	test := bench.Test{Name: "missing-load", Define: func(d *bench.Def) error {
		w := &workload{driverType: bench.DriverTrino, scaleFactor: 1}
		w.iceberg.loader = s3Workload{
			namespace: "tpch", catalogURI: "http://localhost:8181",
			warehouse: "s3://warehouse", scaleFactor: 1,
		}

		w.iceberg.loadReport = path
		if err := w.loadSQL(d, false); err != nil {
			return err
		}

		return w.executeMode(d, nil, modeOptions{name: "full", firstSet: 1})
	}}
	run, err := testkit.Record(t.Context(), test, recorder, bench.RunOptions{})
	require.ErrorIs(t, err, os.ErrNotExist)

	for _, part := range run.WorkloadReports {
		if part.Kind == "tpch.benchmark" {
			var state benchmarkReport
			require.NoError(t, json.Unmarshal(part.Data, &state))
			require.Empty(t, state.LoadVerification)
			require.Nil(t, state.QphHAtSize)

			return
		}
	}

	t.Fatal("missing benchmark report")
}

func TestIcebergInterruptedResetBlocksCombinedLoad(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		switch r.Method + " " + r.URL.Path {
		case "GET /v1/config":
			_, _ = w.Write([]byte(`{"defaults":{},"overrides":{}}`))
		case "GET /v1/namespaces/tpch/tables":
			_, _ = w.Write([]byte(`{"identifiers":[{"namespace":["tpch"],
				"name":"__stroppy_reset_region_0123456789abcdef0123456789abcdef"}]}`))
		default:
			t.Errorf("unexpected catalog operation: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer server.Close()

	i := icebergBenchmark{loader: s3Workload{
		reset: true, namespace: "tpch", catalogURI: server.URL, warehouse: "s3://warehouse",
	}}
	require.ErrorContains(t, i.checkResetTarget(t.Context(), nil), "interrupted reset")
}

func TestImpalaRefreshRequiresCatalogSync(t *testing.T) {
	recorder := &record.Recorder{}
	recorder.Reply("SET SYNC_DDL=1", record.Response{Err: context.Canceled})

	test := bench.Test{Name: "impala-sync", Define: func(d *bench.Def) error {
		w := &workload{driverType: bench.DriverImpala}
		w.iceberg.database = "test_copy"

		d.Execution.Step("refresh", func(ctx context.Context, b *bench.Bench) error {
			_, err := w.modeSession(ctx, b, &mpp.Selection{})

			return err
		})

		return d.Execution.Err()
	}}
	_, err := testkit.Record(t.Context(), test, recorder, bench.RunOptions{})
	require.ErrorIs(t, err, context.Canceled)
}

func TestTrinoSameSnapshotDifferentMetadata(t *testing.T) {
	i := icebergBenchmark{}
	i.loader.report.Tables = []s3TableStat{{Name: "region", SnapshotID: 42, metadataLocation: "verified.json"}}
	recorder := &record.Recorder{}
	recorder.Reply(`SELECT snapshot_id FROM "region$refs" WHERE name='main'`,
		record.Response{Rows: [][]any{{int64(42)}}})
	recorder.Reply(`SELECT file FROM "region$metadata_log_entries" ORDER BY "timestamp" DESC, file DESC LIMIT 1`,
		record.Response{Rows: [][]any{{"other.json"}}})

	test := bench.Test{Name: "trino-metadata", Define: func(d *bench.Def) error {
		d.Execution.Step("prepare", i.checkTrino)

		return d.Execution.Err()
	}}
	_, err := testkit.Record(t.Context(), test, recorder, bench.RunOptions{})
	require.ErrorContains(t, err, "Trino metadata differs")
}

func TestIcebergNonResetLoadCompletion(t *testing.T) {
	w := &s3Workload{identities: map[string]icebergs3.TableIdentity{}}
	for _, name := range tpchTables {
		w.identities[name] = icebergs3.TableIdentity{UUID: name}
	}

	w.recordLoadCompletion()
	require.NotNil(t, w.report.CompletedAt)

	w.report = s3LoadReport{}
	w.identities["lineitem"] = icebergs3.TableIdentity{UUID: "lineitem", SnapshotID: 1}
	w.recordLoadCompletion()
	require.Nil(t, w.report.CompletedAt)
}

func TestIcebergLostCopyReplyNamesDatabase(t *testing.T) {
	i := icebergBenchmark{database: "test_copy", loader: s3Workload{warehouse: "s3a://warehouse"}}

	const ddl = "CREATE TABLE test_copy.region STORED AS ICEBERG AS SELECT * FROM test_copy.source_region"

	recorder := &record.Recorder{}
	recorder.Reply(ddl, record.Response{Err: context.DeadlineExceeded})

	test := bench.Test{Name: "impala-copy", Define: func(d *bench.Def) error {
		d.Execution.Step("copy", func(ctx context.Context, b *bench.Bench) error {
			session, err := b.Session(ctx)
			if err != nil {
				return err
			}

			return i.createImpalaObject(ctx, session, ddl)
		})

		return d.Execution.Err()
	}}
	_, err := testkit.Record(t.Context(), test, recorder, bench.RunOptions{})
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.ErrorContains(t, err, "reconcile database test_copy at s3a://warehouse/test_copy")
}

func TestTrinoTrustStillBindsTarget(t *testing.T) {
	uri := bindingCatalog(t, "s3://warehouse")
	for _, tc := range []struct{ name, uuid, file, want string }{
		{"changed snapshot", "dc3c93ef-b8ff-4806-a579-45b60930a584", "expected.json", ""},
		{"wrong engine catalog", "dc3c93ef-b8ff-4806-a579-45b60930a584", "other.json", "Trino metadata differs"},
		{"replaced table", "other-uuid", "expected.json", "UUID"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			i := icebergBenchmark{skipVerification: true, loader: s3Workload{
				catalogURI: uri, namespace: "tpch", warehouse: "s3://warehouse",
			}}
			i.loader.report.Tables = []s3TableStat{{Name: "region", UUID: tc.uuid, SnapshotID: 41}}
			recorder := &record.Recorder{}
			recorder.Reply(`SELECT file FROM "region$metadata_log_entries" ORDER BY "timestamp" DESC, file DESC LIMIT 1`,
				record.Response{Rows: [][]any{{"s3://warehouse/tpch/region/metadata/" + tc.file}}})
			recorder.Reply("SELECT COUNT(*) FROM orders WHERE o_orderkey=9", record.Response{Rows: [][]any{{int64(0)}}})

			test := bench.Test{Name: "trusted", Define: func(d *bench.Def) error {
				d.Execution.Step("prepare", i.checkTrino)

				return d.Execution.Err()
			}}

			_, err := testkit.Record(t.Context(), test, recorder, bench.RunOptions{})
			if tc.want == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tc.want)
			}
		})
	}
}

func TestImpalaRejectsHistoricalSnapshotBeforeReset(t *testing.T) {
	uri := bindingCatalog(t, "s3a://warehouse")
	raw, err := files.ReadFile("schema.impala.sql")
	require.NoError(t, err)

	recorder := &record.Recorder{}
	recorder.Reply("DESCRIBE FORMATTED test_copy.source_region", record.Response{Rows: [][]any{
		{"Location:", "s3a://warehouse/tpch/region"},
	}})
	recorder.Reply("DESCRIBE HISTORY test_copy.source_region", record.Response{Rows: [][]any{
		{"earlier", "42", "NULL", "TRUE"}, {"current", "43", "42", "TRUE"},
	}})

	test := bench.Test{Name: "impala-snapshot", Define: func(d *bench.Def) error {
		w := &workload{driverType: bench.DriverImpala, schema: bench.ParseSQL(string(raw))}
		w.iceberg.loader = s3Workload{reset: true, namespace: "tpch", catalogURI: uri, warehouse: "s3a://warehouse"}
		w.iceberg.database, w.iceberg.created = "test_copy", true
		g := d.Execution.Graph("impala")
		g.Mode("full", "full", w.iceberg.setup(d, g, w)...)

		return g.Run("full")
	}}
	run, err := testkit.Record(t.Context(), test, recorder, bench.RunOptions{})
	require.ErrorContains(t, err, "Impala current snapshot")
	requireBlockedCreateTables(t, run)
}

func TestImpalaMismatchBlocksCopy(t *testing.T) {
	uri := bindingCatalog(t, "s3a://warehouse")
	raw, err := files.ReadFile("schema.impala.sql")
	require.NoError(t, err)

	for _, skip := range []bool{false, true} {
		recorder := &record.Recorder{}
		recorder.Reply("DESCRIBE FORMATTED test_copy.source_region", record.Response{Rows: [][]any{
			{"Location:", "s3a://other/tpch/region"},
		}})

		test := bench.Test{Name: "impala-copy", Define: func(d *bench.Def) error {
			i := icebergBenchmark{database: "test_copy", created: true, skipVerification: skip, impalaCatalog: "other"}
			i.loader = s3Workload{namespace: "tpch", catalogURI: uri, warehouse: "s3a://warehouse"}
			i.loader.report.Tables = []s3TableStat{
				{Name: "region", UUID: "dc3c93ef-b8ff-4806-a579-45b60930a584", SnapshotID: 41},
			}

			d.Execution.Step("provision", func(ctx context.Context, b *bench.Bench) error {
				return i.provision(ctx, b, bench.ParseSQL(string(raw)))
			})

			return d.Execution.Err()
		}}
		_, err = testkit.Record(t.Context(), test, recorder, bench.RunOptions{})
		require.ErrorContains(t, err, "Impala location")

		for _, op := range recorder.Operations() {
			require.NotContains(t, op.SQL, "CREATE TABLE test_copy.region")
		}
	}
}

func TestImpalaMismatchBlocksReset(t *testing.T) {
	uri := bindingCatalog(t, "s3a://warehouse")
	raw, err := files.ReadFile("schema.impala.sql")
	require.NoError(t, err)

	recorder := &record.Recorder{}
	recorder.Reply("DESCRIBE FORMATTED test_copy.source_region", record.Response{Rows: [][]any{
		{"Location:", "s3a://other/tpch/region"},
	}})

	test := bench.Test{Name: "impala-reset", Define: func(d *bench.Def) error {
		w := &workload{driverType: bench.DriverImpala, schema: bench.ParseSQL(string(raw))}
		w.iceberg.loader = s3Workload{reset: true, namespace: "tpch", catalogURI: uri, warehouse: "s3a://warehouse"}
		w.iceberg.impalaCatalog = "different_rest"
		w.iceberg.database, w.iceberg.created = "test_copy", true
		g := d.Execution.Graph("impala")
		g.Mode("full", "full", w.iceberg.setup(d, g, w)...)

		return g.Run("full")
	}}
	run, err := testkit.Record(t.Context(), test, recorder, bench.RunOptions{})
	require.ErrorContains(t, err, "Impala location")

	requireBlockedCreateTables(t, run)
}
