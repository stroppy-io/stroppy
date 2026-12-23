package picodata

import (
	"context"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/stroppy-io/stroppy/v6/pkg/config"
	"github.com/stroppy-io/stroppy/v6/pkg/driver"
	"github.com/stroppy-io/stroppy/v6/pkg/driver/postgres"
	"github.com/stroppy-io/stroppy/v6/pkg/driver/sqldriver"
)

var _ driver.SessionProvider = (*Driver)(nil)

func (d *Driver) SessionCapacity() int {
	if d.sessionPool == nil {
		return 0
	}

	return int(d.sessionPool.Config().MaxConns)
}

func (d *Driver) OpenSession(ctx context.Context) (driver.Session, error) {
	if d.sessionPool == nil {
		return nil, driver.ErrSessionUnsupported
	}

	conn, err := d.sessionPool.Acquire(ctx)
	if err != nil {
		return nil, err
	}

	return sqldriver.NewSession(&sessionConnection{conn: conn}, postgres.NewRows,
		PicoDialect{}, d.logger, d.queryTimeout), nil
}

type sessionConnection struct{ conn *pgxpool.Conn }

func (c *sessionConnection) QueryContext(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	return c.conn.Query(ctx, sql, args...)
}

// PrepareContext binds the processed SQL to this connection without server-side
// PREPARE syntax, which Picodata's SQL layer does not accept.
func (c *sessionConnection) PrepareContext(
	ctx context.Context, sql string,
) (sqldriver.PreparedQuery[pgx.Rows], error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	return &sessionPrepared{conn: c.conn, sql: sql}, nil
}

func (c *sessionConnection) Begin(context.Context, config.TxIsolationLevel) (sqldriver.TxConn[pgx.Rows], error) {
	return nil, ErrTransactionsUnsupported
}

func (c *sessionConnection) Close(context.Context) error {
	c.conn.Release()

	return nil
}

func (c *sessionConnection) Valid() bool { return !c.conn.Conn().IsClosed() }

type sessionPrepared struct {
	conn *pgxpool.Conn
	sql  string
}

func (p *sessionPrepared) QueryContext(ctx context.Context, args ...any) (pgx.Rows, error) {
	return p.conn.Query(ctx, p.sql, args...)
}

func (p *sessionPrepared) Close(context.Context) error { return nil }
