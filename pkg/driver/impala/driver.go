// Package impala implements the driver.Driver interface over the HiveServer2
// protocol (bippio/go-impala). Impala is a query engine: queries run against
// catalog tables whose data lives in Apache Iceberg/Parquet files on S3, and
// inserts are rejected.
package impala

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

	_ "github.com/beltran/gohive/v2" // registers the "hive" database/sql driver
)

var errUnsupported = errors.New("impala driver: inserts are not supported")

func init() {
	driver.RegisterDriver(config.DriverTypeImpala, func(ctx context.Context, opts driver.Options) (driver.Driver, error) {
		return NewDriver(ctx, opts)
	})
}

// Driver executes queries through a database/sql connection to Impala.
type Driver struct {
	db      *sql.DB
	lg      *zap.Logger
	timeout time.Duration
}

var _ driver.Driver = (*Driver)(nil)

func NewDriver(ctx context.Context, opts driver.Options) (*Driver, error) {
	lg := opts.Logger
	if lg == nil {
		lg = logger.Global().Named("impala")
	}

	if opts.Config == nil || opts.Config.URL == "" {
		return nil, fmt.Errorf("%w: url is required", errUnsupported)
	}

	dsn, err := hiveDSN(opts.Config.URL)
	if err != nil {
		return nil, err
	}

	db, err := sql.Open("hive", dsn)
	if err != nil {
		return nil, fmt.Errorf("open impala: %w", err)
	}

	if err := sqldriver.ApplySQLConfig(db, opts.Config.SQL); err != nil {
		db.Close()

		return nil, fmt.Errorf("apply sql config: %w", err)
	}

	if err := sqldriver.WaitForDB(ctx, lg, &sqldriver.DBPinger{DB: db}, 0); err != nil {
		db.Close()

		return nil, err
	}

	return &Driver{db: db, lg: lg, timeout: opts.QueryTimeout}, nil
}

func (d *Driver) PoolMaxConns() int { return d.db.Stats().MaxOpenConnections }

func (d *Driver) PoolStats() driver.PoolSnapshot {
	return sqldriver.PoolSnapshot(d.db, "main SQL pool only")
}

func (d *Driver) Insert(context.Context, *driver.InsertRequest) (*stats.Query, error) {
	return nil, errUnsupported
}

// hiveDSN translates the workload's impala:// scheme to the underlying hive
// client and injects the default database that client requires.
func hiveDSN(raw string) (string, error) {
	dsn := raw
	if rest, ok := strings.CutPrefix(dsn, "impala://"); ok {
		dsn = "hive://" + rest
	}

	parsed, err := url.Parse(dsn)
	if err != nil {
		return "", fmt.Errorf("parse impala url: %w", err)
	}

	if parsed.Scheme != "hive" {
		return "", fmt.Errorf("%w: url must use impala:// or hive://", errUnsupported)
	}

	if parsed.Host == "" {
		return "", fmt.Errorf("%w: url must name a host", errUnsupported)
	}

	if parsed.Path == "" || parsed.Path == "/" {
		parsed.Path = "/default"
	}

	return parsed.String(), nil
}

func trimStatement(sqlStr string) string {
	// HS2 rejects the statement terminator that baked workload assets carry.
	return strings.TrimSuffix(strings.TrimSpace(sqlStr), ";")
}

func (d *Driver) RunQuery(
	ctx context.Context, sqlStr string, args map[string]any,
) (*driver.QueryResult, error) {
	return sqldriver.RunQuery(ctx, d.db, sqldriver.NewRows, dialect{}, d.lg, trimStatement(sqlStr), args, d.timeout)
}

func (d *Driver) Begin(context.Context, config.TxIsolationLevel) (driver.Tx, error) {
	return &tx{driver: d}, nil
}

func (*Driver) ClassifyError(error) driver.ErrorFacts { return driver.ErrorFacts{} }

func (d *Driver) Teardown(context.Context) error { return d.db.Close() }

// tx is a pass-through: Impala has no transaction statements.
type tx struct {
	driver *Driver
}

func (t *tx) RunQuery(ctx context.Context, sqlStr string, args map[string]any) (*driver.QueryResult, error) {
	return t.driver.RunQuery(ctx, sqlStr, args)
}

func (*tx) Commit(context.Context) error { return nil }

func (*tx) Rollback(context.Context) error { return nil }

func (*tx) Isolation() config.TxIsolationLevel { return config.TxIsolationLevelUnspecified }

// dialect binds positional '?' placeholders, matching the HS2 protocol.
type dialect struct{}

func (dialect) Placeholder(int) string { return "?" }

func (dialect) Convert(v any) (any, error) { return v, nil }

func (dialect) Deduplicate() bool { return false }

func (dialect) StatementTimeoutHint(sqlStr string, _ time.Duration) (string, bool) {
	return sqlStr, false
}

func (dialect) StatementDeadline(timeout time.Duration) time.Duration { return timeout }
