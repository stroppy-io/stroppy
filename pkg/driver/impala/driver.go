// Package impala implements the driver.Driver interface over the HiveServer2
// protocol (bippio/go-impala). Impala is a query engine: queries run against
// catalog tables whose data lives in Apache Iceberg/Parquet files on S3, and
// inserts are rejected.
package impala

import (
	"context"
	"database/sql"
	stddriver "database/sql/driver"
	"errors"
	"fmt"
	"net/url"
	"reflect"
	"strings"
	"time"

	"github.com/beltran/gohive/v2"
	"go.uber.org/zap"

	"github.com/stroppy-io/stroppy/v6/pkg/common/logger"
	"github.com/stroppy-io/stroppy/v6/pkg/config"
	"github.com/stroppy-io/stroppy/v6/pkg/driver"
	"github.com/stroppy-io/stroppy/v6/pkg/driver/sqldriver"
	"github.com/stroppy-io/stroppy/v6/pkg/driver/stats"
)

var (
	errUnsupported = errors.New("impala driver: inserts are not supported")
	errBoundArgs   = errors.New("impala driver: bound parameters are not supported; use literal SQL")
)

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

	connector, err := (&gohive.Driver{}).OpenConnector(dsn)
	if err != nil {
		return nil, fmt.Errorf("open impala: %w", err)
	}

	db := sql.OpenDB(hiveContextConnector{base: connector})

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

func (d *Driver) SessionCapacity() int { return d.db.Stats().MaxOpenConnections }

func (d *Driver) OpenSession(ctx context.Context) (driver.Session, error) {
	conn, err := d.db.Conn(ctx)
	if err != nil {
		return nil, err
	}

	return &sqlSession{conn: conn, timeout: d.timeout}, nil
}

type sqlSession struct {
	conn    *sql.Conn
	timeout time.Duration
}

var _ driver.Session = (*sqlSession)(nil)

func (s *sqlSession) RunQuery(ctx context.Context, sqlStr string, args map[string]any) (*driver.QueryResult, error) {
	if len(args) > 0 {
		return nil, errBoundArgs
	}

	cancel := context.CancelFunc(func() {})

	if s.timeout > 0 {
		var timeoutCancel context.CancelFunc

		ctx, timeoutCancel = context.WithTimeout(ctx, s.timeout)
		cancel = timeoutCancel
	}

	sqlStr = trimStatement(sqlStr)
	started := time.Now()

	if returnsRows(sqlStr) {
		rows, err := s.conn.QueryContext(ctx, sqlStr)
		if err != nil {
			cancel()

			return nil, hiveMessage(err)
		}

		if err := rows.Err(); err != nil {
			defer cancel()
			defer rows.Close()

			return nil, hiveMessage(err)
		}

		return &driver.QueryResult{
			Stats: &stats.Query{Elapsed: time.Since(started)},
			Rows:  &cancelRows{rows: sqldriver.NewRows(rows), cancel: cancel},
		}, nil
	}

	defer cancel()

	result, err := s.conn.ExecContext(ctx, sqlStr)
	if err != nil {
		return nil, hiveMessage(err)
	}

	if rows, rowErr := result.RowsAffected(); rowErr == nil {
		return &driver.QueryResult{
			Stats: &stats.Query{Elapsed: time.Since(started), Rows: rows}, Rows: emptyRows{},
		}, nil
	}

	return &driver.QueryResult{Stats: &stats.Query{Elapsed: time.Since(started)}, Rows: emptyRows{}}, nil
}

type cancelRows struct {
	rows   driver.Rows
	cancel context.CancelFunc
	done   bool
}

var _ driver.Rows = (*cancelRows)(nil)

func (r *cancelRows) Columns() []string { return r.rows.Columns() }
func (r *cancelRows) Values() []any     { return r.rows.Values() }
func (r *cancelRows) ReadAll(limit int) [][]any {
	var result [][]any

	for r.Next() {
		if limit > 0 && len(result) >= limit {
			break
		}

		result = append(result, r.Values())
	}

	_ = r.Close()

	return result
}

func (r *cancelRows) Err() error {
	err := r.rows.Err()
	if err != nil {
		r.release()
	}

	return err
}

func (r *cancelRows) Next() bool {
	if r.rows.Next() {
		return true
	}

	r.release()

	return false
}

func (r *cancelRows) Close() error {
	defer r.release()

	return r.rows.Close()
}

func (r *cancelRows) release() {
	if !r.done {
		r.done = true
		r.cancel()
	}
}

func (*sqlSession) Prepare(context.Context, string, string) (driver.Prepared, error) {
	return nil, driver.ErrSessionUnsupported
}

func (s *sqlSession) Begin(_ context.Context, level config.TxIsolationLevel) (driver.SessionTx, error) {
	return &sessionTx{session: s, iso: level}, nil
}

func (s *sqlSession) Close(ctx context.Context) error {
	return s.conn.Close()
}

type sessionTx struct {
	session *sqlSession
	iso     config.TxIsolationLevel
}

var _ driver.SessionTx = (*sessionTx)(nil)

func (t *sessionTx) RunQuery(ctx context.Context, sqlStr string, args map[string]any) (*driver.QueryResult, error) {
	return t.session.RunQuery(ctx, sqlStr, args)
}

