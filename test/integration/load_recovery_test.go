//go:build integration

package integration

import (
	"context"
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
}
