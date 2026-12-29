//go:build integration && integration_optional

package integration

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	ydbsdk "github.com/ydb-platform/ydb-go-sdk/v3"

	"github.com/stroppy-io/stroppy/v6/pkg/bench"
	_ "github.com/stroppy-io/stroppy/v6/pkg/driver/ydb"
	"github.com/stroppy-io/stroppy/v6/pkg/report"
	"github.com/stroppy-io/stroppy/v6/workloads/tpcds"
)

func TestTPCDSYDBGeneratedStreams(t *testing.T) {
	NewYDB(t)
	url := envOr(envYDBAllURL, defaultYDBAllURL)
	runStroppy(t, 2*time.Minute, "run", "tpcds", "-d", "ydb", "-D", "url="+url,
		"--steps", "drop_schema,create_schema")

	reportFile := filepath.Join(t.TempDir(), "report.json")
	out := runStroppy(t, 5*time.Minute,
		"run", "tpcds", "-d", "ydb", "-D", "url="+url,
		"--scale-factor", "0.01", "--query-stream", "0", "--query-seed", "19620718",
		"--executor", "shared-iterations", "--iterations", "1", "--vus", "1",
		"--steps", "workload", "--report-file", reportFile,
	)

	matches := regexp.MustCompile(`query completed\s+\{[^\n]*"query": "query_(\d+)(?:_[abc])?"`).
		FindAllStringSubmatch(out, -1)
	if len(matches) != 103 {
		t.Fatalf("got %d successful SQL statements, want 103\n%s", len(matches), out)
	}
	seen := make(map[string]bool)
	for _, match := range matches {
		seen[match[1]] = true
	}
	for i := 1; i <= 99; i++ {
		if !seen[strconv.Itoa(i)] {
			t.Errorf("Q%d missing", i)
		}
	}

	queryReportFile := filepath.Join(t.TempDir(), "query-benchmark.json")
	runStroppy(t, 5*time.Minute,
		"run", "tpcds", "-d", "ydb", "-D", "url="+url,
		"--scale-factor", "0.01", "--query-benchmark=true", "--streams", "2",
		"--steps", "query_power,query_throughput", "--report-file", queryReportFile,
	)

	raw, err := os.ReadFile(queryReportFile)
	if err != nil {
		t.Fatal(err)
	}
	var run report.Run
	if err := json.Unmarshal(raw, &run); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, item := range run.WorkloadReports {
		if item.Kind != "tpcds.query_benchmark" {
			continue
		}
		found = true
		var value struct {
			Phases []struct {
				Name       string `json:"name"`
				Status     string `json:"status"`
				Statements int    `json:"statements"`
				Complete   bool   `json:"complete"`
			} `json:"phases"`
		}
		if err := json.Unmarshal(item.Data, &value); err != nil {
			t.Fatal(err)
		}
		if len(value.Phases) != 2 || value.Phases[0].Statements != 103 ||
			value.Phases[1].Statements != 206 {
			t.Fatalf("query benchmark phases: %+v", value.Phases)
		}
		for _, phase := range value.Phases {
			if phase.Status != "completed" || !phase.Complete {
				t.Fatalf("query benchmark phase incomplete: %+v", phase)
			}
		}
	}
	if !found {
		t.Fatal("missing tpcds.query_benchmark report")
	}
}

