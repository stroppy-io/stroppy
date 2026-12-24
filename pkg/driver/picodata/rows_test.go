package picodata

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/pashagolub/pgxmock/v6"
	"github.com/stretchr/testify/require"

	"github.com/stroppy-io/stroppy/v6/pkg/driver"
	"github.com/stroppy-io/stroppy/v6/pkg/driver/postgres"
)

type terminalErrorRows struct {
	pgx.Rows
	err error
}

func (*terminalErrorRows) Next() bool { return false }
func (r *terminalErrorRows) Err() error {
	return r.err
}

func TestPreserveStatementRowsPreservesCancellation(t *testing.T) {
	t.Parallel()

	parent, cancelParent := context.WithCancel(context.Background())
	baseRows := pgxmock.NewRows([]string{"value"}).Kind()
	pgErr := &pgconn.PgError{Code: "57014"}

	rows, err := preserveStatementRows(parent, &terminalErrorRows{Rows: baseRows, err: pgErr}, nil)
	require.NoError(t, err)

	wrapped := postgres.NewRows(rows)

	cancelParent()

	require.False(t, wrapped.Next())

	err = wrapped.Err()
	require.ErrorIs(t, err, context.Canceled)
	require.ErrorIs(t, err, pgErr)
	require.Equal(t, driver.ErrorKindCanceled, (*Driver)(nil).ClassifyError(err).Kind)
}

func TestStatementContextErrorJoinsContext(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	pgErr := &pgconn.PgError{Code: "57014"}
	err := statementContextError(ctx, pgErr)
	require.ErrorIs(t, err, context.Canceled)
	require.ErrorIs(t, err, pgErr)
}
