package tpcds

import (
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stroppy-io/stroppy/v6/pkg/bench"
	"github.com/stroppy-io/stroppy/v6/pkg/report"
)

func TestBenchmarkOrdering(t *testing.T) {
	queries := make([]namedQuery, 99)
	for i := range queries {
		queries[i].name = "query_" + strconv.Itoa(i+1)
	}

	expected := [][]string{
		{"96", "7", "75", "44", "39"},
		{"83", "32", "30", "92", "66"},
		{"56", "98", "59", "24", "88"},
	}
	for stream, names := range expected {
		ordered, err := benchmarkQueryOrder(queries, stream)
		if err != nil {
			t.Fatal(err)
		}

		for i, want := range names {
			if ordered[i].name != "query_"+want {
				t.Fatalf("stream %d query %d got %s want %s", stream, i, ordered[i].name, want)
			}
		}
	}
}

func TestBenchmarkDefinition(t *testing.T) {
	for _, driver := range []bench.DriverTypeName{
		bench.DriverPostgres, bench.DriverMySQL, bench.DriverTrino, bench.DriverImpala,
	} {
		catalog, err := bench.NewCatalog(Test)
		if err != nil {
			t.Fatal(err)
		}

		inputs := bench.ParamInputs{CLI: map[string]string{"benchmark": "true"}}

		_, err = catalog.Resolve("tpcds", inputs, map[string]bench.DriverConfig{"": {Kind: driver}})
		if err != nil {
			t.Fatal(driver, err)
		}
	}
}

func TestBenchmarkInvalidSelection(t *testing.T) {
	catalog, err := bench.NewCatalog(Test)
	if err != nil {
		t.Fatal(err)
	}

	for _, extra := range []map[string]string{
		{"streams": "3"},
		{"streams": "2"},
		{"vus": "4"},
		{"iterations": "2"},
		{"executor": "constant-vus"},
		{"pg-unlogged": "true"},
		{"query-stream": "0"},
		{"refresh-set": "2"},
		{"scale-factor": "NaN"},
		{"scale-factor": "100001"},
	} {
		values := map[string]string{"benchmark": "true"}
		for key, value := range extra {
			values[key] = value
		}

		_, err := catalog.Resolve("tpcds", bench.ParamInputs{CLI: values},
			map[string]bench.DriverConfig{"": {Kind: bench.DriverPostgres}})
		if err == nil {
			t.Fatalf("accepted %v", extra)
		}
	}
}

func TestBenchmarkContinuationSelection(t *testing.T) {
	catalog, err := bench.NewCatalog(Test)
	if err != nil {
		t.Fatal(err)
	}

	for _, selection := range []struct {
		noSteps []string
		valid   bool
	}{
		{[]string{"load_data"}, false},
		{[]string{"load_data", "drop_schema"}, false},
		{[]string{"load_data", "create_schema"}, false},
		{[]string{"load_data", "drop_schema", "create_schema"}, true},
	} {
		_, err := catalog.ResolveRun("tpcds", bench.RunOptions{
			Drivers: map[string]bench.DriverConfig{"": {Kind: bench.DriverPostgres}},
			Params: bench.ParamInputs{CLI: map[string]string{
				"benchmark": "true", "refresh-set": "3",
			}},
			NoSteps: selection.noSteps,
		})
		if (err == nil) != selection.valid {
			t.Fatalf("no-steps %v: %v", selection.noSteps, err)
		}
	}
}

func benchmarkReportFixture() (*workload, bench.ReportContext) {
	w := &workload{streams: 4, benchmark: &benchmarkState{ScaleFactor: 1, Sq: 4, FirstSet: 1, NextSet: 5}}

	for _, name := range []string{"power", "throughput_1", "maintenance_1", "throughput_2", "maintenance_2"} {
		phase := &benchmarkPhase{Name: name, Status: string(bench.Completed), Seconds: 3600}
		if strings.HasPrefix(name, "throughput") || name == "power" {
			count := 4
			if name == "power" {
				count = 1
			}

			phase.Streams = make([]benchmarkStream, count)
			for i := range phase.Streams {
				phase.Streams[i] = benchmarkStream{Complete: true, Queries: make([]benchmarkQuery, 103)}
			}
		}

		w.benchmark.Phases = append(w.benchmark.Phases, phase)
	}

	for range 44 {
		w.benchmark.Attempts = append(w.benchmark.Attempts, maintenanceAttempt{Status: "completed"})
	}

	snapshot := bench.ReportContext{Status: report.StatusCompleted}
	for _, name := range []string{"create_schema", "load_data", "create_indexes", "analyze", "prepare_maintenance"} {
		snapshot.Steps = append(snapshot.Steps, report.Step{
			Name: name, Status: string(bench.Completed), DurationSeconds: 900,
		})
	}

	return w, snapshot
}

