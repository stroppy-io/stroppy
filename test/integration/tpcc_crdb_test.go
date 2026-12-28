//go:build integration && integration_optional

package integration

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/stroppy-io/stroppy/v6/pkg/bench"
	"github.com/stroppy-io/stroppy/v6/workloads"
)

func TestTpccCockroachRemoteOrder(t *testing.T) {
	ctx := t.Context()
	conn, err := NewCRDB(t).Acquire(ctx)
	require.NoError(t, err)
	defer conn.Release()

	exec := func(statement string) {
		t.Helper()
		_, err := conn.Exec(ctx, statement)
		require.NoError(t, err)
	}

	var version string
	require.NoError(t, conn.QueryRow(ctx, "SELECT version()").Scan(&version))
	asset := "crdb.sql"
	if strings.Contains(version, " v24.1.") {
		asset = "crdb24.sql"
	}

	raw, err := workloads.ReadPresetFile("tpcc", asset)
	require.NoError(t, err)
	sql := bench.ParseSQL(string(raw))
	schema := fmt.Sprintf("tpcc_remote_%d", time.Now().UnixNano())
	exec("CREATE SCHEMA " + schema)
	defer exec("DROP SCHEMA " + schema + " CASCADE")
	exec("SET search_path = " + schema)

	for _, ddl := range sql.Section("create_schema") {
		exec(ddl)
	}
	exec("INSERT INTO warehouse(w_id) VALUES (1),(2)")
	exec("INSERT INTO district(d_w_id,d_id,d_next_o_id) VALUES (1,1,1)")
	exec("INSERT INTO customer(c_w_id,c_d_id,c_id) VALUES (1,1,1)")
	exec("INSERT INTO item(i_id,i_price) VALUES (1,1)")
	exec("INSERT INTO stock(s_w_id,s_i_id,s_quantity,s_ytd,s_order_cnt,s_remote_cnt) VALUES (2,1,50,0,0,0)")

	// Force every line down the remote path without changing the branch that
	// CockroachDB 26.3.0 fails to plan, or relying on a lucky 1% draw.
	body, ok := sql.Query("create_procedures", "neword")
	require.True(t, ok)
	body = strings.Replace(body, "random() * 100000.0", "random() * 1.0", 1)
	exec(strings.Replace(body, "100.0)::INTEGER = 0", "100.0)::INTEGER < 100", 1))
	exec("SELECT NEWORD(1,1,2,1,1,5,false)")
	_, err = conn.Exec(ctx, "SELECT NEWORD(1,1,2,1,1,5,true)")
	require.ErrorContains(t, err, "tpcc_rollback:item_not_found")

	var lines, remote, orders, next int
	require.NoError(t, conn.QueryRow(ctx, `SELECT
 (SELECT COUNT(*) FROM order_line WHERE ol_supply_w_id=2),
 (SELECT s_remote_cnt FROM stock), (SELECT COUNT(*) FROM orders WHERE o_all_local=0),
 (SELECT d_next_o_id FROM district)`).Scan(&lines, &remote, &orders, &next))
	require.Equal(t, []int{5, 5, 1, 2}, []int{lines, remote, orders, next})
}
