// Command tpcds_perf compares read-only TPC-DS query benchmark reports from
// different drivers. It reads report-file JSON documents; it does not execute
// queries or write to any database.
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"sort"
	"strings"
)

type reportArgs []string

func (args *reportArgs) String() string { return strings.Join(*args, ",") }

func (args *reportArgs) Set(value string) error {
	name, path, ok := strings.Cut(value, "=")
	if !ok || name == "" || path == "" {
		return errors.New("report must be NAME=PATH")
	}

	*args = append(*args, value)

	return nil
}

type workloadReport struct {
	Kind string          `json:"kind"`
	Data json.RawMessage `json:"data"`
}

type runReport struct {
	WorkloadReports []workloadReport `json:"workload_reports"`
}

type queryReport struct {
	Engine      string         `json:"engine"`
	DatasetID   string         `json:"dataset_id"`
	ScaleFactor float64        `json:"scale_factor"`
	Streams     int            `json:"streams"`
	Repetitions int            `json:"repetitions"`
	CacheState  string         `json:"cache_state"`
	Phases      []queryPhase   `json:"phases"`
	Queries     []queryLatency `json:"queries"`
}

type queryPhase struct {
	Name                string     `json:"name"`
	Seconds             float64    `json:"seconds"`
	StatementsPerSecond float64    `json:"statements_per_second"`
	Statements          int        `json:"statements"`
	S3                  *s3Summary `json:"s3,omitempty"`
	S3Error             string     `json:"s3_error,omitempty"`
}

type s3Summary struct {
	Requests     uint64  `json:"requests"`
	BytesIn      uint64  `json:"bytes_in"`
	BytesOut     uint64  `json:"bytes_out"`
	Errors       uint64  `json:"errors"`
	LatencyMSAvg float64 `json:"latency_ms_avg"`
}

type queryLatency struct {
	Name     string  `json:"name"`
	Runs     int     `json:"runs"`
	MedianMS float64 `json:"median_ms"`
	P95MS    float64 `json:"p95_ms"`
	MaxMS    float64 `json:"max_ms"`
}

type row struct {
	Name         string
	Path         string
	Report       queryReport
	PowerSeconds float64
	ThroughputPS float64
	S3Requests   uint64
	S3ReadBytes  uint64
	S3WriteBytes uint64
	S3Errors     uint64
}

func main() {
	var reports reportArgs

	perQuery := flag.Bool("per-query", false, "Print per-query median/p95 latency")
	format := flag.String("format", "text", "Output format: text or markdown")
	flag.Var(&reports, "report", "Benchmark report as NAME=PATH (repeatable)")
	flag.Parse()

	if len(reports) < 2 {
		fmt.Fprintln(os.Stderr, "at least two -report NAME=PATH arguments are required")
		os.Exit(2)
	}

	if *format != "text" && *format != "markdown" {
		fmt.Fprintln(os.Stderr, "format must be text or markdown")
		os.Exit(2)
	}

	rows := make([]row, 0, len(reports))
	for _, entry := range reports {
		name, path, _ := strings.Cut(entry, "=")

		report, err := readQueryReport(path)
		if err != nil {
			fmt.Fprintf(os.Stderr, "%s: %v\n", name, err)
			os.Exit(1)
		}

		rows = append(rows, summarize(name, path, report))
	}

	renderAggregate(rows, *format)
	if *perQuery {
		renderPerQuery(rows, *format)
	}
}

func readQueryReport(path string) (queryReport, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return queryReport{}, err
	}

	var run runReport
	if err := json.Unmarshal(data, &run); err != nil {
		return queryReport{}, fmt.Errorf("parse report: %w", err)
	}

	for _, contribution := range run.WorkloadReports {
		if contribution.Kind != "tpcds.query_benchmark" {
			continue
		}

		var value queryReport
		if err := json.Unmarshal(contribution.Data, &value); err != nil {
			return queryReport{}, fmt.Errorf("parse query benchmark: %w", err)
		}

		return value, nil
	}

	return queryReport{}, errors.New("report has no tpcds.query_benchmark contribution")
}

