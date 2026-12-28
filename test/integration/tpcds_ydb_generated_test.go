//go:build integration && integration_optional

package integration

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"testing"
	"time"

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
			runStroppy(t, 10*time.Minute, "run", "tpcds", "-d", "ydb", "-D", "url="+envOr(envYDBAllURL, defaultYDBAllURL),
				"--benchmark=true", "--scale-factor", "0.01", "--streams", "4", "--ydb-store-mode", store, "--report-file", path)
			assertTPCDSBenchmark(t, path, true)
		})
	}
}
