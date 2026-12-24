package tpch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/stroppy-io/stroppy/v6/pkg/bench"
	"github.com/stroppy-io/stroppy/v6/pkg/bench/mpp"
	"github.com/stroppy-io/stroppy/v6/pkg/report"
)

type queryStream struct {
	ID         int                       `json:"id"`
	Seed       int64                     `json:"seed"`
	Order      [22]int                   `json:"order"`
	Parameters map[string]map[string]any `json:"parameters"`
	Attempted  int                       `json:"attempted"`
	Succeeded  int                       `json:"succeeded"`
	Errors     int                       `json:"errors"`
	Complete   bool                      `json:"complete"`
	started    time.Time
	finished   time.Time
}

type streamReport struct {
	Status             string        `json:"status"`
	Scope              string        `json:"scope"`
	TPCCompliant       bool          `json:"tpc_compliant"`
	Reason             string        `json:"reason"`
	Streams            []queryStream `json:"streams"`
	MeasurementSeconds float64       `json:"measurement_seconds"`
	QueriesPerHour     *float64      `json:"queries_per_hour,omitempty"`
}

func (w *workload) streamInitializer(dialect *mpp.Selection) bench.WorkerInit {
	check := dialect.Step(func(context.Context, *bench.Bench) error { return nil })

	return func(ctx context.Context, b *bench.Bench) (bench.Action, error) {
		if err := check(ctx, b); err != nil {
			return nil, err
		}

		if _, err := b.Session(ctx); err != nil {
			return nil, err
		}

		return w.streamAction(), nil
	}
}

func (w *workload) streamAction() bench.Action {
	return func(ctx context.Context, b *bench.Bench) error {
		stream := &w.streams[b.Worker()]

		message := "TPC-H query-only stream; RF1/RF2 refresh functions are not executed"
		if w.refresh != nil {
			message = "TPC-H refresh-enabled phase; not a full canonical benchmark"
		}

		b.Log.Warn(message, "stream", stream.ID, "seed", stream.Seed)

		total := float64(len(stream.Order))
		for index, number := range stream.Order {
			if ctx.Err() != nil {
				return ctx.Err()
			}

			session, err := b.Session(ctx)
			if err != nil {
				return fmt.Errorf("open TPC-H stream session: %w", err)
			}

			if err := w.runStreamQuery(ctx, b, session, stream, queryNames[number-1], index, total); err != nil {
				return err
			}
		}

		stream.Complete = stream.Attempted == len(queryNames)

		return nil
	}
}

func (w *workload) runStreamQuery(
	ctx context.Context, b *bench.Bench, session *bench.Session, stream *queryStream,
	name string, index int, total float64,
) error {
	body, _ := w.sql.Query(name, "body")

	b.Progress(ctx, bench.ProgressUpdate{Activity: name, Unit: "queries", Current: float64(index), Total: &total})

	start := time.Now()
	if stream.started.IsZero() {
		stream.started = start
	}

	body, args, renderErr := w.queryArgs(body, stream.Parameters[name])
	if renderErr != nil {
		return renderErr
	}

	queryCtx := w.queryContext(ctx)

	_, err := session.RawRows(queryCtx, body, args)
	stream.finished = time.Now()
	elapsed := stream.finished.Sub(start).Seconds() * 1000

	b.Progress(ctx, bench.ProgressUpdate{Activity: name, Unit: "queries", Current: float64(index + 1), Total: &total})
	w.recordAttempt(ctx, name, elapsed, err != nil)

	stream.Attempted++
	if err != nil {
		stream.Errors++

		return w.streamQueryError(ctx, b, session, name, err)
	}

	stream.Succeeded++
	b.Log.Info("query completed", "query", name, "stream", stream.ID,
		"seed", stream.Seed, "milliseconds", elapsed)

	return nil
}

func (w *workload) streamQueryError(
	ctx context.Context, b *bench.Bench, session *bench.Session, name string, err error,
) error {
	w.queryFailures.Store(true)

	if w.refresh != nil {
		return bench.Fatal(err)
	}

	if ctx.Err() != nil {
		return ctx.Err()
	}

	b.RecordError(name, err)

	if errors.Is(err, bench.ErrSessionInvalidated) {
		if err := session.Close(ctx); err != nil {
			return fmt.Errorf("close invalidated TPC-H stream session: %w", err)
		}
	}

	return nil
}

func (w *workload) streamContribution(snapshot bench.ReportContext) (bench.ReportContribution, error) {
	if len(w.streams) == 0 {
		return bench.ReportContribution{
			Status: report.WorkloadReportSkipped, Reason: "generated query streams were not selected",
		}, nil
	}

	value := streamReport{
		Status: "complete", Scope: "query-only", Streams: w.streams,
		Reason: "RF1/RF2 refresh functions and full TPC-H benchmark sequencing are not executed",
	}
	if w.refresh != nil {
		value.Scope = "query-with-refresh"
		value.Reason = w.refresh.Reason
	}

	if snapshot.Status != report.StatusCompleted {
		value.Status = "incomplete"
	}

	var first, last time.Time

	queries := 0

	for i := range w.streams {
		stream := &w.streams[i]
		if !stream.Complete || stream.Errors != 0 {
			value.Status = "incomplete"
		}

		if !stream.started.IsZero() && (first.IsZero() || stream.started.Before(first)) {
			first = stream.started
		}

		if stream.finished.After(last) {
			last = stream.finished
		}

		queries += stream.Succeeded
	}

	if w.refresh != nil {
		var complete bool

		first, last, complete = w.refreshWindow()
		if !complete {
			value.Status = "incomplete"
		}
	}

	if !first.IsZero() && !last.IsZero() {
		value.MeasurementSeconds = last.Sub(first).Seconds()
	}

	if value.Status == "complete" && snapshot.Status == report.StatusCompleted && value.MeasurementSeconds > 0 {
		rate := float64(queries) * 3600 / value.MeasurementSeconds
		value.QueriesPerHour = &rate
	}

	return bench.ReportContribution{Data: value}, nil
}

func renderStreams(writer io.Writer, data json.RawMessage) error {
	var value streamReport
	if err := json.Unmarshal(data, &value); err != nil {
		return err
	}

	label := "TPC-H query-only streams: %s; RF1/RF2 absent, not a full TPC-H result\n"
	if value.Scope == "query-with-refresh" {
		label = "TPC-H query streams with RF1/RF2: %s; not a full canonical TPC-H result\n"
	}

	_, err := fmt.Fprintf(writer, label, value.Status)
	if err != nil {
		return err
	}

	if value.QueriesPerHour != nil {
		_, err := fmt.Fprintf(writer, "Query throughput: %.1f queries/hour (%d streams, %.6f seconds)\n",
			*value.QueriesPerHour, len(value.Streams), value.MeasurementSeconds)

		return err
	}

	return nil
}
