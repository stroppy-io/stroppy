package icebergs3

import (
	"context"
	"errors"

	"github.com/stroppy-io/stroppy/v6/pkg/bench"
)

// CloseStep pairs a step name with its action for catalog cleanup wrapping.
type CloseStep struct {
	Name   string
	Action bench.Action
}

// WrapCloseSteps closes a workload-owned catalog when the explicit close_catalog
// step is filtered out. Earlier enabled steps close on failure; the last
// enabled step closes on both success and failure.
func WrapCloseSteps(
	steps []CloseStep, enabled func(string) bool, closeEnabled bool, closeAction bench.Action,
) []CloseStep {
	if closeEnabled {
		return steps
	}

	lastEnabled := ""

	for _, step := range steps {
		if enabled(step.Name) {
			lastEnabled = step.Name
		}
	}

	wrapped := make([]CloseStep, len(steps))

	for index, step := range steps {
		action := step.Action

		switch {
		case !enabled(step.Name):
		case step.Name == lastEnabled:
			action = closeAfter(action, closeAction)
		default:
			action = closeOnError(action, closeAction)
		}

		wrapped[index] = CloseStep{Name: step.Name, Action: action}
	}

	return wrapped
}

func closeAfter(action, closeAction bench.Action) bench.Action {
	return func(ctx context.Context, b *bench.Bench) (err error) {
		defer func() {
			err = errors.Join(err, closeAction(context.Background(), b))
		}()

		return action(ctx, b)
	}
}

func closeOnError(action, closeAction bench.Action) bench.Action {
	return func(ctx context.Context, b *bench.Bench) error {
		err := action(ctx, b)
		if err != nil {
			err = errors.Join(err, closeAction(context.Background(), b))
		}

		return err
	}
}
