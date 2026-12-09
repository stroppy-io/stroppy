//go:build integration

package bench

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	gomysql "github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"go.uber.org/zap"

	"github.com/stroppy-io/stroppy/v6/pkg/config"
	"github.com/stroppy-io/stroppy/v6/pkg/driver"
	_ "github.com/stroppy-io/stroppy/v6/pkg/driver/mysql"
	_ "github.com/stroppy-io/stroppy/v6/pkg/driver/postgres"
	"github.com/stroppy-io/stroppy/v6/pkg/driver/stats"
	"github.com/stroppy-io/stroppy/v6/pkg/gen"
)

type recoveryFaultDriver struct {
	driver.Driver
	driver.LoadBackend
	commits        atomic.Int64
	inserts        atomic.Int64
	insertFailures atomic.Int64
	failCommit     int64
}

func (d *recoveryFaultDriver) BeginLoad(ctx context.Context) (driver.LoadTx, error) {
	tx, err := d.LoadBackend.BeginLoad(ctx)
	if err != nil {
		return nil, err
	}
	return &recoveryFaultTx{LoadTx: tx, owner: d}, nil
}

type recoveryFaultTx struct {
	driver.LoadTx
	owner   *recoveryFaultDriver
	hasRows bool
}

var errRecoverySerialization = errors.New("injected load serialization")

func (d *recoveryFaultDriver) ClassifyError(err error) driver.ErrorFacts {
	if errors.Is(err, errRecoverySerialization) {
		return driver.ErrorFacts{Kind: driver.ErrorKindSerialization}
	}
	return d.Driver.ClassifyError(err)
}

func (t *recoveryFaultTx) Insert(ctx context.Context, req *driver.InsertRequest) (*stats.Query, error) {
	t.hasRows = true
	t.owner.inserts.Add(1)
	if t.owner.insertFailures.Add(-1) >= 0 {
		return nil, errRecoverySerialization
	}
	return t.LoadTx.Insert(ctx, req)
}
func (t *recoveryFaultTx) Commit(ctx context.Context) error {
	err := t.LoadTx.Commit(ctx)
	if err == nil && t.hasRows && t.owner.commits.Add(1) == t.owner.failCommit {
		return errors.New("lost commit acknowledgement")
	}
	return err
}

