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
	"strconv"
	"strings"
)

var (
	errReportArgument      = errors.New("report must be NAME=PATH")
	errNoQueryContribution = errors.New("report has no tpcds.query_benchmark contribution")
)

type reportArgs []string

func (args *reportArgs) String() string { return strings.Join(*args, ",") }

func (args *reportArgs) Set(value string) error {
	name, path, ok := strings.Cut(value, "=")
	if !ok || name == "" || path == "" {
		return errReportArgument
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
	Status              string     `json:"status"`
	Complete            bool       `json:"complete"`
	FailedRuns          int        `json:"failed_runs,omitempty"`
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
	Name          string
	Path          string
	Report        queryReport
	PowerSeconds  float64
	ThroughputPS  float64
	S3Requests    uint64
	S3ReadBytes   uint64
	S3WriteBytes  uint64
	S3Errors      uint64
	S3Unavailable bool
	S3Error       string
	S3Partial     bool

	IncompletePhases []string
}

const (
	minReportCount = 2
	exitFailure    = 1
	exitUsage      = 2

	markdownAggregateHeader = "| engine | dataset | SF | streams | reps | cache | power s | " +
		"statements/s | S3 requests | S3 read B | S3 write B | S3 errors |"
)

func main() {
	var reports reportArgs

	perQuery := flag.Bool("per-query", false, "Print per-query median/p95 latency")
	format := flag.String("format", "text", "Output format: text or markdown")

	flag.Var(&reports, "report", "Benchmark report as NAME=PATH (repeatable)")
	flag.Parse()

	if len(reports) < minReportCount {
		fmt.Fprintln(os.Stderr, "at least two -report NAME=PATH arguments are required")
		os.Exit(exitUsage)
	}

	if *format != "text" && *format != "markdown" {
		fmt.Fprintln(os.Stderr, "format must be text or markdown")
		os.Exit(exitUsage)
	}

	rows := make([]row, 0, len(reports))
	for _, entry := range reports {
		name, path, _ := strings.Cut(entry, "=")

		report, err := readQueryReport(path)
		if err != nil {
			fmt.Fprintf(os.Stderr, "%s: %v\n", name, err)
			os.Exit(exitFailure)
		}

		rows = append(rows, summarize(name, path, &report))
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

	return queryReport{}, errNoQueryContribution
}

func summarize(name, path string, report *queryReport) row {
	value := row{Name: name, Path: path, Report: *report}

	expected, captured := 0, 0

	for i := range report.Phases {
		phase := &report.Phases[i]

		switch phase.Name {
		case "power":
			value.PowerSeconds = phase.Seconds
		case "throughput":
			value.ThroughputPS = phase.StatementsPerSecond
		default:
			continue
		}

		expected++

		if !phase.Complete {
			value.IncompletePhases = append(value.IncompletePhases, phase.Name)
		}

		if phase.S3Error != "" {
			value.S3Error = phase.S3Error
		}

		if phase.S3 != nil {
			captured++

			value.S3Requests += phase.S3.Requests
			value.S3ReadBytes += phase.S3.BytesOut
			value.S3WriteBytes += phase.S3.BytesIn
			value.S3Errors += phase.S3.Errors
		}
	}

	// A missing capture must not read as a measured zero.
	value.S3Unavailable = captured == 0
	value.S3Partial = captured > 0 && captured < expected

	return value
}

func s3Cell(value uint64, unavailable, partial bool) string {
	switch {
	case unavailable:
		return "n/a"
	case partial:
		return strconv.FormatUint(value, 10) + "*"
	default:
		return strconv.FormatUint(value, 10)
	}
}

func renderAggregate(rows []row, format string) {
	if format == "markdown" {
		fmt.Fprintln(os.Stdout, markdownAggregateHeader)
		fmt.Fprintln(os.Stdout, "| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |")
	} else {
		fmt.Fprintf(os.Stdout, "%-10s %-10s %6s %7s %5s %8s %12s %12s %12s %10s\n",
			"engine", "dataset", "SF", "streams", "reps", "cache", "power_s", "statements/s", "S3_read_B", "S3_err")
	}

	var notes []string

	for i := range rows {
		value := &rows[i]

		dataset := value.Report.DatasetID
		if dataset == "" {
			dataset = "-"
		}

		requests := s3Cell(value.S3Requests, value.S3Unavailable, value.S3Partial)
		read := s3Cell(value.S3ReadBytes, value.S3Unavailable, value.S3Partial)
		written := s3Cell(value.S3WriteBytes, value.S3Unavailable, value.S3Partial)
		failures := s3Cell(value.S3Errors, value.S3Unavailable, value.S3Partial)

		if format == "markdown" {
			fmt.Fprintf(os.Stdout, "| %s | %s | %g | %d | %d | %s | %.3f | %.1f | %s | %s | %s | %s |\n",
				value.Name, dataset, value.Report.ScaleFactor, value.Report.Streams,
				value.Report.Repetitions, value.Report.CacheState, value.PowerSeconds,
				value.ThroughputPS, requests, read, written, failures)
		} else {
			fmt.Fprintf(os.Stdout, "%-10s %-10s %6g %7d %5d %8s %12.3f %12.1f %12s %10s\n",
				value.Name, dataset, value.Report.ScaleFactor, value.Report.Streams,
				value.Report.Repetitions, value.Report.CacheState, value.PowerSeconds,
				value.ThroughputPS, read, failures)
		}

		note := aggregateNote(value)
		if note == "" {
			continue
		}

		if format == "markdown" {
			// A note between table rows would create a malformed extra row.
			notes = append(notes, value.Name+" ("+dataset+"): "+note)
		} else {
			fmt.Fprintf(os.Stdout, "  %s\n", note)
		}
	}

	if format == "markdown" {
		for _, note := range notes {
			fmt.Fprintf(os.Stdout, "- %s\n", note)
		}
	}
}

func aggregateNote(value *row) string {
	var notes []string

	if len(value.IncompletePhases) > 0 {
		notes = append(notes, "incomplete phase(s): "+strings.Join(value.IncompletePhases, ", "))
	}

	switch {
	case value.S3Unavailable && value.S3Error != "":
		notes = append(notes, "S3 unavailable: "+value.S3Error)
	case value.S3Partial && value.S3Error != "":
		notes = append(notes, "S3 partial: "+value.S3Error)
	}

	return strings.Join(notes, "; ")
}

func renderPerQuery(rows []row, format string) {
	if len(rows) == 0 {
		return
	}

	perEngine, names := queryLatencies(rows)
	renderPerQueryHeader(rows, format)

	for _, name := range names {
		renderPerQueryRow(name, perEngine, format)
	}
}

func queryLatencies(rows []row) (perEngine []map[string]queryLatency, names []string) {
	perEngine = make([]map[string]queryLatency, len(rows))
	unique := map[string]bool{}

	for i := range rows {
		perEngine[i] = make(map[string]queryLatency, len(rows[i].Report.Queries))

		for q := range rows[i].Report.Queries {
			query := rows[i].Report.Queries[q]
			perEngine[i][query.Name] = query
			unique[query.Name] = true
		}
	}

	names = make([]string, 0, len(unique))
	for name := range unique {
		names = append(names, name)
	}

	sort.Strings(names)

	return perEngine, names
}

func renderPerQueryHeader(rows []row, format string) {
	if format == "markdown" {
		fmt.Fprint(os.Stdout, "\n| query |")

		for i := range rows {
			fmt.Fprintf(os.Stdout, " %s p50/p95 |", rows[i].Name)
		}

		fmt.Fprintln(os.Stdout)
		fmt.Fprint(os.Stdout, "| --- |")

		for range rows {
			fmt.Fprint(os.Stdout, " --- |")
		}

		fmt.Fprintln(os.Stdout)

		return
	}

	fmt.Fprintf(os.Stdout, "\n%-16s", "query")

	for i := range rows {
		fmt.Fprintf(os.Stdout, " %-22s", rows[i].Name+" p50/p95")
	}

	fmt.Fprintln(os.Stdout)
}

func renderPerQueryRow(name string, perEngine []map[string]queryLatency, format string) {
	if format == "markdown" {
		fmt.Fprintf(os.Stdout, "| %s |", name)
	} else {
		fmt.Fprintf(os.Stdout, "%-16s", name)
	}

	for i := range perEngine {
		query, ok := perEngine[i][name]
		if !ok {
			renderMissingQuery(format)

			continue
		}

		if format == "markdown" {
			fmt.Fprintf(os.Stdout, " %.1f/%.1f |", query.MedianMS, query.P95MS)
		} else {
			fmt.Fprintf(os.Stdout, " %9.1f/%9.1f", query.MedianMS, query.P95MS)
		}
	}

	fmt.Fprintln(os.Stdout)
}

func renderMissingQuery(format string) {
	if format == "markdown" {
		fmt.Fprint(os.Stdout, " - |")

		return
	}

	fmt.Fprintf(os.Stdout, " %-22s", "-")
}
