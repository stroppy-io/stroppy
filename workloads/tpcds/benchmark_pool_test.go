package tpcds

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/stroppy-io/stroppy/v6/pkg/bench"
	"github.com/stroppy-io/stroppy/v6/pkg/config"
	"github.com/stroppy-io/stroppy/v6/pkg/driver"
	"github.com/stroppy-io/stroppy/v6/pkg/driver/noop"
	"github.com/stroppy-io/stroppy/v6/pkg/driver/trino"
)

type pooledTrinoDriver struct {
	driver.Driver
}

func (*pooledTrinoDriver) SessionCapacity() int { return 1 }

func (*pooledTrinoDriver) OpenSession(context.Context) (driver.Session, error) {
	return nil, errors.New("retained session must not open")
}

func (*pooledTrinoDriver) RunQuery(context.Context, string, map[string]any) (*driver.QueryResult, error) {
	return &driver.QueryResult{Rows: pooledRows{}}, nil
}

type pooledRows struct{}

func (pooledRows) Columns() []string   { return nil }
func (pooledRows) Next() bool          { return false }
func (pooledRows) Values() []any       { return nil }
func (pooledRows) ReadAll(int) [][]any { return nil }
func (pooledRows) Err() error          { return nil }
func (pooledRows) Close() error        { return nil }

func TestBenchmarkTrinoUsesPooledQueriesWithoutSessionCapacity(t *testing.T) {
	t.Cleanup(func() {
		driver.RegisterDriver(config.DriverTypeTrino,
			func(ctx context.Context, options driver.Options) (driver.Driver, error) {
				return trino.NewDriver(ctx, options)
			})
	})

	driver.RegisterDriver(config.DriverTypeTrino,
		func(_ context.Context, options driver.Options) (driver.Driver, error) {
			return &pooledTrinoDriver{Driver: noop.NewDriver(options)}, nil
		})

	const workers = 2

	test := bench.Test{Name: "benchmark-trino-pooled", Define: func(d *bench.Def) error {
		work := &workload{
			driver: bench.DriverTrino, scaleFactor: 0.01, seed: 19620718, streams: workers,
			metrics: declareQueryMetrics(&d.Metrics, nil),
		}

		phase := &benchmarkPhase{Name: "throughput", Streams: make([]benchmarkStream, workers)}
		for index := range phase.Streams {
			phase.Streams[index].ID = index + 1
		}

		d.Execution.WorkerStep("throughput",
			work.benchmarkInitializer(phase, func(action bench.Action) bench.Action { return action }),
			bench.OncePerWorker(workers))

		return d.Execution.Err()
	}}

	_, err := bench.RunTest(t.Context(), test, bench.RunOptions{
		Drivers: map[string]bench.DriverConfig{"": {Kind: bench.DriverTrino}},
		Metrics: &bench.MetricsConfig{Quiet: true},
	})
	require.NoError(t, err)
}
