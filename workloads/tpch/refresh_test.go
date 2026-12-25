package tpch

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/stroppy-io/stroppy/v6/pkg/bench"
	"github.com/stroppy-io/stroppy/v6/pkg/bench/testkit"
	"github.com/stroppy-io/stroppy/v6/pkg/record"
	"github.com/stroppy-io/stroppy/v6/pkg/report"
	"github.com/stroppy-io/stroppy/v6/workloads/tpch/dbgen"
	"github.com/stroppy-io/stroppy/v6/workloads/tpch/tpchgen"
)

func TestRefreshSelection(t *testing.T) {
	catalog, err := bench.NewCatalog(Test)
	if err != nil {
		t.Fatal(err)
	}

	for _, test := range []struct {
		params map[string]string
		valid  bool
	}{
		{map[string]string{"refresh-functions": "true"}, true},
		{map[string]string{"refresh-functions": "true", "streams": "2"}, true},
		{map[string]string{"refresh-functions": "true", "query-stream": "0"}, true},
		{map[string]string{"refresh-functions": "true", "query-stream": "1"}, false},
		{map[string]string{"refresh-functions": "true", "streams": "2", "refresh-set": "4000"}, false},
		{map[string]string{"refresh-functions": "true", "executor": "constant-vus"}, false},
		{map[string]string{"refresh-set": "1"}, false},
		{map[string]string{"refresh-functions": "true", "pg-unlogged": "true"}, false},
	} {
		_, err := catalog.ResolveRun(Test.Name, bench.RunOptions{
			Params:  bench.ParamInputs{CLI: test.params},
			Drivers: map[string]bench.DriverConfig{"default": {Kind: bench.DriverPostgres}},
		})
		if (err == nil) != test.valid {
			t.Fatalf("params=%v error=%v valid=%t", test.params, err, test.valid)
		}
	}

	_, err = catalog.ResolveRun(Test.Name, bench.RunOptions{
		Params: bench.ParamInputs{CLI: map[string]string{"refresh-functions": "true"}},
		Steps:  []string{"workload"}, Drivers: map[string]bench.DriverConfig{"default": {Kind: bench.DriverPostgres}},
	})
	if !errors.Is(err, errRefreshExisting) {
		t.Fatalf("existing data error=%v", err)
	}

	for _, test := range []struct {
		set, streams string
		valid        bool
	}{
		{"998", "2", true}, {"999", "1", true}, {"999", "2", false}, {"1000", "1", false},
	} {
		_, err := catalog.ResolveRun(Test.Name, bench.RunOptions{
			Params: bench.ParamInputs{CLI: map[string]string{
				"refresh-functions": "true", "refresh-set": test.set, "streams": test.streams,
			}},
			Steps:   []string{"workload"},
			Drivers: map[string]bench.DriverConfig{"default": {Kind: bench.DriverPostgres}},
		})
		if (err == nil) != test.valid {
			t.Fatalf("refresh-set=%s streams=%s valid=%t error=%v", test.set, test.streams, test.valid, err)
		}
	}
}

func TestRefreshWindowIncludesLastActivity(t *testing.T) {
	start := time.Now()
	for _, refreshLast := range []bool{false, true} {
		queryEnd, refreshEnd := start.Add(5*time.Second), start.Add(3*time.Second)
		if refreshLast {
			queryEnd, refreshEnd = refreshEnd, queryEnd
		}

		w := &workload{
			streams: []queryStream{{Complete: true, Succeeded: 22, started: start.Add(time.Second), finished: queryEnd}},
			refresh: &refreshState{Pairs: 1, NextSet: 2, Attempts: []refreshAttempt{
				{Function: "rf1", Status: "completed", started: start, finished: start.Add(time.Second)},
				{Function: "rf2", Status: "completed", started: start.Add(2 * time.Second), finished: refreshEnd},
			}},
		}

		contribution, err := w.streamContribution(bench.ReportContext{Status: report.StatusCompleted})
		if err != nil {
			t.Fatal(err)
		}

		value := contribution.Data.(streamReport)
		if value.MeasurementSeconds != 5 || value.QueriesPerHour == nil || value.TPCCompliant {
			t.Fatalf("window=%+v", value)
		}

		w.refresh.Attempts[1].Status = "failed"

		contribution, err = w.streamContribution(bench.ReportContext{Status: report.StatusCompleted})
		if err != nil {
			t.Fatal(err)
		}

		if contribution.Data.(streamReport).QueriesPerHour != nil {
			t.Fatal("failed refresh has rate")
		}

		contribution, err = w.refreshContribution(bench.ReportContext{Status: report.StatusCompleted})
		if err != nil {
			t.Fatal(err)
		}

		if contribution.Data.(refreshState).NextSet != 0 {
			t.Fatal("failed dataset advertised safe continuation")
		}
	}
}

