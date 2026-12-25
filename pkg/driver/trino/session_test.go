package trino

import (
	"context"
	"database/sql"
	sqldriverapi "database/sql/driver"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/stroppy-io/stroppy/v6/pkg/config"
	"github.com/stroppy-io/stroppy/v6/pkg/driver"
)

func TestSessionRejectsManagedTransactionsAndPreparedStatements(t *testing.T) {
	session := &sqlSession{}

	_, err := session.Prepare(context.Background(), "q", "SELECT 1")
	require.ErrorIs(t, err, driver.ErrSessionUnsupported)

	for _, level := range []config.TxIsolationLevel{
		config.TxIsolationLevelUnspecified,
		config.TxIsolationLevelReadCommitted,
		config.TxIsolationLevelRepeatableRead,
		config.TxIsolationLevelSerializable,
	} {
		_, err := session.Begin(context.Background(), level)
		require.ErrorIs(t, err, errManagedTransaction)
	}

	for _, level := range []config.TxIsolationLevel{
		config.TxIsolationLevelConnectionOnly,
		config.TxIsolationLevelNone,
	} {
		tx, err := session.Begin(context.Background(), level)
		require.NoError(t, err)
		require.Equal(t, level, tx.Isolation())
		require.NoError(t, tx.Commit(context.Background()))
		require.NoError(t, tx.Rollback(context.Background()))

		_, err = tx.RunPrepared(context.Background(), nil, nil)
		require.ErrorIs(t, err, driver.ErrSessionUnsupported)
	}
}

func TestSessionErrorMarksDeadConnectionsInvalidated(t *testing.T) {
	for _, err := range []error{sql.ErrConnDone, sqldriverapi.ErrBadConn} {
		require.ErrorIs(t, sessionError(err), driver.ErrSessionInvalidated)
		require.ErrorIs(t, sessionError(err), err)
	}

	other := errors.New("query failed")
	require.ErrorIs(t, sessionError(other), other)
	require.NotErrorIs(t, sessionError(other), driver.ErrSessionInvalidated)
}

func TestSessionRowsMarkDeadConnectionsInvalidated(t *testing.T) {
	for _, err := range []error{sql.ErrConnDone, sqldriverapi.ErrBadConn} {
		rows := &sessionRows{Rows: errorRows{err: err}}
		require.ErrorIs(t, rows.Err(), driver.ErrSessionInvalidated)
		require.ErrorIs(t, rows.Close(), driver.ErrSessionInvalidated)
	}
}

func TestSessionCloseNormalizesDeadConnections(t *testing.T) {
	require.NoError(t, sessionCloseError(sql.ErrConnDone))
	require.NoError(t, sessionCloseError(sqldriverapi.ErrBadConn))

	other := errors.New("close failed")
	require.ErrorIs(t, sessionCloseError(other), other)
}

type errorRows struct {
	err error
}

func (r errorRows) Columns() []string   { return nil }
func (r errorRows) Next() bool          { return false }
func (r errorRows) Values() []any       { return nil }
func (r errorRows) ReadAll(int) [][]any { return nil }
func (r errorRows) Err() error          { return r.err }
func (r errorRows) Close() error        { return r.err }
