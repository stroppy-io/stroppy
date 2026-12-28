package tpcc

import (
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/stroppy-io/stroppy/v6/pkg/bench"
)

func TestEmbeddedDialectIgnoresLocalSQL(t *testing.T) {
	t.Chdir(t.TempDir())

	if err := os.WriteFile("crdb24.sql", []byte("invalid local SQL"), 0o600); err != nil {
		t.Fatal(err)
	}

	sql, err := loadEmbeddedSQL("crdb24")
	if err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(strings.Join(sql.Section("create_procedures"), "\n"), "WHILE loop_counter") {
		t.Fatal("selected SQL lacks the CRDB 24.1 procedure")
	}
}

func TestCockroachNewOrderRemoteSupply(t *testing.T) {
	for _, dialect := range []string{"crdb", "crdb24"} {
		sql, err := loadEmbeddedSQL(dialect)
		if err != nil {
			t.Fatal(err)
		}

		// A nested IF before the stock mutation triggers XXUUU on CockroachDB 26.3.0.
		body, ok := sql.Query("create_procedures", "neword")
		if !ok || !strings.Contains(body, "v_supply_w_id + CASE WHEN v_supply_w_id >= no_w_id THEN 1 ELSE 0 END") {
			t.Errorf("%s: NEWORD must skip the home warehouse without a nested branch", dialect)
		}
	}
}

func TestProcsRejectsProcedureFreeDialect(t *testing.T) {
	catalog, err := bench.NewCatalog(Tx, Procs)
	if err != nil {
		t.Fatal(err)
	}

	for _, dialect := range []string{"tidb", "pico", "ydb", "ydb_no_indexes"} {
		t.Run(dialect, func(t *testing.T) {
			inputs := bench.ParamInputs{CLI: map[string]string{"sql-dialect": dialect}}

			drivers := map[string]bench.DriverConfig{"": {Kind: bench.DriverMySQL}}
			if _, err := catalog.Resolve("tpcc/procs", inputs, drivers); !errors.Is(err, errProcsDriverUnsupported) {
				t.Fatalf("error=%v, want unsupported procedures", err)
			}

			if _, err := catalog.Resolve("tpcc/tx", inputs, drivers); err != nil {
				t.Fatalf("transaction variant rejected dialect: %v", err)
			}
		})
	}
}

func TestPicodataRequiresAtomicAllocationBeforeExecution(t *testing.T) {
	catalog, err := bench.NewCatalog(Tx)
	if err != nil {
		t.Fatal(err)
	}

	path := t.TempDir() + "/legacy-pico.sql"
	if err = os.WriteFile(path, []byte(newOrderTestSQL), 0o600); err != nil {
		t.Fatal(err)
	}

	drivers := map[string]bench.DriverConfig{"": {Kind: bench.DriverPicodata}}

	_, err = catalog.Resolve("tpcc/tx", bench.ParamInputs{CLI: map[string]string{"sql-file": path}}, drivers)
	if !errors.Is(err, errPicodataAllocationMissing) {
		t.Fatalf("error=%v, want missing atomic allocation", err)
	}

	if _, err = catalog.Resolve("tpcc/tx", bench.ParamInputs{}, drivers); err != nil {
		t.Fatalf("embedded Picodata SQL rejected: %v", err)
	}
}

func TestEmbeddedSQLDialectSelection(t *testing.T) {
	catalog, err := bench.NewCatalog(Tx, Procs)
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name   string
		params map[string]string
		want   string
	}{
		{name: "default"},
		{name: "CRDB 24.1", params: map[string]string{"sql-dialect": "crdb24"}},
		{name: "invalid dialect", params: map[string]string{"sql-dialect": "missing"}, want: "sql-dialect"},
		{
			name:   "missing explicit file",
			params: map[string]string{"sql-file": t.TempDir() + "/missing.sql"},
			want:   "missing.sql",
		},
		{
			name:   "conflicting selectors",
			params: map[string]string{"sql-dialect": "crdb24", "sql-file": "custom.sql"},
			want:   "sql-dialect and sql-file cannot be combined",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := catalog.Resolve("tpcc/procs", bench.ParamInputs{CLI: tc.params},
				map[string]bench.DriverConfig{"": {Kind: bench.DriverCRDB}})
			if tc.want == "" {
				if err != nil {
					t.Fatal(err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error=%v, want %q", err, tc.want)
			}
		})
	}
}
