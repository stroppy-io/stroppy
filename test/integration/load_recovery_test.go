//go:build integration

package integration

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"fmt"
	"net/url"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
	"github.com/stroppy-io/stroppy/v6/pkg/config"
	"github.com/stroppy-io/stroppy/v6/pkg/driver"
	"go.uber.org/zap"
)

func TestTpccDurableLoadResumeAndAppend(t *testing.T) {
	pool := NewTmpfsPG(t)
	ResetSchema(t, pool)
	connection := envOr(envTmpfsURL, defaultTmpfsURL)
	common := []string{"run", "tpcc/tx", "-d", "pg", "-D", "url=" + connection}
	first := append(append([]string{}, common...), "--load-id", "first", "--load-workers", "4",
		"--steps", "create_schema,load_data,create_indexes,create_foreign_keys,analyze,validate_population")
	runStroppy(t, 5*time.Minute, first...)
	assertTpccWorkloadRowCounts(t, pool)

	resumed := append(append([]string{}, common...), "--load-id", "first", "--resume-load", "true",
		"--load-workers", "2", "--steps", "load_data,create_indexes,create_foreign_keys,analyze,validate_population")
	runStroppy(t, 5*time.Minute, resumed...)
	assertTpccWorkloadRowCounts(t, pool)

	appended := append(append([]string{}, common...), "--load-id", "second", "--warehouse-start", "2",
		"--load-items", "false", "--load-workers", "3",
		"--steps", "load_data,create_indexes,create_foreign_keys,analyze,validate_population")
	runStroppy(t, 5*time.Minute, appended...)
	require.Equal(t, int64(2), CountRows(t, pool, "warehouse"))
	require.Equal(t, twItems, CountRows(t, pool, "item"))
	require.Equal(t, 2*twOrderLines, CountRows(t, pool, "order_line"))

	traffic := append(append([]string{}, common...), "--steps", "workload", "--executor", "shared-iterations",
		"--iterations", "1")
	runStroppy(t, time.Minute, traffic...)
	var state string
	require.NoError(t, pool.QueryRow(context.Background(),
		"SELECT value FROM stroppy_meta WHERE scope=$1 AND record_key='state'",
		fmt.Sprintf("load:%x", sha256.Sum256([]byte("tpcc:first")))).Scan(&state))
	require.Equal(t, "active", state)

	_, err := pool.Exec(t.Context(), "UPDATE stroppy_meta SET value='loading' WHERE record_key='state'")
	require.NoError(t, err)
	ordinary := append(append([]string{}, common...), "--load-workers", "4", "--executor", "shared-iterations", "--iterations", "1",
		"--steps", "drop_schema,create_schema,load_data,workload")
	runStroppy(t, 5*time.Minute, ordinary...)
	require.Equal(t, int64(1), CountRows(t, pool, "warehouse"))
	require.Equal(t, twItems, CountRows(t, pool, "item"))

	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	repoRoot, binary := stroppyBinary(t)
	command := exec.CommandContext(ctx, binary, resumed...)
	command.Dir = repoRoot
	output, err := command.CombinedOutput()
	require.Error(t, err, string(output))
	require.Contains(t, string(output), "schema or table identity changed")

	runStroppy(t, time.Minute, append(append([]string{}, common...), "--steps", "drop_schema,create_schema")...)
	fresh := append(append([]string{}, common...), "--load-id", "replacement", "--load-workers", "4", "--steps", "load_data")
	runStroppy(t, 5*time.Minute, fresh...)
}

func TestTpccLoadRecoveryOptOut(t *testing.T) {
	pool := NewTmpfsPG(t)
	ResetSchema(t, pool)
	connection := envOr(envTmpfsURL, defaultTmpfsURL)
	common := []string{"run", "tpcc/tx", "-d", "pg", "-D", "url=" + connection}
	load := append(append([]string{}, common...), "--load-recovery=false", "--load-workers", "4",
		"--steps", "drop_schema,create_schema,load_data,create_indexes,create_foreign_keys,analyze,validate_population")
	runStroppy(t, 5*time.Minute, load...)
	assertTpccWorkloadRowCounts(t, pool)

	var metadata bool
	require.NoError(t, pool.QueryRow(t.Context(), "SELECT to_regclass('stroppy_meta') IS NOT NULL").Scan(&metadata))
	require.False(t, metadata)

	traffic := append(append([]string{}, common...), "--load-recovery=false", "--steps", "workload",
		"--executor", "shared-iterations", "--iterations", "1")
	runStroppy(t, time.Minute, traffic...)

	_, err := pool.Exec(t.Context(), "CREATE TABLE stroppy_meta (scope TEXT)")
	require.NoError(t, err)
	runStroppy(t, time.Minute, traffic...)

	repoRoot, binary := stroppyBinary(t)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	defaultTraffic := append(append([]string{}, common...), "--steps", "workload",
		"--executor", "shared-iterations", "--iterations", "1")
	command := exec.CommandContext(ctx, binary, defaultTraffic...)
	command.Dir = repoRoot
	output, err := command.CombinedOutput()
	require.Error(t, err, string(output))
	require.Contains(t, string(output), "column \"value\" does not exist")
}

