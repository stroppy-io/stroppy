package tpcds

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"sync"
	"time"

	"github.com/stroppy-io/stroppy/v6/pkg/bench"
)

const queryBenchmarkDisclaimer = "Read-only query execution metric; not a TPC-DS score or certification."

var (
	errQueryBenchmarkState = errors.New("tpcds: query benchmark state is missing")
	errS3MetricsStatus     = errors.New("s3 metrics endpoint returned a non-200 status")
)

type queryPerfState struct {
	ScaleFactor  float64
	Streams      int
	Repetitions  int
	CacheState   string
	DatasetID    string
	Engine       string
	Warmup       bool
	S3MetricsURL string

	mu     sync.Mutex
	phases []*queryPerfPhase
}

type queryPerfPhase struct {
	name       string
	status     string
	streams    int
	runs       []queryPerfRun
	s3Before   *s3StatsSnapshot
	s3After    *s3StatsSnapshot
	s3Captures int
	s3Err      string
}

type s3StatsSnapshot struct {
	Requests     uint64                `json:"requests"`
	BytesIn      uint64                `json:"bytes_in"`
	BytesOut     uint64                `json:"bytes_out"`
	Errors       uint64                `json:"errors"`
	LatencySumMS float64               `json:"latency_ms_sum"`
	Methods      map[string]methodStat `json:"methods,omitempty"`
	StatusCounts map[string]uint64     `json:"status_counts,omitempty"`
}

type methodStat struct {
	Requests     uint64  `json:"requests"`
	BytesIn      uint64  `json:"bytes_in"`
	BytesOut     uint64  `json:"bytes_out"`
	Errors       uint64  `json:"errors"`
	LatencySumMS float64 `json:"latency_ms_sum"`
}

type queryPerfRun struct {
	stream     int
	repetition int
	started    time.Time
	finished   time.Time
	queries    []benchmarkQuery
	complete   bool
}

type queryBenchmarkReport struct {
	Mode        string                `json:"mode"`
	Engine      string                `json:"engine"`
	DatasetID   string                `json:"dataset_id,omitempty"`
	ScaleFactor float64               `json:"scale_factor"`
	Streams     int                   `json:"streams"`
	Repetitions int                   `json:"repetitions"`
	CacheState  string                `json:"cache_state"`
	Warmup      bool                  `json:"warmup"`
	Phases      []queryBenchmarkPhase `json:"phases"`
	Queries     []queryBenchmarkQuery `json:"queries"`
	Disclaimer  string                `json:"disclaimer"`
}

type queryBenchmarkPhase struct {
	Name                string                 `json:"name"`
	Status              string                 `json:"status"`
	Streams             int                    `json:"streams"`
	WindowsSeconds      []float64              `json:"windows_seconds,omitempty"`
	Seconds             float64                `json:"seconds"`
	Statements          int                    `json:"statements"`
	StatementsPerSecond float64                `json:"statements_per_second"`
	FailedRuns          int                    `json:"failed_runs,omitempty"`
	Complete            bool                   `json:"complete"`
	S3                  *queryBenchmarkS3Stats `json:"s3,omitempty"`
	S3Error             string                 `json:"s3_error,omitempty"`
}

type queryBenchmarkS3Stats struct {
	Requests     uint64            `json:"requests"`
	BytesIn      uint64            `json:"bytes_in"`
	BytesOut     uint64            `json:"bytes_out"`
	Errors       uint64            `json:"errors"`
	LatencyMSAvg float64           `json:"latency_ms_avg"`
	StatusCounts map[string]uint64 `json:"status_counts,omitempty"`
}

type queryBenchmarkQuery struct {
	Name     string  `json:"name"`
	Runs     int     `json:"runs"`
	MedianMS float64 `json:"median_ms"`
	P95MS    float64 `json:"p95_ms"`
	MaxMS    float64 `json:"max_ms"`
}