func TestDurableLoadRecovery(t *testing.T) {
	backends := []struct {
		name, env string
		kind      config.DriverType
	}{
		{"postgres", "STROPPY_RECOVERY_PG_URL", config.DriverTypePostgres},
		{"mysql", "STROPPY_RECOVERY_MYSQL_URL", config.DriverTypeMySQL},
		{"crdb", "STROPPY_RECOVERY_CRDB_URL", config.DriverTypeCRDB},
	}
	for _, backend := range backends {
		t.Run(backend.name, func(t *testing.T) {
			connection := os.Getenv(backend.env)
			require.NotEmpty(t, connection, "set %s for the recovery backend", backend.env)
			connection = isolateRecoveryDatabase(t, backend.kind, connection)
			methods := []string{"native", "plain_bulk", "plain_query"}
			if backend.kind == config.DriverTypePostgres {
				methods = append(methods, "columnar")
			}
			for _, method := range methods {
				t.Run(method, func(t *testing.T) {
					cfg := &config.DriverConfig{DriverType: backend.kind, URL: connection, DefaultInsertMethod: method}
					d, err := driver.Dispatch(t.Context(), driver.Options{Config: cfg, Logger: zap.NewNop()})
					require.NoError(t, err)
					t.Cleanup(func() { require.NoError(t, d.Teardown(context.Background())) })
					verifyRecoveryDatabase(t, d, backend.kind, connection)
					fault := &recoveryFaultDriver{Driver: d, LoadBackend: d.(driver.LoadBackend), failCommit: 2}
					root := newRuntimeTestRoot(t)
					b := &Bench{root: root, vu: &VU{root: root, vuid: 1, ctx: t.Context()}, drv: fault, cfg: cfg, lg: zap.NewNop()}
					name := "recovery_rows"
					for _, query := range []string{"DROP TABLE IF EXISTS " + name, "DROP TABLE IF EXISTS stroppy_meta", "CREATE TABLE " + name + " (id BIGINT PRIMARY KEY, value BIGINT NOT NULL)"} {
						r, err := d.RunQuery(t.Context(), query, nil)
						require.NoError(t, err)
						if r.Rows != nil {
							require.NoError(t, r.Rows.Close())
						}
					}
					builder := gen.NewSchemaBuilder()
					id := builder.Int64("id")
					value := builder.Int64("value")
					fail := atomic.Bool{}
					fail.Store(true)
					spec := LoadSpec{Workload: "recovery-test", Generator: "v1", Inputs: "seed-1", Tables: []LoadTable{{Name: name, Source: func(int64) (gen.BatchSource, error) {
						return gen.NewIndexedSource(builder.Build(), gen.Root{}, "recovery-test", 100, 8, func(row gen.Row, entity uint64) error {
							if fail.Load() && entity == 35 {
								return errors.New("source interrupted")
							}
							row.SetInt64(id, int64(entity))
							row.SetInt64(value, int64(entity)*7)
							return nil
						}), nil
					}}}}
					spec.Finalization = map[string][]string{"index": {"CREATE INDEX recovery_value ON " + name + " (value)"}}
					options := LoadOptions{ID: "Test", ChunkUnits: 10, MaxAttempts: 3}
					load, err := b.RecoverLoad(t.Context(), options, &spec)
					require.NoError(t, err)
					fault.insertFailures.Store(10)
					require.ErrorIs(t, load.Run(t.Context(), 1), errRecoverySerialization)
					require.Equal(t, int64(3), fault.inserts.Load())
					assertRecoveryCount(t, d, name, 0)
					fault.insertFailures.Store(0)
					require.ErrorContains(t, load.Run(t.Context(), 1), "source interrupted")
					assertRecoveryCount(t, d, name, 30)
					require.Equal(t, int64(30), load.inserted.Load())
					var data metricdata.ResourceMetrics
					require.NoError(t, root.manualReader.Collect(t.Context(), &data))
					require.Equal(t, float64(30), findSum(t, data, root.metricsPrefix+"insert_rows_total"))
					require.ErrorContains(t, load.Run(t.Context(), 1), "source interrupted")
					require.Equal(t, int64(30), load.inserted.Load())
					require.NoError(t, root.manualReader.Collect(t.Context(), &data))
					require.Equal(t, float64(30), findSum(t, data, root.metricsPrefix+"insert_rows_total"))
					caseOnly := options
					caseOnly.ID = "test"
					caseOnly.Resume = true
					_, err = b.RecoverLoad(t.Context(), caseOnly, &spec)
					require.ErrorContains(t, err, "no durable manifest")
					fail.Store(false)
					options.Resume = true
					load, err = b.RecoverLoad(t.Context(), options, &spec)
					require.NoError(t, err)
					require.NoError(t, load.Run(t.Context(), 4))
					assertRecoveryCount(t, d, name, 100)
					require.Equal(t, int64(30), load.recovered.Load())
					require.Equal(t, int64(70), load.inserted.Load())
					require.ErrorContains(t, load.Ready(t.Context()), "incomplete")
					require.NoError(t, load.Finalize(t.Context(), "index", spec.Finalization["index"]))
					require.NoError(t, load.Ready(t.Context()))
					load, err = b.RecoverLoad(t.Context(), options, &spec)
					require.NoError(t, err)
					cancelled, cancel := context.WithCancel(t.Context())
					cancel()
					require.ErrorIs(t, load.Run(cancelled, 2), context.Canceled)
					first, err := b.RecoverLoad(t.Context(), options, &spec)
					require.NoError(t, err)
					second, err := b.RecoverLoad(t.Context(), options, &spec)
					require.NoError(t, err)
					results := make(chan error, 2)
					go func() { results <- first.Run(t.Context(), 2) }()
					go func() { results <- second.Run(t.Context(), 3) }()
					require.NoError(t, <-results)
					require.NoError(t, <-results)
					require.Equal(t, int64(100), first.recovered.Load())
					require.Equal(t, int64(100), second.recovered.Load())
					backend := d.(driver.LoadBackend)
					for range 2 {
						go func() {
							results <- backend.FinalizeLoadDDL(t.Context(), "CREATE INDEX recovery_concurrent ON "+name+" (value)")
						}()
					}
					require.NoError(t, <-results)
					require.NoError(t, <-results)
					if cfg.DriverType == config.DriverTypePostgres || cfg.DriverType == config.DriverTypeMySQL {
						query := "CREATE INDEX recovery_upper ON recovery_rows ( VALUE )"
						require.NoError(t, backend.FinalizeLoadDDL(t.Context(), query))
						require.NoError(t, backend.FinalizeLoadDDL(t.Context(), query))
						require.Error(t, backend.FinalizeLoadDDL(t.Context(), "CREATE INDEX recovery_upper ON recovery_rows (id)"))
					}
					load = first
					require.NoError(t, load.Finalize(t.Context(), "index", []string{"CREATE INDEX recovery_value ON " + name + " (value)"}))
					require.NoError(t, load.Finalize(t.Context(), "index", []string{"CREATE INDEX recovery_value ON " + name + " (value)"}))
					require.ErrorContains(t, load.Finalize(t.Context(), "index", []string{"CREATE INDEX recovery_value ON " + name + " (id)"}), "definition changed")
					changedFinalization := spec
					changedFinalization.Finalization = map[string][]string{"index": {}}
					_, err = b.RecoverLoad(t.Context(), options, &changedFinalization)
					require.ErrorContains(t, err, "differs")
					other := options
					other.ID = "overlap"
					other.Resume = false
					_, err = b.RecoverLoad(t.Context(), other, &spec)
					require.ErrorContains(t, err, "overlaps")
					missing := options
					missing.ID = "missing"
					_, err = b.RecoverLoad(t.Context(), missing, &spec)
					require.ErrorContains(t, err, "no durable manifest")
					changed := spec
					changed.Inputs = "seed-2"
					_, err = b.RecoverLoad(t.Context(), options, &changed)
					require.ErrorContains(t, err, "differs")
					require.NoError(t, load.Active(t.Context()))
					_, err = b.RecoverLoad(t.Context(), options, &spec)
					require.ErrorContains(t, err, "transaction traffic")
					result, err := d.RunQuery(t.Context(), "UPDATE stroppy_meta SET value = 'ready' WHERE record_key = 'state'", nil)
					require.NoError(t, err)
					require.NoError(t, result.Rows.Close())
					result, err = d.RunQuery(t.Context(), "ALTER TABLE "+name+" ADD COLUMN incompatible BIGINT", nil)
					require.NoError(t, err)
					require.NoError(t, result.Rows.Close())
					_, err = b.RecoverLoad(t.Context(), options, &spec)
					require.ErrorContains(t, err, "schema or table identity changed")
				})
			}
		})
	}
}

