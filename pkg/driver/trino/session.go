package trino

import (
	"context"
	"database/sql"
	sqldriverapi "database/sql/driver"
	"errors"
	"fmt"
	"net/url"
	"time"

	"go.uber.org/zap"

	"github.com/stroppy-io/stroppy/v6/pkg/config"
	"github.com/stroppy-io/stroppy/v6/pkg/driver"
	"github.com/stroppy-io/stroppy/v6/pkg/driver/sqldriver"
)

var _ driver.SessionProvider = (*Driver)(nil)

func (d *Driver) SessionCapacity() int { return d.db.Stats().MaxOpenConnections }

type singleAttemptKey struct{}

// WithSingleAttempt prevents a gateway timeout from replaying a non-idempotent
// write. The Trino client fixes the retry limit when it opens a connection.
func WithSingleAttempt(ctx context.Context) context.Context {
	return context.WithValue(ctx, singleAttemptKey{}, true)
}

func (d *Driver) OpenSession(ctx context.Context) (driver.Session, error) {
	db := d.db
	if ctx.Value(singleAttemptKey{}) == true {
		// Use a session-owned connector so read streams keep their configured retries.
		parsed, err := url.Parse(d.dsn)
		if err != nil {
			return nil, errUnsupported
		}

		params := parsed.Query()
		params.Set("request_retry_max_attempts", "1")
		parsed.RawQuery = params.Encode()

		db, err = sql.Open("trino", parsed.String())
		if err != nil {
			return nil, fmt.Errorf("open single-attempt Trino session: %w", err)
		}
	}

	conn, err := db.Conn(ctx)
	if err != nil {
		if db != d.db {
			_ = db.Close()
		}

		return nil, err
	}

	session := &sqlSession{conn: conn, lg: d.lg, timeout: d.timeout}
	if db != d.db {
		session.owned = db
	}

	return session, nil
}

type sqlSession struct {
	conn    *sql.Conn
	owned   *sql.DB
	lg      *zap.Logger
	timeout time.Duration
}

var _ driver.Session = (*sqlSession)(nil)

func (s *sqlSession) RunQuery(
	ctx context.Context, sqlStr string, args map[string]any,
) (*driver.QueryResult, error) {
	var (
		result *driver.QueryResult
		err    error
	)

	if driver.LiteralSQL(ctx) {
		result, err = sqldriver.RunQueryLiteral(ctx, s.conn, sqldriver.NewRows, dialect{}, s.lg,
			trimStatement(sqlStr), s.timeout)
	} else {
		result, err = sqldriver.RunQuery(ctx, s.conn, sqldriver.NewRows, dialect{}, s.lg,
			trimStatement(sqlStr), args, s.timeout)
	}

	if err != nil {
		return result, sessionError(err)
	}

	if result != nil && result.Rows != nil {
		result.Rows = &sessionRows{Rows: result.Rows}
	}

	return result, nil
}

type sessionRows struct {
	driver.Rows
}

func (r *sessionRows) Err() error   { return sessionError(r.Rows.Err()) }
func (r *sessionRows) Close() error { return sessionError(r.Rows.Close()) }

func sessionError(err error) error {
	if errors.Is(err, sql.ErrConnDone) || errors.Is(err, sqldriverapi.ErrBadConn) {
		return errors.Join(err, driver.ErrSessionInvalidated)
	}

	return err
}

func (*sqlSession) Prepare(context.Context, string, string) (driver.Prepared, error) {
	return nil, driver.ErrSessionUnsupported
}

func (s *sqlSession) Begin(
	_ context.Context, level config.TxIsolationLevel,
) (driver.SessionTx, error) {
	switch level {
	case config.TxIsolationLevelConnectionOnly, config.TxIsolationLevelNone:
		return &sessionTx{session: s, iso: level}, nil
	default:
		return nil, fmt.Errorf("%w: use conn or none", errManagedTransaction)
	}
}

func (s *sqlSession) Close(context.Context) error {
	err := sessionCloseError(s.conn.Close())
	if s.owned != nil {
		err = errors.Join(err, s.owned.Close())
	}

	return err
}

func sessionCloseError(err error) error {
	if errors.Is(err, sql.ErrConnDone) || errors.Is(err, sqldriverapi.ErrBadConn) {
		return nil
	}

	return err
}

type sessionTx struct {
	session *sqlSession
	iso     config.TxIsolationLevel
}

var _ driver.SessionTx = (*sessionTx)(nil)

func (t *sessionTx) RunQuery(
	ctx context.Context, sqlStr string, args map[string]any,
) (*driver.QueryResult, error) {
	return t.session.RunQuery(ctx, sqlStr, args)
}

func (*sessionTx) RunPrepared(context.Context, driver.Prepared, map[string]any) (*driver.QueryResult, error) {
	return nil, driver.ErrSessionUnsupported
}

func (*sessionTx) Commit(context.Context) error   { return nil }
func (*sessionTx) Rollback(context.Context) error { return nil }
func (t *sessionTx) Isolation() config.TxIsolationLevel {
	return t.iso
}
