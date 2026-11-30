package tpcds

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"sync"
	"time"

	"github.com/stroppy-io/stroppy/v6/pkg/bench"
)

const queryBenchmarkDisclaimer = "Read-only query execution metric; not a TPC-DS score or certification."

type queryPerfState struct {
	ScaleFactor float64
	Streams     int
	Repetitions int
	CacheState  string
	DatasetID   string
	Engine      string
	Warmup      bool

	mu     sync.Mutex
	phases []*queryPerfPhase
}

type queryPerfPhase struct {
	name    string
	status  string
	streams int
	runs    []queryPerfRun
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
	Name                string    `json:"name"`
	Status              string    `json:"status"`
	Streams             int       `json:"streams"`
	WindowsSeconds      []float64 `json:"windows_seconds,omitempty"`
	Seconds             float64   `json:"seconds"`
	Statements          int       `json:"statements"`
	StatementsPerSecond float64   `json:"statements_per_second"`
	FailedRuns          int       `json:"failed_runs,omitempty"`
	Complete            bool      `json:"complete"`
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

	w.queryPerf = &queryPerfState{
		ScaleFactor: w.scaleFactor, Streams: w.streams, Repetitions: w.queryRepetitions,
		CacheState: w.queryCacheState, DatasetID: w.queryDatasetID,
		Engine: string(w.driver), Warmup: w.queryWarmup,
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
	power.status = string(d.Execution.WorkerStep("query_power",
		w.queryInitializer("power", 1, wrap), bench.OncePerWorker(1)).Status)

	throughput := w.queryPerf.addPhase("throughput", w.streams)
	throughput.status = string(d.Execution.WorkerStep("query_throughput",
		w.queryInitializer("throughput", w.streams, wrap), bench.OncePerWorker(w.streams)).Status)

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
		w.queryPerf.appendRun(phase, run)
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

func (s *queryPerfState) appendRun(phase string, run queryPerfRun) {
	s.mu.Lock()
	defer s.mu.Unlock()

	for _, candidate := range s.phases {
		if candidate.name == phase {
			candidate.runs = append(candidate.runs, run)

			return
		}
	}

	s.phases = append(s.phases, &queryPerfPhase{name: phase, runs: []queryPerfRun{run}})
}

func (w *workload) queryBenchmarkContribution(_ bench.ReportContext) (bench.ReportContribution, error) {
	if w.queryPerf == nil {
		return bench.ReportContribution{}, errors.New("tpcds: query benchmark state is missing")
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

		for _, run := range phase.runs {
			for _, query := range run.queries {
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
	windows := map[int]*queryPhaseWindow{}
	statements := 0
	failed := 0

	for _, run := range phase.runs {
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

	summary := queryBenchmarkPhase{
		Name: phase.name, Status: phase.status, Streams: phase.streams,
		Statements: statements, FailedRuns: failed, Complete: len(windows) > 0,
	}

	var seconds []float64
	var windowStatements int

	for _, window := range windows {
		elapsed := window.finished.Sub(window.started).Seconds()
		if elapsed <= 0 {
			continue
		}

		seconds = append(seconds, elapsed)
		windowStatements += window.statements
		summary.Complete = summary.Complete && window.complete
	}

	sort.Float64s(seconds)
	summary.WindowsSeconds = seconds
	summary.Seconds = percentile(seconds, 0.50)

	var total float64
	for _, value := range seconds {
		total += value
	}

	if total > 0 {
		summary.StatementsPerSecond = float64(windowStatements) / total
	}

	return summary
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

	_, err := fmt.Fprintf(writer,
		"TPC-DS read-only query benchmark @%g: %d statements, power=%s, throughput=%.1f statements/s (Sq=%d, reps=%d, cache=%s)\n",
		value.ScaleFactor, statementTotal(value.Phases), formatSeconds(value, "power"),
		statementRate(value, "throughput"), value.Streams, value.Repetitions, value.CacheState)

	return err
}

func statementTotal(phases []queryBenchmarkPhase) int {
	total := 0
	for _, phase := range phases {
		total += phase.Statements
	}

	return total
}

func formatSeconds(value queryBenchmarkReport, name string) string {
	for _, phase := range value.Phases {
		if phase.Name == name {
			return fmt.Sprintf("%.3fs", phase.Seconds)
		}
	}

	return "n/a"
}

func statementRate(value queryBenchmarkReport, name string) float64 {
	for _, phase := range value.Phases {
		if phase.Name == name {
			return phase.StatementsPerSecond
		}
	}

	return 0
}