func (w *workload) executeQueryBenchmark(d *bench.Def, wrap func(bench.Action) bench.Action) error {
	if w.schemaFile != "" || w.sqlFile != "" || w.genStream >= 0 {
		return errQueryBenchmarkOptions
	}

	if !generatedStreamsSupported(w.driver) {
		return fmt.Errorf("%w: driver %s", errQueryBenchmarkOptions, w.driver)
	}

	if w.queryS3StatsURL != "" {
		parsed, err := url.Parse(w.queryS3StatsURL)
		if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
			return fmt.Errorf("%w: invalid s3-metrics-url", errQueryBenchmarkOptions)
		}
	}

	w.queryPerf = &queryPerfState{
		ScaleFactor: w.scaleFactor, Streams: w.streams, Repetitions: w.queryRepetitions,
		CacheState: w.queryCacheState, DatasetID: w.queryDatasetID,
		Engine: string(w.driver), Warmup: w.queryWarmup, S3MetricsURL: w.queryS3StatsURL,
	}

	d.Report.Contribute("tpcds.query_benchmark", 1, w.queryBenchmarkContribution)
	d.Report.Render("tpcds.query_benchmark", renderQueryBenchmark)

	if answerValidationSupported(w.driver) {
		d.Execution.Step("validate_answers", wrap(w.validate))
	}

	if w.queryWarmup {
		d.Execution.Step("query_warmup", wrap(w.queryWarmupAction))
	}

	power := w.queryPerf.addPhase("power", 1)
	w.captureS3Stats(power)

	power.status = string(d.Execution.WorkerStep("query_power",
		w.queryInitializer("power", 1, wrap), bench.OncePerWorker(1)).Status)
	w.captureS3Stats(power)

	throughput := w.queryPerf.addPhase("throughput", w.streams)
	w.captureS3Stats(throughput)

	throughput.status = string(d.Execution.WorkerStep("query_throughput",
		w.queryInitializer("throughput", w.streams, wrap), bench.OncePerWorker(w.streams)).Status)
	w.captureS3Stats(throughput)

	return d.Execution.Err()
}

func (w *workload) queryInitializer(phase string, workers int, wrap func(bench.Action) bench.Action) bench.WorkerInit {
	return func(ctx context.Context, b *bench.Bench) (bench.Action, error) {
		stream := 0
		if workers > 1 {
			// Stream 0 is the power run; throughput streams are distinct.
			stream = b.Worker() + 1
		}

		queries, err := w.streamQueries(stream)
		if err != nil {
			return nil, err
		}

		queries, err = benchmarkQueryOrder(queries, stream)
		if err != nil {
			return nil, err
		}

		session, err := b.Session(ctx)
		if err != nil {
			return nil, err
		}

		return wrap(func(ctx context.Context, _ *bench.Bench) error {
			for repetition := range w.queryPerf.Repetitions {
				if err := ctx.Err(); err != nil {
					return err
				}

				if err := w.runQueryPerf(ctx, session, phase, stream, repetition, queries); err != nil {
					return err
				}
			}

			return nil
		}), nil
	}
}

func (w *workload) runQueryPerf(
	ctx context.Context, session *bench.Session, phase string, stream, repetition int, queries []namedQuery,
) error {
	run := queryPerfRun{stream: stream, repetition: repetition, started: time.Now()}

	defer func() {
		run.finished = time.Now()
		w.queryPerf.appendRun(phase, &run)
	}()

	for _, query := range queries {
		if err := ctx.Err(); err != nil {
			return err
		}

		started := time.Now()
		err := session.Exec(ctx, query.sql, nil)
		elapsed := time.Since(started)

		if metric := w.metrics[query.name]; metric != nil {
			metric.record(ctx, elapsed, err != nil)
		}

		measurement := benchmarkQuery{Name: query.name, Seconds: elapsed.Seconds()}
		if err != nil {
			measurement.Error = err.Error()
		}

		run.queries = append(run.queries, measurement)

		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}

			return bench.Fatal(err)
		}
	}

	run.complete = true

	return nil
}

func (w *workload) captureS3Stats(phase *queryPerfPhase) {
	if w.queryPerf.S3MetricsURL == "" {
		return
	}

	snapshot, err := fetchS3Stats(w.queryPerf.S3MetricsURL)
	phase.s3Captures++

	if err != nil {
		if phase.s3Err == "" {
			phase.s3Err = err.Error()
		}

		return
	}

	if phase.s3Captures == 1 {
		phase.s3Before = snapshot
	} else {
		phase.s3After = snapshot
	}
}

func fetchS3Stats(endpoint string) (*s3StatsSnapshot, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, http.NoBody)
	if err != nil {
		return nil, err
	}

	response, err := http.DefaultClient.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()

	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%w: %s", errS3MetricsStatus, response.Status)
	}

	var snapshot s3StatsSnapshot
	if err := json.NewDecoder(response.Body).Decode(&snapshot); err != nil {
		return nil, err
	}

	return &snapshot, nil
}

