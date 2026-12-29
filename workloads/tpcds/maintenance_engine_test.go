package tpcds

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	iceio "github.com/apache/iceberg-go/io"
	"github.com/stretchr/testify/require"

	"github.com/stroppy-io/stroppy/v6/pkg/bench"
	"github.com/stroppy-io/stroppy/v6/pkg/bench/testkit"
	"github.com/stroppy-io/stroppy/v6/pkg/record"
)

func TestImpalaBenchmarkCapacityFailsBeforeSetup(t *testing.T) {
	_, err := bench.RunTest(t.Context(), Test, bench.RunOptions{
		Params: bench.ParamInputs{CLI: map[string]string{"benchmark": "true", "streams": "4"}},
		Drivers: map[string]bench.DriverConfig{"": {
			Kind: bench.DriverImpala, SQL: &bench.SQLConfig{MaxOpenConns: new(int32(2))},
		}},
	})
	require.ErrorIs(t, err, bench.ErrSessionCapacity)
}

func TestEngineStagingStreamsNulls(t *testing.T) {
	var output bytes.Buffer

	rows, err := engineStagingText(t.Context(), strings.NewReader("1||x|\n2|a||\n"), &output)
	require.NoError(t, err)
	require.Equal(t, int64(2), rows)
	require.Equal(t, "1|\\N|x\n2|a|\\N\n", output.String())
}

func TestEngineStagingUsesAWSCredentialChain(t *testing.T) {
	t.Setenv("AWS_ACCESS_KEY_ID", "temporary-key")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "temporary-secret")
	t.Setenv("AWS_SESSION_TOKEN", "temporary-token")
	t.Setenv("AWS_REGION", "region-primary")
	t.Setenv("AWS_DEFAULT_REGION", "region-fallback")
	t.Setenv("STROPPY_S3_ENDPOINT", "http://localhost:19000")

	w := &workload{}
	require.Equal(t, map[string]string{iceio.S3EndpointURL: "http://localhost:19000"}, w.engineStagingProperties())

	w.loadReport = "load.json"
	w.loader.endpoint, w.loader.region = "http://localhost:9000", "selected-region"
	want := map[string]string{iceio.S3EndpointURL: w.loader.endpoint, iceio.S3Region: w.loader.region}
	require.Equal(t, want, w.engineStagingProperties())
	t.Setenv("STROPPY_S3_ENDPOINT", "")
	require.Equal(t, want, w.engineStagingProperties())
}

func TestYDBInterruptedResetInvalidatesContinuation(t *testing.T) {
	source, err := files.ReadFile("schema.ydb.sql")
	require.NoError(t, err)

	work := &workload{
		driver: bench.DriverYDB, schemaSQL: bench.ParseSQL(string(source)),
		benchmark: &benchmarkState{FirstSet: 1},
	}
	drops := work.schemaSQL.Section("drop_schema")
	recorder := &record.Recorder{}
	recorder.Reply(drops[1], record.Response{Err: context.Canceled})

	test := bench.Test{Name: "reset", Define: func(d *bench.Def) error {
		d.Execution.Step("drop_schema", work.drop)

		return d.Execution.Err()
	}}
	_, err = testkit.Record(t.Context(), test, recorder, bench.RunOptions{})
	require.ErrorIs(t, err, context.Canceled)

	var statements []string

	for _, op := range recorder.Operations() {
		if op.SQL != "" {
			statements = append(statements, op.SQL)
		}
	}

	require.Equal(t, []string{"DROP TABLE IF EXISTS stroppy_tpcds_refresh", drops[0], drops[1]}, statements)
}

func TestYDBLoadOnlyInvalidatesBeforeUpsert(t *testing.T) {
	for _, schema := range []string{"", "custom.sql"} {
		work := &workload{driver: bench.DriverYDB, scaleFactor: 0.01, schemaFile: schema}
		recorder := &record.Recorder{}
		recorder.Reply("DROP TABLE IF EXISTS stroppy_tpcds_refresh", record.Response{Err: context.Canceled})

		test := bench.Test{Name: "load-only", Define: func(d *bench.Def) error {
			d.Execution.Step("load_data", work.load)

			return d.Execution.Err()
		}}
		_, err := testkit.Record(t.Context(), test, recorder, bench.RunOptions{})
		require.ErrorIs(t, err, context.Canceled, schema)

		for _, op := range recorder.Operations() {
			require.Empty(t, op.Table)
		}
	}
}

func TestYDBStagingCountPreservesQueryFailure(t *testing.T) {
	work := &workload{driver: bench.DriverYDB}
	recorder := &record.Recorder{}
	recorder.Reply("SELECT COUNT(*) FROM stage", record.Response{Err: io.ErrUnexpectedEOF})

	test := bench.Test{Name: "count", Define: func(d *bench.Def) error {
		d.Execution.Step("count", func(ctx context.Context, b *bench.Bench) error {
			return work.waitEngineRows(ctx, b, "stage", 1)
		})

		return d.Execution.Err()
	}}

	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()

	_, err := testkit.Record(ctx, test, recorder, bench.RunOptions{})
	require.ErrorIs(t, err, io.ErrUnexpectedEOF)
}

