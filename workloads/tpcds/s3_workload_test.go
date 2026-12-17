package tpcds

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/stroppy-io/stroppy/v6/pkg/bench"
)

func TestS3VerifyRequiresLoadedTables(t *testing.T) {
	w := &s3Workload{}
	require.ErrorIs(t, w.verify(context.Background(), nil), errS3Configuration)
}

func TestS3PropertiesCarryNoCredentials(t *testing.T) {
	w := &s3Workload{endpoint: "https://s3.example.com", region: "eu-west-1"}
	props := w.properties()

	require.Equal(t, "https://s3.example.com", props["s3.endpoint"])
	require.Equal(t, "eu-west-1", props["s3.region"])
	require.NotContains(t, props, "s3.access-key-id")
	require.NotContains(t, props, "s3.secret-access-key")
	require.NotContains(t, props, "credential")
}

func TestS3CatalogPropertiesCarryAuth(t *testing.T) {
	w := &s3Workload{
		endpoint:               "https://s3.example.com",
		catalogCredential:      "client:secret",
		catalogScope:           "PRINCIPAL_ROLE:ALL",
		catalogOAuth2ServerURI: "https://polaris.example.com/api/catalog/v1/oauth/tokens",
	}
	props := w.catalogProperties()

	require.Equal(t, "https://s3.example.com", props["s3.endpoint"])
	require.Equal(t, "client:secret", props["credential"])
	require.Equal(t, "PRINCIPAL_ROLE:ALL", props["scope"])
	require.Equal(t, "https://polaris.example.com/api/catalog/v1/oauth/tokens", props["oauth2-server-uri"])
	require.NotContains(t, w.properties(), "credential")
}

func TestS3CatalogWarehouseFallsBackToWarehouse(t *testing.T) {
	w := &s3Workload{warehouse: "s3://warehouse/lakehouse"}
	require.Equal(t, "s3://warehouse/lakehouse", w.catalogWarehouseName())

	w.catalogWarehouse = "polaris_catalog"
	require.Equal(t, "polaris_catalog", w.catalogWarehouseName())
}

func TestPurgeDataPrefixRemovesOnlyDatasetFiles(t *testing.T) {
	root := t.TempDir()
	data := filepath.Join(root, "data")
	require.NoError(t, os.MkdirAll(data, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(data, "part.parquet"), []byte("stale"), 0o600))
	keep := filepath.Join(root, "keep.txt")
	require.NoError(t, os.WriteFile(keep, []byte("keep"), 0o600))

	require.NoError(t, purgeDataPrefix(context.Background(), nil, data))
	require.NoDirExists(t, data)
	require.FileExists(t, keep)
}

func TestPrefixEmptyDetectsObjects(t *testing.T) {
	root := filepath.Join(t.TempDir(), "data")
	require.NoError(t, os.MkdirAll(root, 0o755))

	empty, err := prefixEmpty(context.Background(), nil, root)
	require.NoError(t, err)
	require.True(t, empty)

	require.NoError(t, os.WriteFile(filepath.Join(root, "part.parquet"), []byte("x"), 0o600))

	empty, err = prefixEmpty(context.Background(), nil, root)
	require.NoError(t, err)
	require.False(t, empty)
}

func TestLoadContributionSumsTableStats(t *testing.T) {
	w := &s3Workload{report: s3LoadReport{
		ScaleFactor: 1, SchemaSHA256: "0123456789abcdef",
		Tables: []s3TableStat{
			{Name: "a", Rows: 2, Files: 1, Bytes: 10},
			{Name: "b", Rows: 3, Files: 2, Bytes: 20},
		},
	}}

	contribution, err := w.loadContribution(bench.ReportContext{})
	require.NoError(t, err)

	value, ok := contribution.Data.(s3LoadReport)
	require.True(t, ok)
	require.Equal(t, int64(5), value.TotalRows)
	require.Equal(t, 3, value.TotalFiles)
	require.Equal(t, int64(30), value.TotalBytes)
}

func TestValidateS3LoadTargetsRejectsUnsafeValues(t *testing.T) {
	err := validateS3LoadTargets("http://localhost:8181", "s3://warehouse", "tpcds", "http://localhost:19000")
	if err != nil {
		t.Fatalf("valid targets rejected: %v", err)
	}

	cases := []struct {
		catalog, warehouse, namespace, endpoint string
	}{
		{"http://localhost:8181", "/tmp/warehouse", "tpcds", ""},
		{"http://localhost:8181", "s3://", "tpcds", ""},
		{"http://localhost:8181", "s3://warehouse", "../escape", ""},
		{"http://localhost:8181", "s3://warehouse", "tpcds", "ftp://localhost"},
		{"localhost:8181", "s3://warehouse", "tpcds", ""},
		{"http://localhost:8181", "s3://warehouse?", "tpcds", ""},
		{"http://localhost:8181", "s3://warehouse#", "tpcds", ""},
	}

	for _, tc := range cases {
		if err := validateS3LoadTargets(tc.catalog, tc.warehouse, tc.namespace, tc.endpoint); err == nil {
			t.Fatalf("unsafe target accepted: %+v", tc)
		}
	}
}

func TestRedactURLRemovesCredentials(t *testing.T) {
	redacted := redactURL("http://user:token@catalog:8181/v1?secret=1#fragment")
	require.Equal(t, "http://catalog:8181/v1", redacted)
}