func (w *workload) queryWarmupAction(ctx context.Context, b *bench.Bench) error {
	queries, err := w.streamQueries(0)
	if err != nil {
		return err
	}

	queries, err = benchmarkQueryOrder(queries, 0)
	if err != nil {
		return err
	}

	session, err := b.Session(ctx)
	if err != nil {
		return err
	}

	for _, query := range queries {
		if err := ctx.Err(); err != nil {
			return err
		}

		if err := session.Exec(ctx, query.sql, nil); err != nil {
			return bench.Fatal(err)
		}
	}

	return nil
}

func (s *queryPerfState) addPhase(name string, streams int) *queryPerfPhase {
	s.mu.Lock()
	defer s.mu.Unlock()

	for _, phase := range s.phases {
		if phase.name == name {
			return phase
		}
	}

	phase := &queryPerfPhase{name: name, streams: streams}
	s.phases = append(s.phases, phase)

	return phase
}

func (s *queryPerfState) appendRun(phase string, run *queryPerfRun) {
	s.mu.Lock()
	defer s.mu.Unlock()

	for _, candidate := range s.phases {
		if candidate.name == phase {
			candidate.runs = append(candidate.runs, *run)

			return
		}
	}

	s.phases = append(s.phases, &queryPerfPhase{name: phase, runs: []queryPerfRun{*run}})
}

func (w *workload) queryBenchmarkContribution(_ bench.ReportContext) (bench.ReportContribution, error) {
	if w.queryPerf == nil {
		return bench.ReportContribution{}, errQueryBenchmarkState
	}

	w.queryPerf.mu.Lock()
	defer w.queryPerf.mu.Unlock()

	return bench.ReportContribution{Data: buildQueryBenchmarkReport(w.queryPerf)}, nil
}

func buildQueryBenchmarkReport(state *queryPerfState) queryBenchmarkReport {
	value := queryBenchmarkReport{
		Mode: "read_only_query", Engine: state.Engine, DatasetID: state.DatasetID,
		ScaleFactor: state.ScaleFactor, Streams: state.Streams, Repetitions: state.Repetitions,
		CacheState: state.CacheState, Warmup: state.Warmup, Disclaimer: queryBenchmarkDisclaimer,
	}

	durations := map[string][]float64{}

	for _, phase := range state.phases {
		summary := summarizeQueryPhase(phase)
		value.Phases = append(value.Phases, summary)

		for i := range phase.runs {
			for _, query := range phase.runs[i].queries {
				durations[query.Name] = append(durations[query.Name], query.Seconds*1000)
			}
		}
	}

	names := make([]string, 0, len(durations))
	for name := range durations {
		names = append(names, name)
	}

	sort.Strings(names)

	for _, name := range names {
		samples := durations[name]
		sort.Float64s(samples)

		value.Queries = append(value.Queries, queryBenchmarkQuery{
			Name: name, Runs: len(samples), MedianMS: percentile(samples, 0.50),
			P95MS: percentile(samples, 0.95), MaxMS: samples[len(samples)-1],
		})
	}

	return value
}

type queryPhaseWindow struct {
	started    time.Time
	finished   time.Time
	statements int
	complete   bool
}

func summarizeQueryPhase(phase *queryPerfPhase) queryBenchmarkPhase {
	windows, statements, failed := collectPhaseWindows(phase)

	summary := queryBenchmarkPhase{
		Name: phase.name, Status: phase.status, Streams: phase.streams,
		Statements: statements, FailedRuns: failed,
	}
	summary.WindowsSeconds, summary.Seconds, summary.StatementsPerSecond, summary.Complete = windowRates(windows)

	if phase.s3Before != nil && phase.s3After != nil {
		summary.S3 = s3StatsDelta(phase.s3Before, phase.s3After)
	}

	summary.S3Error = phase.s3Err

	return summary
}