func TestYDBStagingUsesNativeConversion(t *testing.T) {
	recorder := &record.Recorder{}
	test := bench.Test{Name: "stage", Define: func(d *bench.Def) error {
		d.Drivers.Declare("default", bench.DriverConfig{DefaultInsertMethod: bench.InsertPlainQuery})
		d.Execution.Step("stage", func(ctx context.Context, b *bench.Bench) error {
			const ddl = "CREATE TABLE stage (\nrow_id Int64 NOT NULL,\nqty Int64,\nPRIMARY KEY (row_id)\n)"

			_, err := loadYDBStaging(ctx, b, "stage", ddl, bufio.NewScanner(strings.NewReader("42|\n")))

			return err
		})

		return d.Execution.Err()
	}}
	_, err := testkit.Record(t.Context(), test, recorder, bench.RunOptions{})
	require.NoError(t, err)

	for _, op := range recorder.Operations() {
		if op.Table == "stage" {
			require.Equal(t, "native", op.Method)

			return
		}
	}

	t.Fatal("missing staging insert")
}

func TestYDBContinuationNeedsMatchingCompletedLoad(t *testing.T) {
	work := &workload{driver: bench.DriverYDB, scaleFactor: 1, benchmark: &benchmarkState{FirstSet: 1}}
	recorder := &record.Recorder{}
	test := bench.Test{Name: "resume", Define: func(d *bench.Def) error {
		d.Execution.Step("prepare", work.initializeMaintenance)

		return d.Execution.Err()
	}}
	_, err := testkit.Record(t.Context(), test, recorder, bench.RunOptions{})
	require.ErrorIs(t, err, errMaintenanceState)

	for _, op := range recorder.Operations() {
		if op.SQL != "" {
			require.Equal(t, engineMaintenanceReadState+" AND is_column=false", op.SQL)
		}
	}
}

func TestEngineMaintenanceKeepsExistingMarker(t *testing.T) {
	recorder := &record.Recorder{}
	recorder.Reply(engineMaintenanceReadState, record.Response{Rows: [][]any{{"1", int64(2), int64(0)}}})

	work := &workload{driver: bench.DriverTrino, scaleFactor: 1, benchmark: &benchmarkState{FirstSet: 1}}
	test := bench.Test{Name: "marker", Define: func(d *bench.Def) error {
		d.Execution.Step("prepare", work.initializeEngineMaintenance)

		return d.Execution.Err()
	}}
	_, err := testkit.Record(t.Context(), test, recorder, bench.RunOptions{})
	require.ErrorIs(t, err, errMaintenanceState)

	for _, operation := range recorder.Operations() {
		require.NotContains(t, operation.SQL, "DROP TABLE")
	}
}

func TestEngineClaimRejectsAnotherOwner(t *testing.T) {
	recorder := &record.Recorder{}
	recorder.Reply(engineMaintenanceReadState, record.Response{Rows: [][]any{{"1", int64(5), int64(0)}}})
	recorder.Reply(engineMaintenanceReadState, record.Response{Rows: [][]any{{"1", int64(5), int64(123)}}})

	work := &workload{driver: bench.DriverTrino, scaleFactor: 1}
	test := bench.Test{Name: "claim", Define: func(d *bench.Def) error {
		d.Execution.Step("claim", func(ctx context.Context, b *bench.Bench) error {
			return work.claimMaintenanceEngine(ctx, b, 5)
		})

		return d.Execution.Err()
	}}
	_, err := testkit.Record(t.Context(), test, recorder, bench.RunOptions{})
	require.ErrorIs(t, err, errMaintenanceState)

	claimed := false

	for _, operation := range recorder.Operations() {
		if strings.HasPrefix(operation.SQL, "UPDATE stroppy_tpcds_refresh") {
			require.Contains(t, operation.SQL, "WHERE id=1 AND next_set=5 AND active_set=0")

			claimed = true
		}
	}

	require.True(t, claimed)
	require.Zero(t, work.maintenanceClaim)
}

