package icebergs3

import (
	"context"
	"os"
	"path/filepath"
	"strings"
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

func TestResetTempNamesAreUniqueAndMatchOnlyTheirTable(t *testing.T) {
	first, err := newResetTempToken()
	require.NoError(t, err)
	second, err := newResetTempToken()
	require.NoError(t, err)
	require.NotEqual(t, first, second)
	require.Len(t, first, resetTempTokenLen)

	firstTemp := resetTempName("lineitem", first)
	secondTemp := resetTempName("lineitem", second)
	require.NotEqual(t, firstTemp, secondTemp)
	require.True(t, isResetTempName(firstTemp, "lineitem"))
	require.True(t, isResetTempName(secondTemp, "lineitem"))
	require.False(t, isResetTempName(firstTemp, "orders"))
	require.False(t, isResetTempName(resetTempName("orders", first), "lineitem"))
	require.False(t, isResetTempName(resetTempPrefix+"lineitem", "lineitem"))
	require.False(t, isResetTempName(resetTempPrefix+"lineitem_short", "lineitem"))
	require.False(t, isResetTempName(resetTempPrefix+"lineitem_"+strings.Repeat("z", resetTempTokenLen), "lineitem"))
}