func TestRefreshInsertFailureRollsBack(t *testing.T) {
	success := &record.Recorder{}
	if _, err := recordRefreshInsert(t, success); err != nil {
		t.Fatal(err)
	}

	var lineSQL string

	for _, operation := range success.Operations() {
		if strings.HasPrefix(operation.SQL, "INSERT INTO lineitem ") {
			lineSQL = operation.SQL

			break
		}
	}

	if lineSQL == "" {
		t.Fatal("refresh did not insert lineitems")
	}

	backend := errors.New("line insert failed")
	recorder := &record.Recorder{}
	recorder.Reply(lineSQL, record.Response{Err: backend})

	attempt, err := recordRefreshInsert(t, recorder)
	if !errors.Is(err, backend) {
		t.Fatalf("error=%v", err)
	}

	commit, rollback := 0, 0

	for _, operation := range recorder.Operations() {
		if operation.Kind == "commit" {
			commit++
		}

		if operation.Kind == "rollback" {
			rollback++
		}
	}

	if commit != 0 || rollback != 1 || attempt.Orders != 0 || attempt.Lineitems != 0 {
		t.Fatalf("commit=%d rollback=%d attempt=%+v", commit, rollback, attempt)
	}
}

func recordRefreshInsert(t *testing.T, recorder *record.Recorder) (*refreshAttempt, error) {
	t.Helper()

	attempt := &refreshAttempt{Set: 1}
	test := bench.Test{Name: "refresh-rollback", Define: func(d *bench.Def) error {
		d.Execution.WorkerStep("workload", func(ctx context.Context, b *bench.Bench) (bench.Action, error) {
			session, err := b.Session(ctx)
			if err != nil {
				return nil, err
			}

			return func(ctx context.Context, _ *bench.Bench) error {
				generator, err := tpchgen.NewRefreshGenerator(0.01, 1)
				if err != nil {
					return bench.Fatal(err)
				}

				return bench.Fatal(insertRefresh(ctx, session, generator, attempt, bench.DriverRecording))
			}, nil
		}, bench.OncePerWorker(1))

		return d.Execution.Err()
	}}
	_, err := testkit.Record(t.Context(), test, recorder, bench.RunOptions{})

	return attempt, err
}

func TestRefreshExecutionRange(t *testing.T) {
	settings := bench.RunSettings{Executor: "shared-iterations", Workers: 2, Iterations: 2}

	selection := streamSelection{enabled: true, refresh: true, count: 2, seed: 42, refreshSet: 998}
	if err := selection.validate(settings); err != nil {
		t.Fatal(err)
	}

	selection.refreshSet = 999
	if !errors.Is(selection.validate(settings), errRefreshRange) {
		t.Fatal("throughput range crossed unsupported sparse-key boundary")
	}

	if nextRefreshSet(998) != 999 || nextRefreshSet(999) != 0 {
		t.Fatal("exhausted refresh range advertised unsupported continuation")
	}

	w := &workload{}
	if !errors.Is(w.runRefresh(t.Context(), nil, 1000, "rf1"), errRefreshRange) {
		t.Fatal("unsupported set reached database writes")
	}
}