func TestEngineFailedDeleteReportsCommittedRows(t *testing.T) {
	directory := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(directory, "1"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(directory, "1", "delete.dat"),
		[]byte("2002-07-18|2002-07-25|\n"), 0o600))
	work := &workload{
		driver:    bench.DriverTrino,
		benchmark: &benchmarkState{directory: directory, NextSet: 2},
	}
	statements, err := work.engineDeleteStatements("store_sales", []string{"2002-07-18", "2002-07-25"})
	require.NoError(t, err)

	recorder := &record.Recorder{}
	for i, statement := range statements {
		recorder.Reply(statement.countSQL, record.Response{Rows: [][]any{{int64(i + 7)}}})
	}

	failure := errors.New("sales delete failed")
	recorder.Reply(statements[1].deleteSQL, record.Response{Err: failure})

	test := bench.Test{Name: "partial-delete", Define: func(d *bench.Def) error {
		d.Execution.Step("maintenance", func(ctx context.Context, b *bench.Bench) error {
			return work.runMaintenanceFunctionEngine(ctx, b, 1, maintenanceFunction{name: "DF_SS", table: "store_sales"})
		})

		return d.Execution.Err()
	}}
	_, err = testkit.Record(t.Context(), test, recorder, bench.RunOptions{})
	require.ErrorIs(t, err, failure)
	require.Len(t, work.benchmark.Attempts, 1)
	require.Equal(t, int64(7), work.benchmark.Attempts[0].Rows)
	require.Equal(t, "failed", work.benchmark.Attempts[0].Status)
	require.True(t, work.benchmark.Attempts[0].CommitOutcomeUnknown)
	require.Zero(t, work.benchmark.NextSet)
}

func TestScoredTrinoCountsTransformedReturns(t *testing.T) {
	const query = "SELECT id FROM staged_returns WHERE valid"

	for _, selected := range []int64{0, 11} {
		recorder := &record.Recorder{}
		recorder.Reply("SELECT COUNT(*) FROM ("+query+") affected", record.Response{Rows: [][]any{{selected}}})

		w := &workload{driver: bench.DriverTrino, loadReport: "load.json"}

		var committed int64

		test := bench.Test{Name: "filtered-returns", Define: func(d *bench.Def) error {
			d.Execution.Step("insert", func(ctx context.Context, b *bench.Bench) error {
				var err error

				committed, err = w.insertStagedChunk(ctx, b, "catalog_returns", query, 26)

				return err
			})

			return d.Execution.Err()
		}}
		_, err := testkit.Record(t.Context(), test, recorder, bench.RunOptions{})
		require.NoError(t, err)
		require.Equal(t, selected, committed)
		require.Len(t, recorder.Operations(), 2)
		require.Equal(t, "INSERT INTO catalog_returns "+query, recorder.Operations()[1].SQL)
	}
}

func TestEngineScannerContinuesAcrossChunks(t *testing.T) {
	recorder := &record.Recorder{}
	test := bench.Test{Name: "chunks", Define: func(d *bench.Def) error {
		d.Execution.Step("load", func(ctx context.Context, b *bench.Bench) error {
			work := &workload{driver: bench.DriverTrino}

			scanner := bufio.NewScanner(strings.NewReader("1|\n2|\n3|\n4|\n5|\n"))
			for i, want := range []int64{2, 2, 1, 0} {
				count, err := work.loadMaintenanceEngineScanner(ctx, b, fmt.Sprintf("chunk_%d", i),
					"CREATE TABLE s (id BIGINT)", scanner, 2)
				if err != nil {
					return err
				}

				require.Equal(t, want, count)
			}

			return nil
		})

		return d.Execution.Err()
	}}
	_, err := testkit.Record(t.Context(), test, recorder, bench.RunOptions{})
	require.NoError(t, err)

	var sql []string

	for _, operation := range recorder.Operations() {
		if operation.SQL != "" {
			sql = append(sql, operation.SQL)
		}
	}

	require.Equal(t, []string{
		"INSERT INTO chunk_0 VALUES (1), (2)",
		"INSERT INTO chunk_1 VALUES (3), (4)", "INSERT INTO chunk_2 VALUES (5)",
	}, sql)
}

func TestEngineStagingCleanupSurvivesCancellation(t *testing.T) {
	recorder := &record.Recorder{}
	original := errors.New("maintenance failed")
	test := bench.Test{Name: "cleanup", Define: func(d *bench.Def) error {
		d.Execution.Step("maintenance", func(ctx context.Context, b *bench.Bench) error {
			canceled, cancel := context.WithCancel(ctx)
			cancel()

			return errors.Join(original, cleanupEngineStaging(canceled, b, []string{"this_run_stage"}, nil, nil))
		})

		return d.Execution.Err()
	}}
	_, err := testkit.Record(t.Context(), test, recorder, bench.RunOptions{})
	require.ErrorIs(t, err, original)

	var drops int

	for _, operation := range recorder.Operations() {
		if operation.SQL == "DROP TABLE IF EXISTS this_run_stage" {
			drops++

			require.Empty(t, operation.Error)
		}
	}

	require.Equal(t, 1, drops)
}

func TestObjectStoreBenchmarkWithholdsUnmeasuredLoadScore(t *testing.T) {
	for _, driver := range []bench.DriverTypeName{bench.DriverTrino, bench.DriverImpala} {
		work, snapshot := benchmarkReportFixture()
		work.driver = driver
		contribution, err := work.benchmarkContribution(snapshot)
		require.NoError(t, err)

		value := contribution.Data.(benchmarkState)
		require.False(t, value.SequenceValid)
		require.Nil(t, value.Score)
		require.Zero(t, value.TLD)
		require.Contains(t, value.Reason, "no measured initial load")
		require.Contains(t, value.Reason, "Incomplete, failed or partial sequence")
	}
}
