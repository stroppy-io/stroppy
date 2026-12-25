package mysql

import (
	"database/sql"
	"database/sql/driver"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/stroppy-io/stroppy/v6/pkg/config"
)

func TestSessionCloseAfterBadConnection(t *testing.T) {
	t.Parallel()

	backend := &isolationTestConnection{}
	db := sql.OpenDB(isolationTestConnector{connection: backend})

	t.Cleanup(func() { require.NoError(t, db.Close()) })

	conn, err := db.Conn(t.Context())
	require.NoError(t, err)
	require.ErrorIs(t, conn.Raw(func(any) error { return driver.ErrBadConn }), driver.ErrBadConn)
	require.True(t, backend.closed)

	session := &sessionConnection{conn}
	require.False(t, session.Valid())
	require.NoError(t, session.Close(t.Context()))
}

func assertMySQLSessionValidReturnsFalse(t *testing.T, session *sessionConnection) {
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

func TestSessionValidDuringActiveTransaction(t *testing.T) {
	t.Parallel()

	backend := &isolationTestConnection{}
	db := sql.OpenDB(isolationTestConnector{connection: backend})

	t.Cleanup(func() { require.NoError(t, db.Close()) })

	conn, err := db.Conn(t.Context())
	require.NoError(t, err)

	session := &sessionConnection{conn}
	tx, err := session.Begin(t.Context(), config.TxIsolationLevelReadCommitted)
	require.NoError(t, err)

	backend.invalid = true

	assertMySQLSessionValidReturnsFalse(t, session)

	require.NoError(t, tx.Rollback(t.Context()))
	require.NoError(t, session.Close(t.Context()))
}

func TestSessionValidDuringActiveCursor(t *testing.T) {
	t.Parallel()

	backend := &isolationTestConnection{}
	db := sql.OpenDB(isolationTestConnector{connection: backend})

	t.Cleanup(func() { require.NoError(t, db.Close()) })

	conn, err := db.Conn(t.Context())
	require.NoError(t, err)

	session := &sessionConnection{conn}
	rows, err := session.QueryContext(t.Context(), "SELECT 1")
	require.NoError(t, err)

	defer func() { require.NoError(t, rows.Close()) }()

	backend.invalid = true

	assertMySQLSessionValidReturnsFalse(t, session)

	require.NoError(t, rows.Err())
	require.NoError(t, rows.Close())
	require.NoError(t, session.Close(t.Context()))
}
