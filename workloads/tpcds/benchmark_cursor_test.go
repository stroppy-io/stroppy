package tpcds

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/stroppy-io/stroppy/v6/pkg/bench"
	"github.com/stroppy-io/stroppy/v6/pkg/config"
	"github.com/stroppy-io/stroppy/v6/pkg/driver"
	"github.com/stroppy-io/stroppy/v6/pkg/driver/impala"
	"github.com/stroppy-io/stroppy/v6/pkg/driver/noop"
	"github.com/stroppy-io/stroppy/v6/pkg/driver/stats"
)

type benchmarkCursor struct {
	driver.Rows
	reads   int
	closed  bool
	failure error
}

func (r *benchmarkCursor) Columns() []string { return []string{"value"} }
func (r *benchmarkCursor) Next() bool {
	r.reads++

	return r.reads <= 2
}
func (r *benchmarkCursor) Values() []any { return []any{int64(r.reads)} }
func (r *benchmarkCursor) Err() error {
	if r.reads > 2 {
		return r.failure
	}

	return nil
}

func (r *benchmarkCursor) Close() error {
	r.closed = true

	return nil
}

type benchmarkCursorDriver struct {
	driver.Driver
	cursor *benchmarkCursor
}

func (d *benchmarkCursorDriver) RunQuery(context.Context, string, map[string]any) (*driver.QueryResult, error) {
	return &driver.QueryResult{Stats: &stats.Query{}, Rows: d.cursor}, nil
}

func (*benchmarkCursorDriver) SessionCapacity() int { return 0 }

func (d *benchmarkCursorDriver) OpenSession(context.Context) (driver.Session, error) {
	return &benchmarkCursorSession{backend: d}, nil
}

type benchmarkCursorSession struct {
	driver.Session
	backend *benchmarkCursorDriver
}

func (s *benchmarkCursorSession) RunQuery(
	ctx context.Context, sql string, args map[string]any,
) (*driver.QueryResult, error) {
	return s.backend.RunQuery(ctx, sql, args)
}
func (*benchmarkCursorSession) Close(context.Context) error { return nil }

func TestBenchmarkDrainsResultsAndReportsLateErrors(t *testing.T) {
	t.Cleanup(func() {
		driver.RegisterDriver(config.DriverTypeImpala,
			func(ctx context.Context, options driver.Options) (driver.Driver, error) {
				return impala.NewDriver(ctx, options)
			})
	})

	for _, retained := range []bool{false, true} {
		for _, lateError := range []error{nil, errors.New("late fetch failed")} {
			cursor := &benchmarkCursor{failure: lateError}

			driver.RegisterDriver(config.DriverTypeImpala,
				func(_ context.Context, options driver.Options) (driver.Driver, error) {
					return &benchmarkCursorDriver{Driver: noop.NewDriver(options), cursor: cursor}, nil
				})

			var stream benchmarkStream

			test := bench.Test{Name: "benchmark-cursor", Define: func(d *bench.Def) error {
				work := &workload{metrics: declareQueryMetrics(&d.Metrics, nil)}
				d.Execution.Step("benchmark", func(ctx context.Context, b *bench.Bench) error {
					var session *bench.Session

					if retained {
						var err error

						session, err = b.Session(ctx)
						if err != nil {
							return err
						}
					}

					return work.runBenchmarkStream(ctx, b, session, &stream, []namedQuery{{name: "query_1", sql: "SELECT 1"}})
				})

				return d.Execution.Err()
			}}

			_, err := bench.RunTest(t.Context(), test, bench.RunOptions{
				Drivers: map[string]bench.DriverConfig{"": {Kind: bench.DriverImpala}},
				Metrics: &bench.MetricsConfig{Quiet: true},
			})
			if lateError == nil {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, lateError)
			}

			require.Equal(t, 3, cursor.reads, "retained=%t late_error=%v", retained, lateError)
			require.True(t, cursor.closed)
			require.Equal(t, lateError == nil, stream.Complete)
			require.Len(t, stream.Queries, 1)

			if lateError != nil {
				require.Contains(t, stream.Queries[0].Error, lateError.Error())
			}
		}
	}
}
