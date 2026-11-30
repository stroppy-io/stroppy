package tpcds

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestQueryBenchmarkReportComputesWindowsAndStats(t *testing.T) {
	base := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)
	run := func(phase string, stream, repetition int, start time.Time, duration time.Duration, durations ...time.Duration) queryPerfRun {
		queries := make([]benchmarkQuery, len(durations))
		for i, queryDuration := range durations {
			queries[i] = benchmarkQuery{Name: "query_1", Seconds: queryDuration.Seconds()}
		}

		return queryPerfRun{
			stream: stream, repetition: repetition, started: start, finished: start.Add(duration),
			queries: queries, complete: true,
		}
	}

	state := &queryPerfState{
		ScaleFactor: 1, Streams: 2, Repetitions: 2, CacheState: "warm", Engine: "trino", DatasetID: "ds",
		phases: []*queryPerfPhase{
			{
				name: "power", status: "completed", streams: 1,
				runs: []queryPerfRun{
					run("power", 0, 0, base, 10*time.Second, 100*time.Millisecond, 200*time.Millisecond),
					run("power", 0, 1, base.Add(10*time.Second), 10*time.Second, 300*time.Millisecond, 400*time.Millisecond),
				},
			},
			{
				name: "throughput", status: "completed", streams: 2,
				runs: []queryPerfRun{
					run("throughput", 1, 0, base, 5*time.Second, 50*time.Millisecond, 150*time.Millisecond),
					run("throughput", 2, 0, base, 5*time.Second, 50*time.Millisecond, 150*time.Millisecond),
					run("throughput", 1, 1, base.Add(5*time.Second), 5*time.Second, 20*time.Millisecond, 30*time.Millisecond),
					run("throughput", 2, 1, base.Add(5*time.Second), 5*time.Second, 40*time.Millisecond, 60*time.Millisecond),
				},
			},
		},
	}

	report := buildQueryBenchmarkReport(state)
	require.Equal(t, "read_only_query", report.Mode)
	require.Len(t, report.Phases, 2)

	power := report.Phases[0]
	require.Equal(t, 10.0, power.Seconds)
	require.Equal(t, 4, power.Statements)
	require.InEpsilon(t, 0.2, power.StatementsPerSecond, 1e-9)

	throughput := report.Phases[1]
	require.Equal(t, 5.0, throughput.Seconds)
	require.InEpsilon(t, 8.0/10.0, throughput.StatementsPerSecond, 1e-9)
	require.True(t, throughput.Complete)

	require.Len(t, report.Queries, 1)
	query := report.Queries[0]
	require.Equal(t, 12, query.Runs)
	require.Equal(t, 100.0, query.MedianMS)
	require.Equal(t, 400.0, query.P95MS)
	require.Equal(t, 400.0, query.MaxMS)
}