func summarize(name, path string, report queryReport) row {
	value := row{Name: name, Path: path, Report: report}

	for _, phase := range report.Phases {
		switch phase.Name {
		case "power":
			value.PowerSeconds = phase.Seconds
		case "throughput":
			value.ThroughputPS = phase.StatementsPerSecond
		default:
			continue
		}

		if phase.S3 != nil {
			value.S3Requests += phase.S3.Requests
			value.S3ReadBytes += phase.S3.BytesOut
			value.S3WriteBytes += phase.S3.BytesIn
			value.S3Errors += phase.S3.Errors
		}
	}

	return value
}

func renderAggregate(rows []row, format string) {
	if format == "markdown" {
		fmt.Println("| engine | dataset | SF | streams | reps | cache | power s | statements/s | S3 requests | S3 read B | S3 write B | S3 errors |")
		fmt.Println("| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |")
	} else {
		fmt.Printf("%-10s %-10s %6s %7s %5s %8s %12s %12s %12s %10s\n",
			"engine", "dataset", "SF", "streams", "reps", "cache", "power_s", "statements/s", "S3_read_B", "S3_err")
	}

	for _, value := range rows {
		dataset := value.Report.DatasetID
		if dataset == "" {
			dataset = "-"
		}

		if format == "markdown" {
			fmt.Printf("| %s | %s | %g | %d | %d | %s | %.3f | %.1f | %d | %d | %d | %d |\n",
				value.Name, dataset, value.Report.ScaleFactor, value.Report.Streams,
				value.Report.Repetitions, value.Report.CacheState, value.PowerSeconds,
				value.ThroughputPS, value.S3Requests, value.S3ReadBytes, value.S3WriteBytes, value.S3Errors)
		} else {
			fmt.Printf("%-10s %-10s %6g %7d %5d %8s %12.3f %12.1f %12d %10d\n",
				value.Name, dataset, value.Report.ScaleFactor, value.Report.Streams,
				value.Report.Repetitions, value.Report.CacheState, value.PowerSeconds,
				value.ThroughputPS, value.S3ReadBytes, value.S3Errors)
		}
	}
}

func renderPerQuery(rows []row, format string) {
	if len(rows) == 0 {
		return
	}

	perEngine := make([]map[string]queryLatency, len(rows))
	unique := map[string]bool{}

	for i, value := range rows {
		perEngine[i] = make(map[string]queryLatency, len(value.Report.Queries))
		for _, query := range value.Report.Queries {
			perEngine[i][query.Name] = query
			unique[query.Name] = true
		}
	}

	names := make([]string, 0, len(unique))
	for name := range unique {
		names = append(names, name)
	}

	sort.Strings(names)

	if format == "markdown" {
		fmt.Print("\n| query |")
		for _, value := range rows {
			fmt.Printf(" %s p50/p95 |", value.Name)
		}

		fmt.Println()
		fmt.Print("| --- |")
		for range rows {
			fmt.Print(" --- |")
		}

		fmt.Println()
	} else {
		fmt.Printf("\n%-16s", "query")
		for _, value := range rows {
			fmt.Printf(" %-22s", value.Name+" p50/p95")
		}

		fmt.Println()
	}

	for _, name := range names {
		if format == "markdown" {
			fmt.Printf("| %s |", name)
		} else {
			fmt.Printf("%-16s", name)
		}

		for _, engine := range perEngine {
			query, ok := engine[name]
			if !ok {
				if format == "markdown" {
					fmt.Print(" - |")
				} else {
					fmt.Printf(" %-22s", "-")
				}

				continue
			}

			if format == "markdown" {
				fmt.Printf(" %.1f/%.1f |", query.MedianMS, query.P95MS)
			} else {
				fmt.Printf(" %9.1f/%9.1f", query.MedianMS, query.P95MS)
			}
		}

		fmt.Println()
	}
}