func TestTPCDSYDBBenchmark(t *testing.T) {
	for _, store := range []string{"column", "row"} {
		t.Run(store, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "benchmark.json")
			runStroppy(t, 16*time.Minute, "run", "tpcds", "-d", "ydb", "-D", "url="+envOr(envYDBAllURL, defaultYDBAllURL),
				"--benchmark=true", "--scale-factor", "0.01", "--streams", "4", "--ydb-store-mode", store, "--report-file", path)
			assertTPCDSBenchmark(t, path, true)

			connector, err := ydbsdk.Connector(NewYDB(t), ydbsdk.WithQueryService(true))
			if err != nil {
				t.Fatal(err)
			}

			db := sql.OpenDB(connector)
			defer db.Close()

			// These set-1 keys include truncated dimension histories at SF=0.01.
			assertTPCDSYDBRow(t, db, `SELECT COUNT(*) FROM store_sales
WHERE ss_ticket_number BETWEEN 10001 AND 10042 AND ss_store_sk IS NOT NULL`, 1, map[int]string{0: "504"})
			assertTPCDSYDBRow(t, db, `SELECT COUNT(*) FROM store_returns
WHERE sr_ticket_number BETWEEN 10001 AND 10042 AND sr_store_sk IS NOT NULL`, 1, map[int]string{0: "51"})
			assertTPCDSYDBRow(t, db, `SELECT COUNT(*) FROM catalog_returns
WHERE cr_order_number BETWEEN 10001 AND 10042 AND cr_call_center_sk IS NOT NULL`, 1, map[int]string{0: "26"})
			assertTPCDSYDBRow(t, db, `SELECT cs_catalog_page_sk FROM catalog_sales
WHERE cs_order_number=10001 AND cs_item_sk=1681`, 1, map[int]string{0: "3940"})
			assertTPCDSYDBRow(t, db, `SELECT COUNT(*) FROM web_returns AS r JOIN web_sales AS s
ON r.wr_order_number=s.ws_order_number AND r.wr_item_sk=s.ws_item_sk
WHERE r.wr_order_number BETWEEN 1001 AND 1004 AND r.wr_web_page_sk=s.ws_web_page_sk`, 1, map[int]string{0: "2"})
			assertTPCDSYDBRow(t, db, `SELECT COUNT(*) FROM web_sales
WHERE ws_order_number=1001 AND ws_ext_ship_cost>0
AND ABS(ws_net_paid_inc_ship - ws_net_paid - ws_ext_ship_cost)<0.001`, 1, map[int]string{0: "12"})
			assertTPCDSYDBRow(t, db, `SELECT COUNT(*) FROM web_sales
WHERE ws_order_number=1002 AND ws_item_sk=187 AND ABS(ws_ext_tax-ws_net_paid*0.1)<0.001
AND ABS(ws_net_paid_inc_tax-ws_net_paid-ws_ext_tax)<0.001
AND ABS(ws_net_paid_inc_ship_tax-ws_net_paid_inc_ship-ws_ext_tax)<0.001`, 1, map[int]string{0: "1"})
			assertTPCDSYDBRow(t, db, `SELECT COUNT(*) FROM catalog_returns
WHERE cr_order_number=10002 AND cr_return_ship_cost>0
AND ABS(cr_net_loss - (cr_return_amt_inc_tax + cr_fee + cr_return_ship_cost
    - cr_refunded_cash - cr_reversed_charge - cr_store_credit))<0.001`, 1, map[int]string{0: "2"})
			assertTPCDSYDBRow(t, db, `SELECT inv_quantity_on_hand FROM inventory
WHERE inv_item_sk=1 AND inv_warehouse_sk=1
AND inv_date_sk IN (SELECT d_date_sk FROM date_dim WHERE d_date='2000-05-18'u)`, 1, map[int]string{0: "178"})
			assertYDBRefreshFailure(t, db, store)
		})
	}
}

func assertYDBRefreshFailure(t *testing.T, db *sql.DB, store string) {
	t.Helper()

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()

	options := bench.RunOptions{
		Drivers: map[string]bench.DriverConfig{"default": {Kind: bench.DriverYDB, URL: envOr(envYDBAllURL, defaultYDBAllURL)}},
		Params: bench.ParamInputs{CLI: map[string]string{
			"benchmark": "true", "scale-factor": "0.01", "refresh-set": "5", "ydb-store-mode": store,
		}},
		Steps:   []string{"generate_maintenance", "prepare_maintenance", "maintenance_1"},
		Metrics: &bench.MetricsConfig{Quiet: true}, Report: &bench.ReportOptions{},
	}
	other := "column"
	if store == "column" {
		other = "row"
	}
	options.Params.CLI["ydb-store-mode"] = other
	run, err := bench.RunTest(ctx, tpcds.Test, options)
	if err == nil || !strings.Contains(err.Error(), "refresh state mismatch") || run == nil ||
		len(tpcdsBenchmarkData(t, run).Maintenance) != 0 {
		t.Fatalf("expected mismatched storage to be refused before writes: %v", err)
	}
	assertTPCDSYDBRow(t, db, "SELECT next_set, active_set FROM stroppy_tpcds_refresh", 2, map[int]string{0: "5", 1: "0"})
	options.Params.CLI["ydb-store-mode"] = store

	// DF_CS commits before DF_SS tries to read the missing table.
	if _, err := db.ExecContext(t.Context(), "DROP TABLE store_returns"); err != nil {
		t.Fatal(err)
	}

	for attempt := range 2 {
		run, err := bench.RunTest(ctx, tpcds.Test, options)
		if err == nil || run == nil {
			t.Fatalf("expected failed refresh with report, got %v", err)
		}

		value := tpcdsBenchmarkData(t, run)
		if value.SequenceValid || value.Score != nil || value.NextSet != nil || !value.NonAtomicRefresh {
			t.Fatal("partial maintenance must not produce a score or continuation")
		}
		if attempt == 0 {
			if len(value.Maintenance) != 2 || value.Maintenance[0].Status != "completed" ||
				value.Maintenance[0].Rows == 0 || value.Maintenance[1].Status != "failed" {
				t.Fatalf("expected a partial commit: %v, %v", value.Maintenance, err)
			}
		} else if len(value.Maintenance) != 0 || !strings.Contains(err.Error(), "refresh state mismatch") {
			t.Fatalf("expected replay refusal before writes: %v, %v", value.Maintenance, err)
		}
	}
}
