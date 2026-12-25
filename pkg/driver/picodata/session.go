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
	d.sessionMu.Lock()
	defer d.sessionMu.Unlock()

	if d.sessionConfig == nil {
		return 0
	}

	return int(d.sessionConfig.MaxConns)
}

func (d *Driver) OpenSession(ctx context.Context) (driver.Session, error) {
	pool, err := d.sessionPoolFor(ctx)
	if err != nil {
		return nil, err
	}

	conn, err := pool.Acquire(ctx)
	if err != nil {
		return nil, err
	}

	return sqldriver.NewSession(&sessionConnection{conn: conn}, postgres.NewRows,
		PicoDialect{}, d.logger, d.queryTimeout), nil
}

// picodata-go does not expose connection acquisition, so retained sessions use
// a pool created on first use from the configured endpoint without idle
// minimums. Keeping it lazy avoids extra connections for runs without sessions.
func (d *Driver) sessionPoolFor(ctx context.Context) (*pgxpool.Pool, error) {
	d.sessionMu.Lock()
	defer d.sessionMu.Unlock()

	if d.sessionPool != nil {
		return d.sessionPool, nil
	}

	if d.sessionConfig == nil {
		return nil, driver.ErrSessionUnsupported
	}

	pool, err := pgxpool.NewWithConfig(ctx, d.sessionConfig.Copy())
	if err != nil {
		return nil, err
	}

	d.sessionPool = pool

	return pool, nil
}

func sessionPoolConfig(base *pgxpool.Config) *pgxpool.Config {
	cfg := base.Copy()
	cfg.MinConns = 0
	cfg.MinIdleConns = 0

	return cfg
}

type sessionConnection struct{ conn *pgxpool.Conn }

func (c *sessionConnection) QueryContext(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	rows, err := c.conn.Query(ctx, sql, args...)

	return preserveStatementRows(ctx, rows, err)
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
	rows, err := p.conn.Query(ctx, p.sql, args...)

	return preserveStatementRows(ctx, rows, err)
}

func (p *sessionPrepared) Close(context.Context) error { return nil }
