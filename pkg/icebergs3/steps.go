package icebergs3

import (
	"context"
	"errors"

	"github.com/stroppy-io/stroppy/v6/pkg/bench"
)

// CloseAfter runs closeAction after action, joining any close error. Workloads
// wrap their last enabled step with it when close_catalog is filtered out.
func CloseAfter(action, closeAction bench.Action) bench.Action {
	return func(ctx context.Context, b *bench.Bench) (err error) {
		defer func() {
			err = errors.Join(err, closeAction(context.Background(), b))
		}()

		return action(ctx, b)
	}
}
