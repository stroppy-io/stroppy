package tpch

import (
	"strings"
	"testing"

	"github.com/stroppy-io/stroppy/v6/pkg/bench"
)

func TestRenderQuerySQLSubstitutesLiterals(t *testing.T) {
	t.Parallel()

	body := "SELECT * FROM t WHERE d = :date AND s = :region AND n = :quantity AND p = :fraction"

	rendered, err := renderQuerySQL(body, map[string]any{
		"date": "1995-03-15", "region": "O'Brien", "quantity": 24, "fraction": "0.0001000000",
	})
	if err != nil {
		t.Fatal(err)
	}

	want := "SELECT * FROM t WHERE d = DATE '1995-03-15' AND s = 'O''Brien' AND n = 24 AND p = 0.0001000000"
	if rendered != want {
		t.Fatalf("rendered SQL = %q, want %q", rendered, want)
	}
}

func TestRenderQuerySQLIgnoresCommentsAndQuotedIdentifiers(t *testing.T) {
	t.Parallel()

	body := "SELECT 1 /* unit:USD */ -- note: MISSING\n" +
		", \"value:usd\", `a:b`, '12:30', :delta"

	rendered, err := renderQuerySQL(body, map[string]any{"delta": 90})
	if err != nil {
		t.Fatal(err)
	}

	want := "SELECT 1 /* unit:USD */ -- note: MISSING\n" +
		", \"value:usd\", `a:b`, '12:30', 90"
	if rendered != want {
		t.Fatalf("rendered SQL = %q, want %q", rendered, want)
	}
}

func TestRenderQuerySQLRejectsMissingAndInvalidParameters(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		body   string
		params map[string]any
	}{
		{"SELECT :missing", nil},
		{"SELECT :region", map[string]any{"region": 42}},
		{"SELECT :quantity", map[string]any{"quantity": "not-a-number"}},
		{"SELECT :date", map[string]any{"date": 42}},
	} {
		if _, err := renderQuerySQL(test.body, test.params); err == nil {
			t.Fatalf("renderQuerySQL(%q, %v) succeeded, want error", test.body, test.params)
		}
	}
}

func TestDialectQueriesRenderWithAllParameters(t *testing.T) {
	t.Parallel()

	generated, err := streamParams(0.01, 19620719)
	if err != nil {
		t.Fatal(err)
	}

	for _, dialect := range []struct {
		file   string
		driver bench.DriverTypeName
	}{
		{"trino.sql", bench.DriverTrino},
		{"impala.sql", bench.DriverImpala},
	} {
		t.Run(dialect.file, func(t *testing.T) {
			t.Parallel()

			data, readErr := files.ReadFile(dialect.file)
			if readErr != nil {
				t.Fatal(readErr)
			}

			sql := bench.ParseSQL(string(data))
			w := &workload{
				sql: sql, driverType: dialect.driver, needsEndDates: true,
			}

			for _, base := range []map[string]map[string]any{queryParams(1), generated} {
				params := w.prepareParams(base)

				for _, name := range queryNames {
					body, ok := sql.Query(name, "body")
					if !ok {
						t.Fatalf("missing query %s", name)
					}

					rendered, renderErr := renderQuerySQL(body, params[name])
					if renderErr != nil {
						t.Errorf("%s: %v", name, renderErr)

						continue
					}

					if strings.Contains(rendered, ":") {
						t.Errorf("%s: rendered SQL still contains a parameter: %s", name, rendered)
					}
				}
			}
		})
	}
}
