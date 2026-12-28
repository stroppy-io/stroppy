// Package trino implements the driver.Driver interface over the Trino Go
// client (database/sql). Trino is a query engine: the driver answers read
// queries against catalogs backed by object storage and rejects inserts.
package trino

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/stroppy-io/stroppy/v6/pkg/common/logger"
	"github.com/stroppy-io/stroppy/v6/pkg/config"
	"github.com/stroppy-io/stroppy/v6/pkg/driver"
	"github.com/stroppy-io/stroppy/v6/pkg/driver/sqldriver"
	"github.com/stroppy-io/stroppy/v6/pkg/driver/stats"

	_ "github.com/trinodb/trino-go-client/trino" // registers the database/sql driver
)

var (
	errUnsupported        = errors.New("trino driver: inserts are not supported")
	errManagedTransaction = errors.New("trino driver: managed transactions are not supported")
)

func init() {
	driver.RegisterDriver(config.DriverTypeTrino, func(ctx context.Context, opts driver.Options) (driver.Driver, error) {
		return NewDriver(ctx, opts)
	})
}

// Driver executes queries through a database/sql connection to Trino.
type Driver struct {
	db      *sql.DB
	dsn     string
	lg      *zap.Logger
	timeout time.Duration
}

var _ driver.Driver = (*Driver)(nil)

func NewDriver(ctx context.Context, opts driver.Options) (*Driver, error) {
	lg := opts.Logger
	if lg == nil {
		lg = logger.Global().Named("trino")
	}

	if opts.Config == nil || opts.Config.URL == "" {
		return nil, fmt.Errorf("%w: url is required", errUnsupported)
	}

	if err := validateTrinoURL(opts.Config.URL); err != nil {
		return nil, err
	}

	db, err := sql.Open("trino", opts.Config.URL)
	if err != nil {
		return nil, fmt.Errorf("open trino: %w", err)
	}

	if err := sqldriver.ApplySQLConfig(db, opts.Config.SQL); err != nil {
		db.Close()

		return nil, fmt.Errorf("apply sql config: %w", err)
	}

	if err := sqldriver.WaitForDB(ctx, lg, &sqldriver.DBPinger{DB: db}, 0); err != nil {
		db.Close()

		return nil, err
	}

	return &Driver{db: db, dsn: opts.Config.URL, lg: lg, timeout: opts.QueryTimeout}, nil
}

func (d *Driver) PoolMaxConns() int { return d.db.Stats().MaxOpenConnections }

func (d *Driver) PoolStats() driver.PoolSnapshot {
	return sqldriver.PoolSnapshot(d.db, "main SQL pool only")
}

func (d *Driver) Insert(context.Context, *driver.InsertRequest) (*stats.Query, error) {
	return nil, errUnsupported
}

func validateTrinoURL(raw string) error {
	parsed, err := url.Parse(raw)
	if err != nil {
		// url.Error repeats the raw URL, which can contain credentials.
		var urlErr *url.Error
		if errors.As(err, &urlErr) {
			err = urlErr.Err
		}

		return fmt.Errorf("parse trino url: %w", err)
	}

	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return fmt.Errorf("%w: url must use http:// or https://", errUnsupported)
	}

	if parsed.Host == "" {
		return fmt.Errorf("%w: url must name a host", errUnsupported)
	}

	return nil
}

func trimStatement(sqlStr string) string {
	// Trino rejects the statement terminator that baked workload assets carry.
	return strings.TrimSuffix(strings.TrimSpace(sqlStr), ";")
}

func (d *Driver) RunQuery(
	ctx context.Context, sqlStr string, args map[string]any,
) (*driver.QueryResult, error) {
	if driver.LiteralSQL(ctx) {
		return sqldriver.RunQueryLiteral(ctx, d.db, sqldriver.NewRows, dialect{}, d.lg,
			trimStatement(sqlStr), d.timeout)
	}

	return sqldriver.RunQuery(ctx, d.db, sqldriver.NewRows, dialect{}, d.lg, trimStatement(sqlStr), args, d.timeout)
}

func (d *Driver) Begin(_ context.Context, level config.TxIsolationLevel) (driver.Tx, error) {
	switch level {
	case config.TxIsolationLevelConnectionOnly, config.TxIsolationLevelNone:
		return &tx{driver: d, iso: level}, nil
	default:
		return nil, fmt.Errorf("%w: use conn or none", errManagedTransaction)
	}
}

func (*Driver) ClassifyError(error) driver.ErrorFacts { return driver.ErrorFacts{} }

func (d *Driver) Teardown(context.Context) error { return d.db.Close() }

// tx is a pass-through: Trino commits statements immediately, so Commit and
// Rollback have nothing to do and queries use the shared pool.
type tx struct {
	driver *Driver
	iso    config.TxIsolationLevel
}

func (t *tx) RunQuery(ctx context.Context, sqlStr string, args map[string]any) (*driver.QueryResult, error) {
	return t.driver.RunQuery(ctx, sqlStr, args)
}

func (*tx) Commit(context.Context) error { return nil }

func (*tx) Rollback(context.Context) error { return nil }

func (t *tx) Isolation() config.TxIsolationLevel { return t.iso }

// dialect binds positional '?' placeholders, matching the Trino HTTP protocol.
type dialect struct{}

func (dialect) Placeholder(int) string { return "?" }

func (dialect) Convert(v any) (any, error) { return v, nil }

func (dialect) Deduplicate() bool { return false }

func (dialect) StatementTimeoutHint(sqlStr string, _ time.Duration) (string, bool) {
	return sqlStr, false
}

func (dialect) StatementDeadline(timeout time.Duration) time.Duration { return timeout }