func isolateRecoveryDatabase(t *testing.T, kind config.DriverType, connection string) string {
	t.Helper()
	admin, err := driver.Dispatch(t.Context(), driver.Options{Config: &config.DriverConfig{DriverType: kind, URL: connection}, Logger: zap.NewNop()})
	require.NoError(t, err)
	name := "stroppy_recovery_" + strings.ToLower(rand.Text())
	quote := "\""
	if kind == config.DriverTypeMySQL {
		name += "-fixture"
		quote = "`"
	}
	quoted := quote + name + quote
	result, err := admin.RunQuery(t.Context(), "CREATE DATABASE "+quoted, nil)
	require.NoError(t, err)
	if result.Rows != nil {
		require.NoError(t, result.Rows.Close())
	}
	t.Cleanup(func() {
		result, err := admin.RunQuery(context.Background(), "DROP DATABASE "+quoted, nil)
		require.NoError(t, err)
		if result != nil && result.Rows != nil {
			require.NoError(t, result.Rows.Close())
		}
		require.NoError(t, admin.Teardown(context.Background()))
	})
	if kind == config.DriverTypeMySQL {
		parsed, err := gomysql.ParseDSN(connection)
		require.NoError(t, err)
		parsed.DBName = name
		return parsed.FormatDSN()
	}
	return recoveryDatabaseURL(t, connection, name)
}

