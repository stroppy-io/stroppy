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
