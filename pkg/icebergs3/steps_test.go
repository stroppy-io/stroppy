package icebergs3

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/stroppy-io/stroppy/v6/pkg/bench"
)

func TestWrapCloseStepsClosesOnEarlierFailure(t *testing.T) {
	actionErr := errors.New("create failed")
	closed := 0

	closeAction := func(context.Context, *bench.Bench) error {
		closed++

		return nil
	}

	steps := WrapCloseSteps([]CloseStep{
		{Name: "create_tables", Action: func(context.Context, *bench.Bench) error { return actionErr }},
		{Name: "load_data", Action: func(context.Context, *bench.Bench) error { return nil }},
	}, func(string) bool { return true }, false, closeAction)

	require.ErrorIs(t, steps[0].Action(context.Background(), nil), actionErr)
	require.Equal(t, 1, closed)
}

func TestWrapCloseStepsClosesAfterLastEnabledStep(t *testing.T) {
	closed := 0

	closeAction := func(context.Context, *bench.Bench) error {
		closed++

		return nil
	}

	steps := WrapCloseSteps([]CloseStep{
		{Name: "create_tables", Action: func(context.Context, *bench.Bench) error { return nil }},
		{Name: "load_data", Action: func(context.Context, *bench.Bench) error { return nil }},
		{Name: "verify", Action: func(context.Context, *bench.Bench) error { return nil }},
	}, func(name string) bool { return name != "verify" }, false, closeAction)

	require.NoError(t, steps[0].Action(context.Background(), nil))
	require.Zero(t, closed)

	require.NoError(t, steps[1].Action(context.Background(), nil))
	require.Equal(t, 1, closed)
}

func TestWrapCloseStepsLeavesActionsAloneWhenCloseStepEnabled(t *testing.T) {
	closed := 0

	steps := WrapCloseSteps([]CloseStep{
		{Name: "load_data", Action: func(context.Context, *bench.Bench) error { return nil }},
	}, func(string) bool { return true }, true, func(context.Context, *bench.Bench) error {
		closed++

		return nil
	})

	require.NoError(t, steps[0].Action(context.Background(), nil))
	require.Zero(t, closed)
}
