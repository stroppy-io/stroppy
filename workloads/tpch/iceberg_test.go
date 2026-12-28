package tpch

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/stroppy-io/stroppy/v6/pkg/bench"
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

	for _, name := range []string{"read_load_report", "provision_iceberg", "cleanup_iceberg", "full/run_2/power_rf2"} {
		_, err := catalog.ResolveRun(Test.Name, bench.RunOptions{
			Drivers: map[string]bench.DriverConfig{"default": {Kind: bench.DriverImpala}},
			Params:  bench.ParamInputs{CLI: map[string]string{"mode": "full", "load-report": "load.json"}},
			NoSteps: []string{name},
		})
		require.ErrorIs(t, err, errBenchmarkMode, name)
	}
}
