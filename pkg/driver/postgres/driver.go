package postgres

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/zap"

	"github.com/stroppy-io/stroppy/v6/pkg/common/logger"
	"github.com/stroppy-io/stroppy/v6/pkg/config"
	"github.com/stroppy-io/stroppy/v6/pkg/driver"
	"github.com/stroppy-io/stroppy/v6/pkg/driver/postgres/pool"
	"github.com/stroppy-io/stroppy/v6/pkg/driver/sqldriver"
)

const dbConnectionTimeout = 5 * time.Second

func init() {
	// CockroachDB and YugabyteDB speak the postgres wire, so they share this
	// implementation: nothing below branches on the kind. What differs per engine —
	// the SQL asset and the transaction defaults — is the workload's business.
	for _, kind := range []config.DriverType{
		config.DriverTypePostgres,
		config.DriverTypeCRDB,
		config.DriverTypeYugabyte,
	} {
		driver.RegisterDriver(
			kind,
			func(ctx context.Context, opts driver.Options) (driver.Driver, error) {
				return NewDriver(ctx, opts)
			},
		)
	}
}

type Executor interface {
	Exec(ctx context.Context, sql string, arguments ...any) (pgconn.CommandTag, error)
	ExecContext(ctx context.Context, sql string, arguments ...any) (pgconn.CommandTag, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryContext(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	CopyFrom(
		ctx context.Context,
		tableName pgx.Identifier,
		columnNames []string,
		rowSrc pgx.CopyFromSource,
	) (int64, error)
	BeginTx(ctx context.Context, txOptions pgx.TxOptions) (pgx.Tx, error)
	Acquire(ctx context.Context) (*pgxpool.Conn, error)

	Ping(ctx context.Context) error
	Config() *pgxpool.Config
	Close()
}

type Driver struct {
	logger       *zap.Logger
	pool         Executor
	bulkSize     int
	queryTimeout time.Duration
	options      driver.Options
	loadConn     *pgx.Conn
}

var _ driver.Driver = new(Driver)

func NewDriver(
	ctx context.Context,
	opts driver.Options,
) (d *Driver, err error) {
	lg := opts.Logger
	if lg == nil {
		lg = logger.Global().Named(pool.DriverLoggerName)
	}

	const defaultBulkSize = 2500

	d = &Driver{
		logger:       lg,
		bulkSize:     defaultBulkSize,
		queryTimeout: opts.QueryTimeout,
		options:      opts,
	}

	cfg := opts.Config

	if cfg.BulkSize != nil {
		d.bulkSize = int(cfg.GetBulkSize())
	}

	d.pool, err = pool.NewPool(ctx, cfg, d.logger.Named(pool.LoggerName))
	if err != nil {
		return nil, err
	}

	// Apply a custom network dialer when provided.
	if opts.DialFunc != nil {
		poolCfg := d.pool.Config()
		poolCfg.ConnConfig.DialFunc = opts.DialFunc

		d.pool.Close()

		d.pool, err = pool.NewWithConfig(ctx, poolCfg)
		if err != nil {
			return nil, err
		}
	}

	d.logger.Debug("Checking db connection...", zap.String("url", logger.RedactDSN(cfg.URL)))

	// TODO: make waiting optional
	err = sqldriver.WaitForDB(ctx, d.logger, d.pool, dbConnectionTimeout)
	if err != nil {
		d.pool.Close()

		return nil, err
	}

	return d, nil
}

func (d *Driver) PoolStats() driver.PoolSnapshot {
	provider, ok := d.pool.(interface{ Stat() *pgxpool.Stat })
	if !ok {
		return driver.PoolSnapshot{Reason: "executor does not expose pgx pool statistics"}
	}

	stats := provider.Stat()

	return driver.PoolSnapshot{
		Backend: "pgxpool", Scope: "all driver operations", Supported: true,
		MaxConnections: int64(stats.MaxConns()), Open: int64(stats.TotalConns()),
		InUse: int64(stats.AcquiredConns()), Idle: int64(stats.IdleConns()),
		WaitCount: stats.EmptyAcquireCount(), WaitDuration: stats.EmptyAcquireWaitTime(),
		Canceled: stats.CanceledAcquireCount(),
	}
}

func (d *Driver) PoolMaxConns() int {
	cfg := d.pool.Config()
	if cfg == nil {
		return 0
	}

	return int(cfg.MaxConns)
}

func (d *Driver) Begin(ctx context.Context, isolation config.TxIsolationLevel) (driver.Tx, error) {
	if isolation == config.TxIsolationLevelConnectionOnly {
		conn, err := d.pool.Acquire(ctx)
		if err != nil {
			return nil, err
		}

		return NewConnOnlyTx(conn, d.logger, d.queryTimeout), nil
	}

	if driver.FoldBegin(d.options.Config) {
		conn, err := d.pool.Acquire(ctx)
		if err != nil {
			return nil, err
		}

		return d.foldedTx(conn, isolation), nil
	}

	pgxTx, err := d.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: toTxIsoLevel(isolation)})
	if err != nil {
		return nil, err
	}

	return newTx(pgxTx, isolation, d), nil
}

func (d *Driver) Teardown(context.Context) error {
	d.logger.Debug("Driver Teardown Start")
	d.pool.Close()
	d.logger.Debug("Driver Teardown End")

	return nil
}

// RunQuery executes sql with named :arg placeholders and returns rows cursor.
func (d *Driver) RunQuery(
	ctx context.Context,
	sql string,
	args map[string]any,
) (*driver.QueryResult, error) {
	query := statementQuery{query: d.pool.QueryContext}

	return sqldriver.RunQuery(ctx, query, NewRows, PgxDialect{}, d.logger, sql, args, d.queryTimeout)
}
