package picodata

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
)

func statementContextError(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}

	ctxErr := ctx.Err()
	if ctxErr == nil || errors.Is(err, ctxErr) {
		return err
	}

	return errors.Join(ctxErr, err)
}

func preserveStatementRows(ctx context.Context, rows pgx.Rows, err error) (pgx.Rows, error) {
	if rows != nil {
		rows = &contextRows{
			Rows: rows,
			preserve: func(err error) error {
				return statementContextError(ctx, err)
			},
		}
	}

	return rows, statementContextError(ctx, err)
}

type contextRows struct {
	pgx.Rows
	preserve func(error) error
	err      error
}

func (r *contextRows) Next() bool {
	if r.Rows.Next() {
		return true
	}

	r.err = r.preserve(r.Rows.Err())

	return false
}

func (r *contextRows) Err() error {
	if r.err == nil {
		r.err = r.preserve(r.Rows.Err())
	}

	return r.err
}
