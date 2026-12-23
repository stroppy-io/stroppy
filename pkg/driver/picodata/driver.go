package picodata

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/picodata/picodata-go"
	"go.uber.org/zap"

	"github.com/stroppy-io/stroppy/v6/pkg/common/logger"
	"github.com/stroppy-io/stroppy/v6/pkg/config"
	"github.com/stroppy-io/stroppy/v6/pkg/driver"
	"github.com/stroppy-io/stroppy/v6/pkg/driver/postgres"
	"github.com/stroppy-io/stroppy/v6/pkg/driver/postgres/pool"
	"github.com/stroppy-io/stroppy/v6/pkg/driver/sqldriver"
)

const (
	LoggerName          = "picodata-driver"
	dbConnectionTimeout = 5 * time.Second
)

func init() {
	driver.RegisterDriver(
		config.DriverTypePicodata,
		func(ctx context.Context, opts driver.Options) (driver.Driver, error) {
			return NewDriver(ctx, opts)
		},
	)
}

type Executor interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	ExecContext(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryContext(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	Ping(ctx context.Context) error
	Close()
	Config() *pgxpool.Config
}

// PoolX wraps *picodata.Pool and adds ExecContext/QueryContext to satisfy Executor.
type PoolX struct {
	*picodata.Pool
}

func (p *PoolX) ExecContext(
	ctx context.Context,
	sql string,
	args ...any,
) (pgconn.CommandTag, error) {
	return p.Exec(ctx, sql, args...)
}

func (p *PoolX) QueryContext(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	return p.Query(ctx, sql, args...)
}

// Driver implements the driver.Driver interface for Picodata DB.
type Driver struct {
	logger        *zap.Logger
	pool          Executor
	sessionMu     sync.Mutex
	sessionConfig *pgxpool.Config
	sessionPool   *pgxpool.Pool
	bulkSize      int
	queryTimeout  time.Duration
}

func (*Driver) PoolStats() driver.PoolSnapshot {
	return driver.PoolSnapshot{
		Backend: "pgxpool", Scope: "SDK-managed per-instance pools",
		Reason: "Picodata SDK does not expose per-instance pool statistics",
	}
}

func (d *Driver) PoolMaxConns() int {
	cfg := d.pool.Config()
	if cfg == nil {
		return 0
	}

	return int(cfg.MaxConns)
}

// NewDriver creates a new Picodata driver instance.
func NewDriver(
	ctx context.Context,
	opts driver.Options,
) (d *Driver, err error) {
	lg := opts.Logger
	if lg == nil {
		lg = logger.Global().Named(LoggerName)
	}

	const defaultBulkSize = 2500

	cfg := opts.Config

	d = &Driver{
		logger:       lg,
		bulkSize:     defaultBulkSize,
		queryTimeout: opts.QueryTimeout,
	}

	if cfg.BulkSize != nil {
		d.bulkSize = int(cfg.GetBulkSize())
	}

	d.logger.Debug("Connecting to Picodata...", zap.String("url", logger.RedactDSN(cfg.URL)))

	const maxConnPerInstance = 20

	parsedConfig, err := pool.ParseConfig(cfg, d.logger)
	if err != nil {
		return nil, fmt.Errorf("failed to parse config: %w", err)
	}

	afterConnect := parsedConfig.AfterConnect
	parsedConfig.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
		if afterConnect != nil {
			if err := afterConnect(ctx, conn); err != nil {
				return err
			}
		}

		preferNumericText(conn.TypeMap())

		return nil
	}

	conn, err := picodata.NewWithConfig(ctx,
		parsedConfig,
		picodata.WithDisableTopologyManaging(),
		picodata.WithMaxConnPerInstance(maxConnPerInstance),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to connect to Picodata: %w", err)
	}

	if opts.DialFunc != nil {
		poolCfg := conn.Config()
		poolCfg.ConnConfig.DialFunc = opts.DialFunc

		conn.Close()

		conn, err = picodata.NewWithConfig(ctx, poolCfg,
			picodata.WithDisableTopologyManaging(),
			picodata.WithMaxConnPerInstance(maxConnPerInstance),
		)
		if err != nil {
			return nil, fmt.Errorf("can't start reconfigured picodataPool: %w", err)
		}
	}

	d.pool = &PoolX{conn}

	sessionConfig := conn.Config().Copy()
	sessionConfig.MinConns = 0
	sessionConfig.MinIdleConns = 0
	d.sessionConfig = sessionConfig

	d.logger.Debug("Checking db connection...", zap.String("url", logger.RedactDSN(cfg.URL)))

	if err := sqldriver.WaitForDB(ctx, d.logger, d.pool, dbConnectionTimeout); err != nil {
		d.pool.Close()

		return nil, err
	}

	d.logger.Debug("Successfully connected to Picodata")

	return d, nil
}

// Teardown closes the connection to Picodata.
func (d *Driver) Teardown(_ context.Context) error {
	d.logger.Debug("Driver Teardown Start")

	d.sessionMu.Lock()
	sessionPool := d.sessionPool
	d.sessionPool = nil
	d.sessionMu.Unlock()

	if sessionPool != nil {
		sessionPool.Close()
	}

	if d.pool != nil {
		d.pool.Close()
	}

	d.logger.Debug("Driver Teardown End")

	return nil
}

// RunQuery executes sql with named :arg placeholders and returns rows cursor.
func (d *Driver) RunQuery(
	ctx context.Context,
	sql string,
	args map[string]any,
) (*driver.QueryResult, error) {
	return sqldriver.RunQuery(
		ctx,
		d.pool,
		postgres.NewRows,
		PicoDialect{},
		d.logger,
		sql,
		args,
		d.queryTimeout,
	)
}

var (
	ErrNativeUnsupported       = errors.New("NATIVE insert is not supported in Picodata yet")
	ErrTransactionsUnsupported = errors.New("transactions are not supported in Picodata yet")
)

func (d *Driver) Begin(ctx context.Context, isolation config.TxIsolationLevel) (driver.Tx, error) {
	return nil, ErrTransactionsUnsupported
}
