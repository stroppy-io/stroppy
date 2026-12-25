package ydb

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"io"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/stroppy-io/stroppy/v6/pkg/config"
)

type sessionTestConnection struct {
	valid  atomic.Bool
	closed atomic.Bool
}

func (c *sessionTestConnection) Prepare(string) (driver.Stmt, error) { return nil, driver.ErrSkip }

func (c *sessionTestConnection) Close() error {
	c.closed.Store(true)

	return nil
}

func (c *sessionTestConnection) Begin() (driver.Tx, error) { return sessionTestTx{}, nil }

func (c *sessionTestConnection) BeginTx(context.Context, driver.TxOptions) (driver.Tx, error) {
	return sessionTestTx{}, nil
}

func (c *sessionTestConnection) IsValid() bool { return c.valid.Load() }

func (c *sessionTestConnection) QueryContext(context.Context, string, []driver.NamedValue) (driver.Rows, error) {
	return &sessionTestRows{}, nil
}

type sessionTestTx struct{}

func (sessionTestTx) Commit() error   { return nil }
func (sessionTestTx) Rollback() error { return nil }

type sessionTestRows struct{}

func (*sessionTestRows) Columns() []string         { return []string{"value"} }
func (*sessionTestRows) Close() error              { return nil }
func (*sessionTestRows) Next([]driver.Value) error { return io.EOF }

type sessionTestConnector struct{ conn driver.Conn }

func (c sessionTestConnector) Connect(context.Context) (driver.Conn, error) {
	return c.conn, nil
}

func (sessionTestConnector) Driver() driver.Driver { return sessionTestDriver{} }

type sessionTestDriver struct{}

func (sessionTestDriver) Open(string) (driver.Conn, error) { return nil, driver.ErrSkip }

func assertSessionValidReturnsFalse(t *testing.T, session *sessionConnection) {
	t.Helper()

	done := make(chan bool, 1)
	go func() { done <- session.Valid() }()

	select {
	case valid := <-done:
		require.False(t, valid)
	case <-time.After(2 * time.Second):
		t.Fatal("sessionConnection.Valid deadlocked")
	}
}

func TestSessionConnectionValidDuringActiveTransaction(t *testing.T) {
	backend := &sessionTestConnection{}
	backend.valid.Store(true)

	db := sql.OpenDB(sessionTestConnector{conn: backend})

	t.Cleanup(func() { require.NoError(t, db.Close()) })

	conn, err := db.Conn(t.Context())
	require.NoError(t, err)

	session := &sessionConnection{conn: conn}
	tx, err := session.Begin(t.Context(), config.TxIsolationLevelSerializable)
	require.NoError(t, err)

	backend.valid.Store(false)

	assertSessionValidReturnsFalse(t, session)

	require.NoError(t, tx.Rollback(t.Context()))
	require.NoError(t, session.Close(t.Context()))
}

func TestSessionConnectionValidDuringActiveCursor(t *testing.T) {
	backend := &sessionTestConnection{}
	backend.valid.Store(true)

	db := sql.OpenDB(sessionTestConnector{conn: backend})

	t.Cleanup(func() { require.NoError(t, db.Close()) })

	conn, err := db.Conn(t.Context())
	require.NoError(t, err)

	session := &sessionConnection{conn: conn}
	rows, err := session.QueryContext(t.Context(), "SELECT 1")
	require.NoError(t, err)

	defer func() { require.NoError(t, rows.Close()) }()

	backend.valid.Store(false)

	assertSessionValidReturnsFalse(t, session)

	require.NoError(t, rows.Err())
	require.NoError(t, rows.Close())
	require.NoError(t, session.Close(t.Context()))
}
