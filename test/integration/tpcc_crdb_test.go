//go:build integration && integration_optional

package integration

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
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
	exec("INSERT INTO district(d_w_id,d_id,d_next_o_id) VALUES (1,1,1),(2,1,1)")
	exec("INSERT INTO customer(c_w_id,c_d_id,c_id) VALUES (1,1,1),(2,1,1)")
	exec("INSERT INTO item(i_id,i_price) VALUES (1,1)")
	exec("INSERT INTO stock(s_w_id,s_i_id,s_quantity,s_ytd,s_order_cnt,s_remote_cnt) VALUES (2,1,50,0,0,0),(1,1,50,0,0,0)")

	// Force every line down the remote path without changing the branch that
	// CockroachDB 26.3.0 fails to plan, or relying on a lucky 1% draw.
	body, ok := sql.Query("create_procedures", "neword")
	require.True(t, ok)
	body = strings.Replace(body, "random() * 100000.0", "random() * 1.0", 1)
	exec(strings.Replace(body, "100.0)::INTEGER = 0", "100.0)::INTEGER < 100", 1))

	const call = "SELECT NEWORD($1,$2,$3,$4,$5,$6,$7)"
	for _, home := range []int{1, 2} {
		_, err = conn.Exec(ctx, call, home, 1, 2, 1, 1, 5, false)
		require.NoError(t, err)
		_, err = conn.Exec(ctx, call, home, 1, 2, 1, 1, 5, true)
		var rollback *pgconn.PgError
		require.ErrorAs(t, err, &rollback)
		require.Equal(t, "P0001", rollback.Code)
		require.Equal(t, "tpcc_rollback:item_not_found", rollback.Message)
	}

	var valid bool
	require.NoError(t, conn.QueryRow(ctx, `SELECT
 (SELECT COUNT(*) FROM order_line WHERE ol_supply_w_id<>ol_w_id) = 10 AND
 (SELECT COUNT(*) FROM orders WHERE o_all_local=0) = 2 AND
 (SELECT COUNT(*) FROM new_order) = 2 AND
 (SELECT COUNT(*) FROM district WHERE d_next_o_id=2) = 2 AND
 (SELECT COUNT(*) FROM stock JOIN (
    SELECT ol_supply_w_id, SUM(ol_quantity) AS qty FROM order_line GROUP BY ol_supply_w_id
  ) AS lines ON s_w_id=ol_supply_w_id
  WHERE s_remote_cnt=5 AND s_order_cnt=5 AND s_ytd=qty
    AND s_quantity=50-qty+CASE WHEN 50-qty<10 THEN 91 ELSE 0 END) = 2`).Scan(&valid))
	require.True(t, valid, "committed orders, lines, district counters and stock must agree after rollback")
}
