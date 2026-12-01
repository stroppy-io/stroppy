package main

import (
	"os"
	"path/filepath"
	"testing"
)

const sampleReport = `{
  "workload_reports": [
    {
      "kind": "tpcds.query_benchmark",
      "schema": 1,
      "status": "ok",
      "data": {
        "mode": "read_only_query",
        "engine": "trino",
        "dataset_id": "sf1",
        "scale_factor": 1,
        "streams": 4,
        "repetitions": 2,
        "cache_state": "warm",
        "phases": [
          {"name": "power", "status": "completed", "complete": true, "seconds": 10.5,
           "statements_per_second": 10, "statements": 103,
           "s3": {"requests": 3, "bytes_in": 10, "bytes_out": 20, "errors": 0}},
          {"name": "throughput", "status": "completed", "complete": true, "seconds": 5.0,
           "statements_per_second": 80, "statements": 412,
           "s3": {"requests": 7, "bytes_in": 100, "bytes_out": 200, "errors": 1}}
        ],
        "queries": [{"name": "query_1", "runs": 10, "median_ms": 1.2, "p95_ms": 2.3, "max_ms": 4.5}]
      }
    }
  ]
}`

func TestReadQueryReport(t *testing.T) {
	path := filepath.Join(t.TempDir(), "run.json")
	if err := os.WriteFile(path, []byte(sampleReport), 0o600); err != nil {
		t.Fatal(err)
	}

	report, err := readQueryReport(path)
	if err != nil {
		t.Fatal(err)
	}

	if report.Engine != "trino" || report.DatasetID != "sf1" || report.Streams != 4 {
		t.Fatalf("report = %+v", report)
	}

	if len(report.Phases) != 2 || len(report.Queries) != 1 {
		t.Fatalf("report content = %+v", report)
	}

	value := summarize("trino", path, &report)
	if value.PowerSeconds != 10.5 || value.ThroughputPS != 80 {
		t.Fatalf("summary = %+v", value)
	}

	if value.S3Requests != 10 || value.S3ReadBytes != 220 || value.S3WriteBytes != 110 || value.S3Errors != 1 {
		t.Fatalf("S3 summary = %+v", value)
	}
}

func TestSummarizeMarksIncompletePhases(t *testing.T) {
	report := queryReport{Phases: []queryPhase{
		{Name: "power", Complete: true},
		{Name: "throughput", Complete: false},
	}}

	value := summarize("trino", "run.json", &report)
	if len(value.IncompletePhases) != 1 || value.IncompletePhases[0] != "throughput" {
		t.Fatalf("incomplete phases = %v", value.IncompletePhases)
	}
}

func TestReadQueryReportRequiresContribution(t *testing.T) {
	path := filepath.Join(t.TempDir(), "run.json")
	if err := os.WriteFile(path, []byte(`{"workload_reports": []}`), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := readQueryReport(path); err == nil {
		t.Fatal("missing query benchmark contribution must fail")
	}
}

func TestReportArgsRequireNameAndPath(t *testing.T) {
	var args reportArgs
	if err := args.Set("trino"); err == nil {
		t.Fatal("argument without a path must fail")
	}

	if err := args.Set("trino=/tmp/trino.json"); err != nil {
		t.Fatal(err)
	}

	if len(args) != 1 || args[0] != "trino=/tmp/trino.json" {
		t.Fatalf("args = %v", args)
	}
}
