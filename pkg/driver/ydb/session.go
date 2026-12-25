package ydb

import (
	"context"
	"database/sql"
	sqldriverapi "database/sql/driver"
	"errors"

	"github.com/stroppy-io/stroppy/v6/pkg/config"
	"github.com/stroppy-io/stroppy/v6/pkg/driver"
	"github.com/stroppy-io/stroppy/v6/pkg/driver/sqldriver"
)

var (
	_ driver.SessionProvider = (*Driver)(nil)
	// Raw treats driver.ErrBadConn as a request to close the Conn; during an
	// active transaction or cursor that close blocks on the Conn's closemu.
	errInvalidSessionConnection = errors.New("session connection is invalid")
)

func (d *Driver) SessionCapacity() int { return d.db.Stats().MaxOpenConnections }

func (d *Driver) OpenSession(ctx context.Context) (driver.Session, error) {
	conn, err := d.db.Conn(ctx)
	if err != nil {
		return nil, err
	}

	return sqldriver.NewSession(&sessionConnection{conn: conn, defaultIsolation: d.defaultIsolation},
		sqldriver.NewRows, d.dialect, d.logger, d.queryTimeout), nil
}

type sessionConnection struct {
	conn             *sql.Conn
	defaultIsolation config.TxIsolationLevel
}

func (c *sessionConnection) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	return c.conn.QueryContext(ctx, query, args...)
}

// PrepareContext returns a statement bound to this connection without asking
// YDB to prepare server-side SQL; query execution stays inside the session's
// current transaction when the statement runs through RunPrepared.
func (c *sessionConnection) PrepareContext(
	ctx context.Context, query string,
) (sqldriver.PreparedQuery[*sql.Rows], error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	return &sessionPrepared{conn: c.conn, sql: query}, nil
}

func (c *sessionConnection) Begin(
	ctx context.Context, isolation config.TxIsolationLevel,
) (sqldriver.TxConn[*sql.Rows], error) {
	if isolation == config.TxIsolationLevelUnspecified {
		isolation = c.defaultIsolation
	}

	tx, err := c.conn.BeginTx(ctx, &sql.TxOptions{Isolation: sqldriver.IsolationToSQL(isolation)})
	if err != nil {
		return nil, err
	}

	return &sessionTransaction{SQLTxAdapter: sqldriver.SQLTxAdapter{Tx: tx}, tx: tx}, nil
}

func (c *sessionConnection) Close(context.Context) error {
	err := c.conn.Close()
	if errors.Is(err, sql.ErrConnDone) {
		return nil
	}

	return err
}

func (c *sessionConnection) Valid() bool {
	return c.conn.Raw(func(conn any) error {
		if validator, ok := conn.(sqldriverapi.Validator); ok && !validator.IsValid() {
			return errInvalidSessionConnection
		}

		return nil
	}) == nil
}

type sessionPrepared struct {
	conn *sql.Conn
	sql  string
}

func (p *sessionPrepared) QueryContext(ctx context.Context, args ...any) (*sql.Rows, error) {
	return p.conn.QueryContext(ctx, p.sql, args...)
}

func (p *sessionPrepared) Close(context.Context) error { return nil }

type sessionTransaction struct {
	sqldriver.SQLTxAdapter
	tx *sql.Tx
}

func (t *sessionTransaction) QueryPrepared(
	ctx context.Context, statement sqldriver.PreparedQuery[*sql.Rows], args ...any,
) (*sql.Rows, error) {
	prepared, ok := statement.(*sessionPrepared)
	if !ok {
		return nil, driver.ErrSessionMismatch
	}

	return t.tx.QueryContext(ctx, prepared.sql, args...)
}
