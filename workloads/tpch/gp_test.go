package tpch

import (
	"errors"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/stroppy-io/stroppy/v6/pkg/bench"
	"github.com/stroppy-io/stroppy/v6/pkg/bench/mpp"
	"github.com/stroppy-io/stroppy/v6/pkg/bench/testkit"
	"github.com/stroppy-io/stroppy/v6/pkg/record"
	"github.com/stroppy-io/stroppy/v6/workloads/tpch/dbgen"
)

// TestGreenplumSchemaPlacesEveryTable pins the property that makes the MPP schema
// worth having: no table is left to the server's default placement, and nothing needs
// a unique index, which an MPP engine cannot enforce unless it contains the distribution key.
func TestGreenplumSchemaPlacesEveryTable(t *testing.T) {
	t.Parallel()

	schema, err := files.ReadFile("schema.gp.sql")
	if err != nil {
		t.Fatal(err)
	}

	placement := regexp.MustCompile(`(?m)^DISTRIBUTED (BY \(\w+\)|REPLICATED);$`)
	seen := map[string]int{}

	for _, statement := range strings.Split(string(schema), "CREATE TABLE ")[1:] {
		name, _, _ := strings.Cut(statement, " ")
		seen[name]++

		if got := len(placement.FindAllString(statement, -1)); got != 1 {
			t.Errorf("table %s has %d distribution clauses, want 1", name, got)
		}
	}

	for _, table := range tpchTables {
		if seen[table] != 1 {
			t.Errorf("schema.gp.sql creates table %s %d times, want 1", table, seen[table])
		}
	}

	if len(seen) != len(tpchTables) {
		t.Errorf("schema.gp.sql creates %d distinct tables, want %d", len(seen), len(tpchTables))
	}

	statements := regexp.MustCompile(`(?m)^--.*$`).ReplaceAll(schema, nil)

	for _, banned := range []string{"PRIMARY KEY", "UNIQUE", "FOREIGN KEY", "CREATE INDEX"} {
		if regexp.MustCompile(`(?i)` + banned).Match(statements) {
			t.Errorf("schema.gp.sql contains %q", banned)
		}
	}
}

// TestGreenplumRefreshTablesAreHeap pins the schema property RF2 depends on: deleting
// old orders and their lineitems happens in serializable transactions, where
// append-optimized tables reject DELETE. The explicit storage marker keeps heap even
// when server defaults would create these tables append-optimized.
func TestGreenplumRefreshTablesAreHeap(t *testing.T) {
	t.Parallel()

	schema, err := files.ReadFile("schema.gp.sql")
	if err != nil {
		t.Fatal(err)
	}

	for _, table := range []string{"orders", "lineitem"} {
		var statement string

		for _, candidate := range strings.Split(string(schema), "CREATE TABLE ") {
			if strings.HasPrefix(candidate, table+" ") {
				statement = candidate

				break
			}
		}

		if statement == "" {
			t.Errorf("schema.gp.sql does not create table %s", table)

			continue
		}

		if !strings.Contains(strings.ToLower(statement), "appendoptimized=false") {
			t.Errorf("schema.gp.sql creates %s without appendoptimized=false; "+
				"server defaults can make it append-optimized, where RF2 cannot DELETE", table)
		}
	}
}

func TestGreenplumRefreshDeletesOneSparseSet(t *testing.T) {
	// An existing-data run skips the load that normally warms DBGEN's text pool before worker startup.
	dbgen.EnsureInit(0.1)

	const (
		orders = "orders WHERE o_orderkey BETWEEN :first AND :last AND (o_orderkey & 24) = 0"
		lines  = "lineitem WHERE l_orderkey BETWEEN :first AND :last AND (l_orderkey & 24) = 0"
	)

	for _, tc := range []struct {
		name, step    string
		orders, items int
		wantDeletes   bool
	}{
		{"power", "power", 150, 150, true},
		{"legacy", "workload", 150, 150, true},
		{"duplicate hides missing order", "power", 149, 150, false},
		{"missing lineitems", "power", 150, 149, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			params := map[string]string{
				"sql-dialect": "gp", "scale-factor": "0.1", "refresh-set": "2", "query-seed": "42",
			}
			if tc.step == "power" {
				params["mode"] = "power"
			} else {
				params["refresh-functions"] = "true"
			}

			recorder := &record.Recorder{}
			recorder.Reply("SELECT COUNT(*) AS total, COUNT(DISTINCT o_orderkey) AS matched FROM "+orders,
				record.Response{Columns: []string{"total", "matched"}, Rows: [][]any{{150, tc.orders}}})
			recorder.Reply("SELECT COUNT(*) AS total, COUNT(DISTINCT l_orderkey) AS matched FROM "+lines,
				record.Response{Columns: []string{"total", "matched"}, Rows: [][]any{{602, tc.items}}})
			_, err := testkit.Record(t.Context(), Test, recorder, bench.RunOptions{
				Params: bench.ParamInputs{CLI: params}, Steps: []string{tc.step},
			})

			var writes []string

			for _, op := range recorder.Operations() {
				if !strings.HasSuffix(op.Scope.Step, "rf2") {
					continue
				}

				switch op.Kind {
				case "begin":
					writes = append(writes, op.Isolation)
				case "commit", "rollback":
					writes = append(writes, op.Kind)
				case "query":
					require.Equal(t, "583", string(op.Arguments["first"].Data))
					require.Equal(t, "1188", string(op.Arguments["last"].Data))

					if strings.HasPrefix(op.SQL, "DELETE FROM ") {
						writes = append(writes, op.SQL)
					}
				}
			}

			if !tc.wantDeletes {
				require.ErrorIs(t, err, errRefreshData)
				require.Equal(t, []string{"serializable", "rollback"}, writes)

				return
			}

			require.NoError(t, err)
			require.Equal(t, []string{"serializable", "DELETE FROM " + lines, "DELETE FROM " + orders, "commit"}, writes)
		})
	}
}

func TestDialectRequestsAreRefusedAtDefinition(t *testing.T) {
	t.Parallel()

	catalog, err := bench.NewCatalog(Test)
	if err != nil {
		t.Fatalf("NewCatalog: %v", err)
	}

	gp := func(extra ...string) map[string]string {
		params := map[string]string{"sql-dialect": "gp"}
		for i := 0; i < len(extra); i += 2 {
			params[extra[i]] = extra[i+1]
		}

		return params
	}

	for _, tc := range []struct {
		name   string
		driver bench.DriverTypeName
		params map[string]string
		want   error
	}{
		{"gp on pg", bench.DriverPostgres, gp(), nil},
		{"gp with an sql file", bench.DriverPostgres, gp("sql-file", "x.sql"), mpp.ErrSchema},
		{"pg on mysql", bench.DriverMySQL, map[string]string{"sql-dialect": "pg"}, mpp.ErrDriver},
		{"gp with unlogged tables", bench.DriverPostgres, gp("pg-unlogged", "true"), mpp.ErrUnlog},
		{"gp on mysql", bench.DriverMySQL, gp(), mpp.ErrDriver},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			_, err := catalog.ResolveRun(Test.Name, bench.RunOptions{
				Params:  bench.ParamInputs{CLI: tc.params},
				Drivers: map[string]bench.DriverConfig{"default": {Kind: tc.driver}},
			})
			if !errors.Is(err, tc.want) {
				t.Fatalf("error = %v, want %v", err, tc.want)
			}
		})
	}
}
