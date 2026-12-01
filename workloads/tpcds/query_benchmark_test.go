package tpcds

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestQueryBenchmarkReportComputesWindowsAndStats(t *testing.T) {
	base := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)
	run := func(
		stream, repetition int, start time.Time, duration time.Duration, durations ...time.Duration,
	) queryPerfRun {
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
					run(0, 0, base, 10*time.Second, 100*time.Millisecond, 200*time.Millisecond),
					run(0, 1, base.Add(10*time.Second), 10*time.Second, 300*time.Millisecond, 400*time.Millisecond),
				},
			},
			{
				name: "throughput", status: "completed", streams: 2,
				runs: []queryPerfRun{
					run(1, 0, base, 5*time.Second, 50*time.Millisecond, 150*time.Millisecond),
					run(2, 0, base, 5*time.Second, 50*time.Millisecond, 150*time.Millisecond),
					run(1, 1, base.Add(5*time.Second), 5*time.Second, 20*time.Millisecond, 30*time.Millisecond),
					run(2, 1, base.Add(5*time.Second), 5*time.Second, 40*time.Millisecond, 60*time.Millisecond),
				},
			},
		},
	}

	report := buildQueryBenchmarkReport(state)
	require.Equal(t, "read_only_query", report.Mode)
	require.Len(t, report.Phases, 2)

	power := report.Phases[0]
	require.InEpsilon(t, 20.0, power.Seconds, 1e-9)
	require.Equal(t, 4, power.Statements)
	require.InEpsilon(t, 0.2, power.StatementsPerSecond, 1e-9)

	throughput := report.Phases[1]
	require.InEpsilon(t, 10.0, throughput.Seconds, 1e-9)
	require.InEpsilon(t, 8.0/10.0, throughput.StatementsPerSecond, 1e-9)
	require.True(t, throughput.Complete)

	require.Len(t, report.Queries, 1)
	query := report.Queries[0]
	require.Equal(t, 12, query.Runs)
	require.InEpsilon(t, 100.0, query.MedianMS, 1e-9)
	require.InEpsilon(t, 400.0, query.P95MS, 1e-9)
	require.InEpsilon(t, 400.0, query.MaxMS, 1e-9)
}

func TestQueryBenchmarkPhaseIncompleteWhenRepetitionMissing(t *testing.T) {
	base := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)
	state := &queryPerfState{
		Streams: 1, Repetitions: 2,
		phases: []*queryPerfPhase{{
			name: "power", streams: 1,
			runs: []queryPerfRun{{stream: 0, repetition: 0, started: base, finished: base.Add(time.Second), complete: true}},
		}},
	}

	report := buildQueryBenchmarkReport(state)
	require.False(t, report.Phases[0].Complete)
}

func TestQueryBenchmarkLatencySkipsFailedStatements(t *testing.T) {
	base := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)
	state := &queryPerfState{
		Streams: 1, Repetitions: 1,
		phases: []*queryPerfPhase{{
			name: "power", streams: 1,
			runs: []queryPerfRun{{
				stream: 0, repetition: 0, started: base, finished: base.Add(time.Second), complete: true,
				queries: []benchmarkQuery{
					{Name: "query_1", Seconds: 0.100},
					{Name: "query_1", Seconds: 0.001, Error: "boom"},
				},
			}},
		}},
	}

	report := buildQueryBenchmarkReport(state)
	require.Len(t, report.Queries, 1)
	require.Equal(t, 1, report.Queries[0].Runs)
	require.InEpsilon(t, 100.0, report.Queries[0].MedianMS, 1e-9)
}

func TestS3StatsDeltaSubtractsSnapshots(t *testing.T) {
	before := &s3StatsSnapshot{
		Requests: 10, BytesIn: 100, BytesOut: 200, Errors: 1, LatencySumMS: 1000,
		StatusCounts: map[string]uint64{"200": 10, "503": 1},
	}
	after := &s3StatsSnapshot{
		Requests: 16, BytesIn: 160, BytesOut: 260, Errors: 3, LatencySumMS: 2500,
		StatusCounts: map[string]uint64{"200": 15, "503": 3},
	}

	delta := s3StatsDelta(before, after)
	require.NotNil(t, delta)
	require.Equal(t, uint64(6), delta.Requests)
	require.Equal(t, uint64(60), delta.BytesIn)
	require.Equal(t, uint64(60), delta.BytesOut)
	require.Equal(t, uint64(2), delta.Errors)
	require.InEpsilon(t, 250.0, delta.LatencyMSAvg, 1e-9)
	require.Equal(t, uint64(5), delta.StatusCounts["200"])
	require.Equal(t, uint64(2), delta.StatusCounts["503"])

	if s3StatsDelta(after, before) != nil {
		t.Fatal("decreasing counters must not produce a phase delta")
	}
}