func TestRefreshRowsConvertDatesForYDB(t *testing.T) {
	t.Parallel()

	order := &dbgen.Order{
		OKey: 1, CustKey: 2, Status: "F", TotalPrice: 12345, Date: "1995-03-04",
		OrderPriority: "1-URGENT", Clerk: "Clerk#000000001", ShipPriority: 0, Comment: "order",
		Lines: []dbgen.LineItem{{
			OKey: 1, PartKey: 2, SuppKey: 3, LCnt: 1, Quantity: 5, EPrice: 100, Discount: 2, Tax: 1,
			RFlag: "R", LStatus: "O", CDate: "1995-03-05", SDate: "1995-03-06", RDate: "1995-03-07",
			ShipInstruct: "DELIVER IN PERSON", ShipMode: "AIR", Comment: "line",
		}},
	}

	row, lines, err := refreshRows(order, bench.DriverYDB)
	if err != nil {
		t.Fatal(err)
	}

	orderDate, ok := row[4].(time.Time)
	if !ok || orderDate.Format("2006-01-02") != "1995-03-04" {
		t.Fatalf("order date = %#v (%T)", row[4], row[4])
	}

	for index, want := range []string{"1995-03-06", "1995-03-05", "1995-03-07"} {
		value, isTime := lines[0][10+index].(time.Time)
		if !isTime || value.Format("2006-01-02") != want {
			t.Fatalf("line date %d = %#v (%T), want %s", index, lines[0][10+index], lines[0][10+index], want)
		}
	}

	row, lines, err = refreshRows(order, bench.DriverPostgres)
	if err != nil {
		t.Fatal(err)
	}

	if row[4] != "1995-03-04" || lines[0][10] != "1995-03-06" {
		t.Fatalf("postgres dates changed: order=%#v line=%#v", row[4], lines[0][10])
	}

	order.Date = "not-a-date"
	if _, _, err := refreshRows(order, bench.DriverYDB); err == nil {
		t.Fatal("invalid YDB date was accepted")
	}
}

type recordingRefreshExecutor struct {
	statements []refreshStatement
}

type refreshStatement struct {
	sql  string
	args map[string]any
}

func (e *recordingRefreshExecutor) Exec(_ context.Context, sql string, args map[string]any) error {
	e.statements = append(e.statements, refreshStatement{sql: sql, args: args})

	return nil
}

func (*recordingRefreshExecutor) RawRow(context.Context, string, map[string]any) ([]any, error) {
	return nil, nil
}

func TestYDBRefreshRowsChunkUnderQueryTextBudget(t *testing.T) {
	rows := make([][]any, 100)
	for i := range rows {
		rows[i] = make([]any, len(refreshLineColumns))
		for j := range rows[i] {
			rows[i][j] = int64(i*len(refreshLineColumns) + j)
		}
	}

	exec := &recordingRefreshExecutor{}
	require.NoError(t, insertRefreshRowsForDriver(
		t.Context(), exec, "lineitem", refreshLineColumns, rows, bench.DriverYDB,
	))
	require.Greater(t, len(exec.statements), 1)

	total := 0

	for _, statement := range exec.statements {
		require.LessOrEqual(t, len(statement.args), ydbRefreshParamBudget)
		require.Less(t, len(statement.sql)+len(statement.args)*30, 10*1024)
		total += len(statement.args)
	}

	require.Equal(t, len(rows)*len(refreshLineColumns), total)

	exec = &recordingRefreshExecutor{}
	require.NoError(t, insertRefreshRowsForDriver(
		t.Context(), exec, "lineitem", refreshLineColumns, rows, bench.DriverPicodata,
	))
	require.Len(t, exec.statements, 1)
	require.Len(t, exec.statements[0].args, len(rows)*len(refreshLineColumns))
}

func TestRefreshAtomicDriverSelection(t *testing.T) {
	t.Parallel()

	if refreshAtomic(bench.DriverPicodata) {
		t.Fatal("Picodata refresh cannot be atomic")
	}

	for _, driver := range []bench.DriverTypeName{
		bench.DriverPostgres, bench.DriverCRDB, bench.DriverYugabyte,
		bench.DriverMySQL, bench.DriverTiDB, bench.DriverYDB, bench.DriverRecording,
	} {
		if !refreshAtomic(driver) {
			t.Errorf("driver %s refresh should use transactions", driver)
		}
	}
}

func TestPowerBarrierCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	test := bench.Test{Name: "power-cancellation", Define: func(d *bench.Def) error {
		g := d.Execution.Graph("power")
		rf1 := g.Node("rf1", func(ctx context.Context, _ *bench.Bench) error { return ctx.Err() })
		g.Node("queries", func(context.Context, *bench.Bench) error {
			t.Error("canceled queries executed")

			return nil
		}).AfterSuccess(rf1)

		return g.Run("")
	}}
	if _, err := testkit.Run(ctx, test, bench.RunOptions{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("power graph ignored cancellation: %v", err)
	}
}