func TestBenchmarkContribution(t *testing.T) {
	w, snapshot := benchmarkReportFixture()

	contribution, err := w.benchmarkContribution(snapshot)
	if err != nil {
		t.Fatal(err)
	}

	value := contribution.Data.(benchmarkState)
	if !value.SequenceValid || value.Score == nil || *value.Score != 418 || value.TPCCompliant {
		t.Fatalf("score: %+v", value)
	}

	if value.TLD != .05 || value.TPT != 4 || value.TTT != 2 || value.TDM != 2 {
		t.Fatalf("terms: %+v", value)
	}

	for _, change := range []func(*workload, *bench.ReportContext){
		func(_ *workload, s *bench.ReportContext) { s.Steps[1].Status = string(bench.Skipped) },
		func(_ *workload, s *bench.ReportContext) { s.Status = report.StatusFailed },
		func(w *workload, _ *bench.ReportContext) { w.benchmark.Phases[0].Streams[0].Complete = false },
		func(w *workload, _ *bench.ReportContext) { w.benchmark.Attempts[0].Status = "failed" },
		func(w *workload, _ *bench.ReportContext) { w.benchmark.FirstSet = 5 },
	} {
		w, snapshot = benchmarkReportFixture()
		change(w, &snapshot)
		contribution, _ = w.benchmarkContribution(snapshot)

		value = contribution.Data.(benchmarkState)
		if value.SequenceValid || value.Score != nil {
			t.Fatalf("invalid score: %+v", value)
		}
	}
}

func TestEngineBenchmarkContinuationAccepted(t *testing.T) {
	for _, driver := range []bench.DriverTypeName{bench.DriverTrino, bench.DriverImpala} {
		catalog, err := bench.NewCatalog(Test)
		if err != nil {
			t.Fatal(err)
		}

		_, err = catalog.ResolveRun("tpcds", bench.RunOptions{
			Params: bench.ParamInputs{CLI: map[string]string{
				"benchmark": "true", "streams": "4", "refresh-set": "2",
			}},
			Drivers: map[string]bench.DriverConfig{"": {Kind: driver}},
			Steps:   []string{"generate_maintenance", "prepare_maintenance", "maintenance_1", "maintenance_2"},
		})
		if err != nil {
			t.Fatalf("%s continuation: %v", driver, err)
		}
	}
}

func TestEngineBenchmarkProvisioningRequiresFirstSet(t *testing.T) {
	catalog, err := bench.NewCatalog(Test)
	if err != nil {
		t.Fatal(err)
	}

	for _, driver := range []bench.DriverTypeName{bench.DriverImpala, bench.DriverTrino} {
		_, err := catalog.Resolve("tpcds", bench.ParamInputs{CLI: map[string]string{
			"benchmark": "true", "refresh-set": "2",
		}}, map[string]bench.DriverConfig{"": {Kind: driver}})
		if driver == bench.DriverImpala {
			if !errors.Is(err, errBenchmarkFresh) {
				t.Fatalf("Impala accepted provisioning at set 2: %v", err)
			}
		} else if err != nil {
			t.Fatal(err)
		}
	}
}

func TestMaintenanceTransformsMatchAcrossEngines(t *testing.T) {
	data, err := files.ReadFile("maintenance.sql")
	if err != nil {
		t.Fatal(err)
	}

	shared := bench.ParseSQL(string(data))
	for _, name := range []string{"maintenance.trino.sql", "maintenance.impala.sql"} {
		data, err = files.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}

		engine := bench.ParseSQL(string(data))

		for _, function := range maintenanceFunctions {
			if len(function.sources) == 0 {
				continue
			}

			want, _ := shared.Query(function.name, "rows")

			got, _ := engine.Query(function.name, "rows")
			if got != want {
				t.Fatalf("%s %s differs from shared transform", name, function.name)
			}
		}
	}
}

