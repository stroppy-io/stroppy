package trino

import (
	"context"
	"database/sql"
	sqldriverapi "database/sql/driver"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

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

func TestSingleAttemptSessionDoesNotReplayWrites(t *testing.T) {
	var posts atomic.Int32

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			posts.Add(1)
			w.WriteHeader(http.StatusGatewayTimeout)

			return
		}

		_, _ = w.Write([]byte("{}"))
	}))
	defer server.Close()

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	url := strings.Replace(server.URL, "http://", "http://trino@", 1) + "?request_retry_max_attempts=2"
	d, err := NewDriver(ctx, driver.Options{Config: &config.DriverConfig{URL: url}})
	require.NoError(t, err)

	defer d.Teardown(ctx)

	session, err := d.OpenSession(WithSingleAttempt(ctx))
	require.NoError(t, err)
	_, err = session.RunQuery(ctx, "INSERT INTO orders VALUES (1)", nil)
	require.Error(t, err)
	require.NoError(t, session.Close(ctx))
	require.EqualValues(t, 1, posts.Load())

	session, err = d.OpenSession(ctx)
	require.NoError(t, err)
	_, err = session.RunQuery(ctx, "SELECT 1", nil)
	require.Error(t, err)
	require.NoError(t, session.Close(ctx))
	require.EqualValues(t, 3, posts.Load())
}
