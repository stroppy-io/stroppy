//go:build integration && integration_optional

package integration

import (
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"testing"
	"time"

	ydbsdk "github.com/ydb-platform/ydb-go-sdk/v3"

	"github.com/stroppy-io/stroppy/v6/pkg/report"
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
		})
	}
}
