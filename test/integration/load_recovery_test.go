//go:build integration

package integration

import (
	"context"
	"fmt"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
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
		"SELECT value FROM stroppy_meta WHERE scope='load:tpcc:first' AND record_key='state'").Scan(&state))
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
				require.NoError(t, pool.QueryRow(t.Context(), "SELECT value FROM stroppy_meta WHERE scope='load:tpch:refresh' AND record_key='state'").Scan(&state))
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
