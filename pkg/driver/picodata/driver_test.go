package picodata

import (
	"context"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/stroppy-io/stroppy/v6/pkg/common/logger"
	"github.com/stroppy-io/stroppy/v6/pkg/config"
	"github.com/stroppy-io/stroppy/v6/pkg/driver"
)

type mockPool struct {
	execCalls []struct {
		SQL  string
		Args []any
	}
	execErr error
}

func (m *mockPool) Exec(_ context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	m.execCalls = append(m.execCalls, struct {
		SQL  string
		Args []any
	}{SQL: sql, Args: args})

	return pgconn.NewCommandTag(""), m.execErr
}

func (m *mockPool) ExecContext(_ context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	m.execCalls = append(m.execCalls, struct {
		SQL  string
		Args []any
	}{SQL: sql, Args: args})

	return pgconn.NewCommandTag(""), m.execErr
}

func (m *mockPool) Query(_ context.Context, _ string, _ ...any) (pgx.Rows, error) {
	return nil, nil //nolint:nilnil // mock
}

func (m *mockPool) QueryContext(_ context.Context, _ string, _ ...any) (pgx.Rows, error) {
	return nil, nil //nolint:nilnil // mock
}

func (m *mockPool) Ping(_ context.Context) error { return nil }
func (m *mockPool) Close()                       {}
func (m *mockPool) Config() *pgxpool.Config      { return nil }

func newTestDriver(pool Executor) *Driver {
	return &Driver{
		logger: logger.Global(),
		pool:   pool,
	}
}

func TestDriver_Teardown(t *testing.T) {
	t.Run("teardown closes pool", func(t *testing.T) {
		mock := &mockPool{}
		drv := newTestDriver(mock)

		err := drv.Teardown(context.Background())
		require.NoError(t, err)
	})

	t.Run("teardown with nil pool does not panic", func(t *testing.T) {
		drv := &Driver{
			logger: logger.Global(),
			pool:   nil,
		}

		err := drv.Teardown(context.Background())
		require.NoError(t, err)
	})
}

func TestSessionProviderRequiresPool(t *testing.T) {
	t.Run("capacity without session pool", func(t *testing.T) {
		drv := &Driver{}
		require.Zero(t, drv.SessionCapacity())
	})

	t.Run("open without session pool", func(t *testing.T) {
		drv := &Driver{}
		_, err := drv.OpenSession(context.Background())
		require.ErrorIs(t, err, driver.ErrSessionUnsupported)
	})

	t.Run("sessions reject transactions", func(t *testing.T) {
		session := &sessionConnection{}
		_, err := session.Begin(context.Background(), config.TxIsolationLevelSerializable)
		require.ErrorIs(t, err, ErrTransactionsUnsupported)
	})
}

func TestSessionPoolConfigCopiesEndpointWithoutIdleMinimums(t *testing.T) {
	base, err := pgxpool.ParseConfig(
		"postgres://admin:secret@127.0.0.1:13322/admin?sslmode=disable&pool_max_conns=7&pool_min_conns=3",
	)
	require.NoError(t, err)

	cfg := sessionPoolConfig(base)
	require.Equal(t, base.ConnConfig.Host, cfg.ConnConfig.Host)
	require.Equal(t, base.ConnConfig.Port, cfg.ConnConfig.Port)
	require.Equal(t, base.ConnConfig.Database, cfg.ConnConfig.Database)
	require.Equal(t, int32(7), cfg.MaxConns)
	require.Zero(t, cfg.MinConns)
	require.Zero(t, cfg.MinIdleConns)
	require.Equal(t, int32(3), base.MinConns)
	require.Equal(t, int32(7), base.MaxConns)
}

func TestTeardownClearsSessionConfig(t *testing.T) {
	base, err := pgxpool.ParseConfig("postgres://admin:secret@127.0.0.1:13322/admin?sslmode=disable")
	require.NoError(t, err)

	drv := newTestDriver(&mockPool{})
	drv.sessionConfig = sessionPoolConfig(base)
	require.Equal(t, int(base.MaxConns), drv.SessionCapacity())

	require.NoError(t, drv.Teardown(context.Background()))
	require.Zero(t, drv.SessionCapacity())

	_, err = drv.sessionPoolFor(context.Background())
	require.ErrorIs(t, err, driver.ErrSessionUnsupported)

	_, err = drv.OpenSession(context.Background())
	require.ErrorIs(t, err, driver.ErrSessionUnsupported)
}

func TestTeardownConcurrentSessionCapacity(t *testing.T) {
	base, err := pgxpool.ParseConfig("postgres://admin:secret@127.0.0.1:13322/admin?sslmode=disable")
	require.NoError(t, err)

	drv := newTestDriver(&mockPool{})
	drv.sessionConfig = sessionPoolConfig(base)

	var wg sync.WaitGroup

	wg.Add(2)

	go func() {
		defer wg.Done()

		_ = drv.Teardown(context.Background())
	}()

	go func() {
		defer wg.Done()

		_ = drv.SessionCapacity()
	}()

	wg.Wait()
	require.Zero(t, drv.SessionCapacity())
}