func TestMaintenanceSQLContract(t *testing.T) {
	for _, name := range []string{"maintenance.sql", "maintenance.trino.sql", "maintenance.impala.sql"} {
		t.Run(name, func(t *testing.T) {
			data, err := files.ReadFile(name)
			if err != nil {
				t.Fatal(err)
			}

			sql := bench.ParseSQL(string(data))
			temporary := name == "maintenance.sql"

			for _, function := range maintenanceFunctions {
				if len(function.sources) == 0 {
					continue
				}

				if _, found := sql.Query(function.name, "rows"); !found {
					t.Fatal(function.name)
				}

				for _, source := range function.sources {
					ddl, found := sql.Query("staging", source)
					if !found || !strings.Contains(ddl, "CREATE") || temporary != strings.Contains(ddl, "TEMPORARY") {
						t.Fatal(source)
					}
				}
			}
		})
	}
}

func TestCastImpalaDecimals(t *testing.T) {
	data, err := files.ReadFile("schema.impala.sql")
	if err != nil {
		t.Fatal(err)
	}

	work := &workload{driver: bench.DriverImpala, schemaSQL: bench.ParseSQL(string(data))}
	query := "SELECT wret_order_id wr_order_number, " +
		"wret_return_amt + wret_return_tax wr_return_amt_inc_tax FROM s_web_returns;"

	got, err := work.castImpalaDecimals("web_returns", query)
	if err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(got, "CAST(wret_return_amt + wret_return_tax AS DECIMAL(38,2)) wr_return_amt_inc_tax") {
		t.Fatalf("decimal cast missing: %s", got)
	}

	if !strings.Contains(got, "wret_order_id wr_order_number") {
		t.Fatalf("bigint alias changed: %s", got)
	}

	if !strings.Contains(got, "FROM s_web_returns") {
		t.Fatalf("missing FROM separator: %s", got)
	}
}

func TestMaintenanceEngineDeleteStatements(t *testing.T) {
	work := &workload{driver: bench.DriverImpala}

	statements, err := work.engineDeleteStatements("store_sales", []string{"2002-07-25", "2002-07-18"})
	if err != nil {
		t.Fatal(err)
	}

	if len(statements) != 2 {
		t.Fatalf("statements: %d", len(statements))
	}

	if !strings.Contains(statements[1].deleteSQL, "CAST('2002-07-18' AS DATE)") {
		t.Fatalf("impala date literal: %s", statements[1].deleteSQL)
	}

	work.driver = bench.DriverTrino

	statements, err = work.engineDeleteStatements("store_sales", []string{"2002-07-25", "2002-07-18"})
	if err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(statements[1].deleteSQL, "DATE '2002-07-18'") {
		t.Fatalf("trino date literal: %s", statements[1].deleteSQL)
	}
}

func TestMaintenanceDescendingDates(t *testing.T) {
	for _, table := range []string{"inventory", "store_sales", "catalog_sales", "web_sales"} {
		statements := maintenanceDeleteStatements(table, []string{"2002-07-25", "2002-07-18"})
		for _, statement := range statements {
			if !strings.Contains(statement, "BETWEEN '2002-07-18' AND '2002-07-25'") {
				t.Fatalf("descending delete range: %s", statement)
			}
		}
	}
}

func TestBenchmarkQueryWindow(t *testing.T) {
	start := time.Unix(100, 0)

	seconds, end := benchmarkQueryWindow([]benchmarkStream{
		{started: start, finished: start.Add(2 * time.Second)},
		{started: start.Add(time.Second), finished: start.Add(5 * time.Second)},
	})
	if seconds != 5 || !end.Equal(start.Add(5*time.Second)) {
		t.Fatalf("window %v %v", seconds, end)
	}
}

func TestSchemaColumns(t *testing.T) {
	ddl := "CREATE EXTERNAL TABLE IF NOT EXISTS t (a INT, b DECIMAL(7,2)) STORED AS PARQUET LOCATION 's3a://x'"

	got, err := schemaColumns(ddl)
	if err != nil {
		t.Fatal(err)
	}

	if got != "a INT, b DECIMAL(7,2)" {
		t.Fatalf("got %q", got)
	}

	if _, err := schemaColumns("CREATE EXTERNAL TABLE t (a INT) LOCATION 'x'"); err == nil {
		t.Fatal("expected missing STORED AS error")
	}
}

func TestStagingQuotedColumns(t *testing.T) {
	ddl := "CREATE TABLE s (a INT, b STRING, c VARCHAR(10), d DECIMAL(7,2), e CHAR(3)) STORED AS PARQUET"
	got := stagingQuotedColumns(ddl)

	want := []bool{false, true, true, false, true}
	if len(got) != len(want) {
		t.Fatalf("got %v want %v", got, want)
	}

	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("column %d: got %v want %v", i, got[i], want[i])
		}
	}
}