func (t *sessionTx) RunPrepared(context.Context, driver.Prepared, map[string]any) (*driver.QueryResult, error) {
	return nil, driver.ErrSessionUnsupported
}

func (*sessionTx) Commit(context.Context) error   { return nil }
func (*sessionTx) Rollback(context.Context) error { return nil }
func (t *sessionTx) Isolation() config.TxIsolationLevel {
	return t.iso
}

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

	// gohive panics on an empty auth when it opens the binary transport, and
	// Impala's own HS2 default is NOSASL. An explicit auth always wins.
	query := parsed.Query()
	if query.Get("auth") == "" {
		query.Set("auth", "NOSASL")
		parsed.RawQuery = query.Encode()
	}

	return parsed.String(), nil
}

// hiveContextConnector adapts gohive's legacy QueryContext (which takes
// []driver.Value) to database/sql's context-aware interface. Without it,
// database/sql falls back to Query with a background context, so a statement
// deadline is only checked before the call and never enforced during it.
type hiveContextConnector struct{ base stddriver.Connector }

func (c hiveContextConnector) Connect(ctx context.Context) (stddriver.Conn, error) {
	conn, err := c.base.Connect(ctx)
	if err != nil {
		return nil, err
	}

	return &hiveConn{Conn: conn}, nil
}

func (c hiveContextConnector) Driver() stddriver.Driver { return c.base.Driver() }

type hiveConn struct{ stddriver.Conn }

func (c *hiveConn) QueryContext(
	ctx context.Context, query string, args []stddriver.NamedValue,
) (stddriver.Rows, error) {
	legacy, ok := c.Conn.(interface {
		QueryContext(ctx context.Context, query string, args []stddriver.Value) (stddriver.Rows, error)
	})
	if !ok {
		return nil, stddriver.ErrSkip
	}

	if len(args) > 0 {
		return nil, errBoundArgs
	}

	return legacy.QueryContext(ctx, query, nil)
}

func (c *hiveConn) ExecContext(
	ctx context.Context, query string, args []stddriver.NamedValue,
) (stddriver.Result, error) {
	legacy, ok := c.Conn.(interface {
		ExecContext(ctx context.Context, query string, args []stddriver.Value) (stddriver.Result, error)
	})
	if !ok {
		return nil, stddriver.ErrSkip
	}

	values := make([]stddriver.Value, len(args))
	for i, arg := range args {
		values[i] = arg.Value
	}

	if len(values) > 0 {
		return nil, errBoundArgs
	}

	return legacy.ExecContext(ctx, query, nil)
}

func trimStatement(sqlStr string) string {
	// HS2 rejects the statement terminator that baked workload assets carry.
	return strings.TrimSuffix(strings.TrimSpace(sqlStr), ";")
}

func (d *Driver) RunQuery(
	ctx context.Context, sqlStr string, args map[string]any,
) (*driver.QueryResult, error) {
	sqlStr = trimStatement(sqlStr)

	// gohive returns a nil cursor for statements without a result set; closing
	// that cursor through database/sql panics. ExecContext keeps DML and DDL on
	// the statement-only path.
	if len(args) == 0 && !returnsRows(sqlStr) {
		started := time.Now()

		execCtx := ctx

		if d.timeout > 0 {
			var cancel context.CancelFunc

			execCtx, cancel = context.WithTimeout(ctx, d.timeout)
			defer cancel()
		}

		result, err := d.db.ExecContext(execCtx, sqlStr)
		if err != nil {
			return nil, hiveMessage(err)
		}

		rows, err := result.RowsAffected()
		if err != nil {
			rows = 0
		}

		return &driver.QueryResult{
			Stats: &stats.Query{Elapsed: time.Since(started), Rows: rows},
			Rows:  emptyRows{},
		}, nil
	}

	result, err := sqldriver.RunQuery(ctx, d.db, sqldriver.NewRows, dialect{}, d.lg, sqlStr, args, d.timeout)

	return result, hiveMessage(err)
}

func hiveMessage(err error) error {
	if err == nil {
		return nil
	}

	value := reflect.ValueOf(err)
	if value.Kind() == reflect.Struct {
		if field := value.FieldByName("Message"); field.IsValid() && field.Kind() == reflect.String {
			if message := field.String(); message != "" {
				return fmt.Errorf("%w: %s", err, message)
			}
		}
	}

	return err
}

func returnsRows(sqlStr string) bool {
	sqlStr = strings.TrimSpace(sqlStr)
	for strings.HasPrefix(sqlStr, "--") {
		if index := strings.IndexByte(sqlStr, '\n'); index >= 0 {
			sqlStr = strings.TrimSpace(sqlStr[index+1:])
		} else {
			return false
		}
	}

	fields := strings.Fields(strings.ToLower(sqlStr))
	if len(fields) == 0 {
		return false
	}

	switch fields[0] {
	case "select", "with", "values", "show", "describe", "explain", "set":
		return true
	default:
		return false
	}
}

type emptyRows struct{}

var _ driver.Rows = emptyRows{}

func (emptyRows) Columns() []string   { return nil }
func (emptyRows) Next() bool          { return false }
func (emptyRows) Values() []any       { return nil }
func (emptyRows) ReadAll(int) [][]any { return nil }
func (emptyRows) Err() error          { return nil }
func (emptyRows) Close() error        { return nil }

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