func collectPhaseWindows(phase *queryPerfPhase) (windows map[int]*queryPhaseWindow, statements, failed int) {
	windows = map[int]*queryPhaseWindow{}
	statements, failed = 0, 0

	for i := range phase.runs {
		run := &phase.runs[i]
		statements += len(run.queries)

		if !run.complete {
			failed++
		}

		if run.started.IsZero() || run.finished.IsZero() {
			continue
		}

		window, ok := windows[run.repetition]
		if !ok {
			window = &queryPhaseWindow{started: run.started, complete: true}
			windows[run.repetition] = window
		}

		if run.started.Before(window.started) {
			window.started = run.started
		}

		if run.finished.After(window.finished) {
			window.finished = run.finished
		}

		window.statements += len(run.queries)
		window.complete = window.complete && run.complete
	}

	return windows, statements, failed
}

func windowRates(windows map[int]*queryPhaseWindow) (seconds []float64, median, rate float64, complete bool) {
	seconds = make([]float64, 0, len(windows))
	windowStatements := 0
	complete = len(windows) > 0

	for _, window := range windows {
		elapsed := window.finished.Sub(window.started).Seconds()
		if elapsed <= 0 {
			continue
		}

		seconds = append(seconds, elapsed)
		windowStatements += window.statements
		complete = complete && window.complete
	}

	sort.Float64s(seconds)
	median = percentile(seconds, 0.50)

	var total float64
	for _, value := range seconds {
		total += value
	}

	if total > 0 {
		rate = float64(windowStatements) / total
	}

	return seconds, median, rate, complete
}

func s3StatsDelta(before, after *s3StatsSnapshot) *queryBenchmarkS3Stats {
	if after.Requests < before.Requests {
		return nil
	}

	requests := after.Requests - before.Requests
	value := &queryBenchmarkS3Stats{
		Requests: requests,
		BytesIn:  subtract(after.BytesIn, before.BytesIn),
		BytesOut: subtract(after.BytesOut, before.BytesOut),
		Errors:   subtract(after.Errors, before.Errors),
	}

	if requests > 0 {
		value.LatencyMSAvg = (after.LatencySumMS - before.LatencySumMS) / float64(requests)
	}

	for status, count := range after.StatusCounts {
		if count > before.StatusCounts[status] {
			if value.StatusCounts == nil {
				value.StatusCounts = map[string]uint64{}
			}

			value.StatusCounts[status] = count - before.StatusCounts[status]
		}
	}

	return value
}

func subtract(after, before uint64) uint64 {
	if after < before {
		return 0
	}

	return after - before
}

func percentile(values []float64, fraction float64) float64 {
	if len(values) == 0 {
		return 0
	}

	index := int(fraction * float64(len(values)))
	if index >= len(values) {
		index = len(values) - 1
	}

	return values[index]
}

func renderQueryBenchmark(writer io.Writer, data json.RawMessage) error {
	var value queryBenchmarkReport
	if err := json.Unmarshal(data, &value); err != nil {
		return err
	}

	if _, err := fmt.Fprintf(writer,
		"TPC-DS read-only query benchmark @%g: %d statements, power=%s, "+
			"throughput=%.1f statements/s (Sq=%d, reps=%d, cache=%s)\n",
		value.ScaleFactor, statementTotal(value.Phases), formatSeconds(value.Phases, "power"),
		statementRate(value.Phases, "throughput"), value.Streams, value.Repetitions, value.CacheState); err != nil {
		return err
	}

	for i := range value.Phases {
		phase := &value.Phases[i]

		switch {
		case phase.S3 != nil:
			fmt.Fprintf(writer, "  %s S3: %d requests, %d bytes read, %d bytes written, %d errors, %.1f ms avg\n",
				phase.Name, phase.S3.Requests, phase.S3.BytesOut, phase.S3.BytesIn, phase.S3.Errors, phase.S3.LatencyMSAvg)
		case phase.S3Error != "":
			fmt.Fprintf(writer, "  %s S3: unavailable (%s)\n", phase.Name, phase.S3Error)
		}
	}

	return nil
}

func statementTotal(phases []queryBenchmarkPhase) int {
	total := 0

	for i := range phases {
		total += phases[i].Statements
	}

	return total
}

func formatSeconds(phases []queryBenchmarkPhase, name string) string {
	for i := range phases {
		if phases[i].Name == name {
			return fmt.Sprintf("%.3fs", phases[i].Seconds)
		}
	}

	return "n/a"
}

func statementRate(phases []queryBenchmarkPhase, name string) float64 {
	for i := range phases {
		if phases[i].Name == name {
			return phases[i].StatementsPerSecond
		}
	}

	return 0
}
