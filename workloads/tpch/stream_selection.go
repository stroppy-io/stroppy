package tpch

import (
	"errors"
	"fmt"

	"github.com/stroppy-io/stroppy/v6/pkg/bench"
)

const lastExecutableRefreshSet int64 = 999

var (
	errRefreshSetFlag = errors.New("refresh-set requires refresh-functions")
	errRefreshRange   = errors.New("refresh power requires query-stream 0; refresh execution supports sets 1..999")
	errStreamPolicy   = errors.New("TPC-H streams require one pass per stream using shared-iterations")
	errStreamCount    = errors.New("query-stream selects one stream and cannot be combined with streams greater than 1")
	errStreamSeed     = errors.New("query-seed plus stream ID must be less than 2147483647")
	errStreamQuery    = errors.New("TPC-H generated stream needs all 22 query bodies")
	errStreamDriver   = errors.New("TPC-H generated streams require retained sessions: " +
		"use postgres, crdb, yugabyte, mysql, tidb, ydb, picodata, recording, trino or impala")
)

type streamSelection struct {
	enabled            bool
	count              int
	id                 int
	seed               int64
	single             bool
	refresh            bool
	refreshSet         int64
	refreshSetExplicit bool
	seedExplicit       bool
	countExplicit      bool
	mode               string
}

func selectStreams(d *bench.Def) (streamSelection, bench.RunSettings, error) {
	mode, _ := d.Param.String("mode", "legacy", "Execution mode; legacy preserves existing flags.",
		bench.OneOf("legacy", "full", "power", "power-query-only", "throughput", "throughput-query-only", "qualification"))
	count, countInfo := d.Param.Int("streams", 1,
		"Query streams, each executed once on its own session.", bench.Min(1))
	id, streamInfo := d.Param.Int("query-stream", 0,
		"One generated stream; 0 uses the Appendix A power order.", bench.Min(0))
	seed, seedInfo := d.Param.Int64("query-seed", 19620718,
		"Base query seed; stream s uses seed+s.", bench.Min(int64(1)), bench.Max(querySeedModulus-1))
	refresh, refreshInfo := d.Param.Bool("refresh-functions", false,
		"Execute RF1/RF2 with the selected power or throughput query streams.")

	refreshSet, refreshSetInfo := d.Param.Int64("refresh-set", 1,
		"First DBGEN refresh-set number; continue with the prior report's next set.",
		bench.Min(int64(1)), bench.Max(lastExecutableRefreshSet))
	if mode == "legacy" && refreshSetInfo.Explicit() && !refresh {
		return streamSelection{}, bench.RunSettings{}, errRefreshSetFlag
	}

	selection := streamSelection{
		enabled: countInfo.Explicit() || streamInfo.Explicit() || seedInfo.Explicit() || refresh,
		count:   count, id: id, seed: seed, single: streamInfo.Explicit(),
		refresh: refresh, refreshSet: refreshSet, refreshSetExplicit: refreshSetInfo.Explicit(),
		seedExplicit: seedInfo.Explicit(), countExplicit: countInfo.Explicit(), mode: mode,
	}
	if refresh && count == 1 && !streamInfo.Explicit() {
		selection.single = true
	}

	defaults := bench.RunDefaults{}
	if selection.enabled {
		defaults.Workers = count
		defaults.Iterations = int64(count)
	}

	settings := bench.RunParameters(&d.Param, defaults)

	if mode != "legacy" {
		if refreshInfo.Explicit() || streamInfo.Explicit() {
			return selection, settings, errBenchmarkMode
		}

		expectedWorkers, expectedIterations := max(1, defaults.Workers), max(int64(1), defaults.Iterations)
		if settings.Executor != "shared-iterations" || settings.Workers != expectedWorkers ||
			settings.Iterations != expectedIterations {
			return selection, settings, errBenchmarkMode
		}

		return selection, settings, nil
	}

	return selection, settings, selection.validate(settings)
}

func (s streamSelection) validate(settings bench.RunSettings) error {
	if !s.enabled {
		return nil
	}

	if settings.Executor != "shared-iterations" || settings.Workers != s.count || settings.Iterations != int64(s.count) {
		return fmt.Errorf("%w: vus=%d, iterations=%d", errStreamPolicy, s.count, s.count)
	}

	if s.single && s.count != 1 {
		return errStreamCount
	}

	if s.refresh && ((s.count == 1 && s.id != 0) || s.refreshSet < 1 ||
		s.refreshSet > lastExecutableRefreshSet-int64(s.count)+1) {
		return errRefreshRange
	}

	last := s.count
	if s.single {
		last = s.id
	}

	if int64(last) >= querySeedModulus-s.seed {
		return errStreamSeed
	}

	return nil
}

func streamDriverSupported(kind bench.DriverTypeName) bool {
	switch kind {
	case bench.DriverPostgres, bench.DriverCRDB, bench.DriverYugabyte,
		bench.DriverMySQL, bench.DriverTiDB, bench.DriverYDB, bench.DriverPicodata,
		bench.DriverRecording, bench.DriverTrino, bench.DriverImpala:
		return true
	default:
		return false
	}
}

func refreshDriverSupported(kind bench.DriverTypeName) bool {
	switch kind {
	case bench.DriverPostgres, bench.DriverCRDB, bench.DriverYugabyte,
		bench.DriverMySQL, bench.DriverTiDB, bench.DriverYDB, bench.DriverPicodata,
		bench.DriverRecording:
		return true
	default:
		return false
	}
}

// refreshAtomic reports whether RF1/RF2 writes can be committed as one
// transaction. Picodata accepts BEGIN/COMMIT over pgproto but ROLLBACK does not
// undo writes (verified on 26.2.1 and master 27.1.0), so its refresh path runs
// statements non-atomically and documents the tradeoff.
func refreshAtomic(kind bench.DriverTypeName) bool {
	switch kind {
	case bench.DriverPostgres, bench.DriverCRDB, bench.DriverYugabyte,
		bench.DriverMySQL, bench.DriverTiDB, bench.DriverYDB, bench.DriverRecording:
		return true
	default:
		return false
	}
}

func (w *workload) prepareStreams(s streamSelection) error {
	if !s.enabled {
		return nil
	}

	if !streamDriverSupported(w.driverType) {
		return errStreamDriver
	}

	for _, name := range queryNames {
		if _, ok := w.sql.Lookup(name, "body"); !ok {
			return fmt.Errorf("%w: missing %s/body", errStreamQuery, name)
		}
	}

	w.streams = make([]queryStream, s.count)
	for i := range w.streams {
		id := i + 1
		if s.single {
			id = s.id
		}

		params, err := streamParams(w.scaleFactor, s.seed+int64(id))
		if err != nil {
			return err
		}

		w.streams[i] = queryStream{
			ID: id, Seed: s.seed + int64(id), Order: streamOrders[id%len(streamOrders)],
			Parameters: w.prepareParams(params),
		}
	}

	return nil
}