func recoveryDatabaseURL(t *testing.T, connection, name string) string {
	t.Helper()
	parsed, err := url.Parse(connection)
	require.NoError(t, err)
	parsed.Path = "/" + name
	parsed.RawPath = ""
	parameters := strings.Split(parsed.RawQuery, "&")
	retained := parameters[:0]
	for _, parameter := range parameters {
		key, _, _ := strings.Cut(parameter, "=")
		decoded, err := url.QueryUnescape(key)
		require.NoError(t, err)
		if decoded != "database" && decoded != "dbname" {
			retained = append(retained, parameter)
		}
	}
	parsed.RawQuery = strings.Join(retained, "&")
	return parsed.String()
}

func TestRecoveryDatabaseURLPreservesTLSSettings(t *testing.T) {
	for _, query := range []string{
		"sslmode=disable&ssl=true&dbname=caller&application_name=a%2Bb",
		"ssl=true&sslmode=disable&data%62ase=caller&application_name=a+b",
	} {
		connection := "postgres://localhost/caller?" + query
		before, err := pgconn.ParseConfig(connection)
		require.NoError(t, err)
		derived := recoveryDatabaseURL(t, connection, "fixture")
		after, err := pgconn.ParseConfig(derived)
		require.NoError(t, err)
		require.Equal(t, "fixture", after.Database)
		require.Equal(t, before.TLSConfig == nil, after.TLSConfig == nil)
		require.Equal(t, before.RuntimeParams, after.RuntimeParams)
		original, err := url.Parse(connection)
		require.NoError(t, err)
		updated, err := url.Parse(derived)
		require.NoError(t, err)
		expected := strings.ReplaceAll(original.RawQuery, "&dbname=caller", "")
		expected = strings.ReplaceAll(expected, "&data%62ase=caller", "")
		require.Equal(t, expected, updated.RawQuery)
	}
}

func verifyRecoveryDatabase(t *testing.T, backend driver.Driver, kind config.DriverType, connection string) {
	t.Helper()
	query := "SELECT current_database()"
	var expected string
	if kind == config.DriverTypeMySQL {
		parsed, err := gomysql.ParseDSN(connection)
		require.NoError(t, err)
		expected = parsed.DBName
		query = "SELECT DATABASE()"
	} else {
		parsed, err := url.Parse(connection)
		require.NoError(t, err)
		expected = strings.TrimPrefix(parsed.Path, "/")
	}
	result, err := backend.RunQuery(t.Context(), query, nil)
	require.NoError(t, err)
	defer result.Rows.Close()
	require.True(t, result.Rows.Next())
	values := result.Rows.Values()
	require.NoError(t, result.Rows.Err())
	require.Len(t, values, 1)
	require.Equal(t, expected, fmt.Sprint(values[0]))
}

func assertRecoveryCount(t *testing.T, d driver.Driver, table string, want int) {
	t.Helper()
	r, err := d.RunQuery(t.Context(), fmt.Sprintf("SELECT COUNT(*), COALESCE(SUM(value),0) FROM %s", table), nil)
	require.NoError(t, err)
	defer r.Rows.Close()
	require.True(t, r.Rows.Next())
	values := r.Rows.Values()
	require.Equal(t, fmt.Sprint(want), fmt.Sprint(values[0]))
	require.Equal(t, fmt.Sprint(want*(want-1)/2*7), fmt.Sprint(values[1]))
}
