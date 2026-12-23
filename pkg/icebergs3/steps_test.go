package icebergs3

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/stroppy-io/stroppy/v6/pkg/bench"
)

func TestCloseAfterRunsCloseOnSuccessAndError(t *testing.T) {
	actionErr := errors.New("step failed")
	closeErr := errors.New("close failed")
	closed := 0

	closeAction := func(context.Context, *bench.Bench) error {
		closed++

		return closeErr
	}

	err := CloseAfter(func(context.Context, *bench.Bench) error { return nil }, closeAction)(
		context.Background(), nil)
	require.ErrorIs(t, err, closeErr)
	require.Equal(t, 1, closed)

	err = CloseAfter(func(context.Context, *bench.Bench) error { return actionErr }, closeAction)(
		context.Background(), nil)
	require.ErrorIs(t, err, actionErr)
	require.ErrorIs(t, err, closeErr)
	require.Equal(t, 2, closed)
}
