package icebergs3

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPrepareRetryCallsOnRetryWithoutTouchingStorage(t *testing.T) {
	cfg := &Config{}
	attempts := 0

	err := cfg.prepareRetry(context.Background(), "lineitem", 0, LoadOptions{
		Reset: true,
		OnRetry: func(attempt int, table string) {
			require.Equal(t, 0, attempt)
			require.Equal(t, "lineitem", table)

			attempts++
		},
	})
	require.NoError(t, err)
	require.Equal(t, 1, attempts)

	err = cfg.prepareRetry(context.Background(), "lineitem", 0, LoadOptions{Reset: false})
	require.ErrorIs(t, err, ErrConfiguration)
}

func TestPurgePathsRemovesOnlyGivenFiles(t *testing.T) {
	root := t.TempDir()
	remove := filepath.Join(root, "remove.parquet")
	keep := filepath.Join(root, "keep.parquet")

	require.NoError(t, os.WriteFile(remove, []byte("remove"), 0o600))
	require.NoError(t, os.WriteFile(keep, []byte("keep"), 0o600))

	require.NoError(t, PurgePaths(context.Background(), nil, []string{remove}))
	require.NoFileExists(t, remove)
	require.FileExists(t, keep)
}

func TestIdentityOfNilTable(t *testing.T) {
	require.Equal(t, TableIdentity{}, IdentityOf(nil))
}