func TestPostgresRecoveryMetadataCannotHideFromTraffic(t *testing.T) {
	pool := NewTmpfsPG(t)
	ResetSchema(t, pool)
	name := "stroppy_recovery_traffic_" + strings.ToLower(rand.Text())
	_, err := pool.Exec(t.Context(), "CREATE ROLE "+name+" LOGIN PASSWORD 'recovery-test'")
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := pool.Exec(context.Background(), "DROP OWNED BY "+name+"; DROP ROLE "+name)
		require.NoError(t, err)
	})
	_, err = pool.Exec(t.Context(), "CREATE TABLE stroppy_meta (scope TEXT); GRANT USAGE ON SCHEMA public TO "+name)
	require.NoError(t, err)
	parsed, err := pgx.ParseConfig(envOr(envTmpfsURL, defaultTmpfsURL))
	require.NoError(t, err)
	parsed.User = name
	parsed.Password = "recovery-test"
	connection, err := pgx.ConnectConfig(t.Context(), parsed)
	require.NoError(t, err)
	defer connection.Close(context.Background())
	var visible int
	require.NoError(t, connection.QueryRow(t.Context(), "SELECT COUNT(*) FROM information_schema.tables WHERE table_name='stroppy_meta'").Scan(&visible))
	require.Zero(t, visible)
	_, err = connection.Exec(t.Context(), "SELECT 1 FROM pg_catalog.pg_class WHERE relname='stroppy_meta'")
	require.NoError(t, err)
	_, err = connection.Exec(t.Context(), "SELECT scope FROM stroppy_meta")
	require.ErrorContains(t, err, "permission denied")
	parsedURL, err := url.Parse(envOr(envTmpfsURL, defaultTmpfsURL))
	require.NoError(t, err)
	parsedURL.User = url.UserPassword(name, "recovery-test")
	backend, err := driver.Dispatch(t.Context(), driver.Options{Config: &config.DriverConfig{DriverType: config.DriverTypePostgres, URL: parsedURL.String()}, Logger: zap.NewNop()})
	require.NoError(t, err)
	defer backend.Teardown(context.Background())
	found, err := backend.(driver.LoadBackend).HasLoadMetadata(t.Context())
	require.NoError(t, err)
	require.True(t, found)
}

func TestTpchRefreshFitsRetainedPool(t *testing.T) {
	for _, durable := range []bool{false, true} {
		t.Run(fmt.Sprint(durable), func(t *testing.T) {
			pool := NewTmpfsPG(t)
			ResetSchema(t, pool)
			connection := envOr(envTmpfsURL, defaultTmpfsURL)
			load := []string{"run", "tpch/tx", "-d", "pg", "-D", "url=" + connection, "--scale-factor", "0.01",
				"--steps", "create_schema,load_data,create_indexes,analyze"}
			if durable {
				load = append(load, "--load-id", "refresh")
			}
			runStroppy(t, 5*time.Minute, load...)
			before := CountRows(t, pool, "orders")
			repoRoot, binary := stroppyBinary(t)
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			command := exec.CommandContext(ctx, binary, "run", "tpch/tx", "-d", "pg", "-D", "url="+connection,
				"--scale-factor", "0.01", "--refresh-functions", "true", "--refresh-set", "1",
				"--steps", "workload/rf1,workload/queries,workload/rf2")
			command.Dir = repoRoot
			output, err := command.CombinedOutput()
			cancel()
			require.Error(t, err, string(output))
			require.Contains(t, string(output), "workload/activate_loads")
			require.Equal(t, before, CountRows(t, pool, "orders"))
			if durable {
				var state string
				require.NoError(t, pool.QueryRow(t.Context(), "SELECT value FROM stroppy_meta WHERE scope=$1 AND record_key='state'",
					fmt.Sprintf("load:%x", sha256.Sum256([]byte("tpch:refresh")))).Scan(&state))
				require.Equal(t, "ready", state)
			}
			for _, mode := range []string{"legacy", "power"} {
				args := []string{"run", "tpch/tx", "-d", "pg", "-D", "url=" + connection, "-D", "pool.maxConns=2",
					"--scale-factor", "0.01", "--query-seed", "1",
					"--report-file", filepath.Join(t.TempDir(), "refresh.json")}
				if mode == "legacy" {
					args = append(args, "--refresh-functions", "true", "--refresh-set", "1", "--steps", "workload")
				} else {
					args = append(args, "--mode", "power", "--refresh-set", "2", "--steps",
						"power/prepare_streams,power/run_1/power_rf1,power/run_1/power_queries,power/run_1/power_rf2")
				}
				runStroppy(t, 2*time.Minute, args...)
			}
		})
	}
}
