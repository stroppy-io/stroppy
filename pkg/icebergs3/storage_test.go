package icebergs3

import (
	"context"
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
