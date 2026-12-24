package sqldriver

import (
	"errors"
	"fmt"
	"reflect"
	"testing"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/stroppy-io/stroppy/v6/pkg/driver/sqldriver/queries"
)

var _ queries.Dialect = testDialect{}

type testDialect struct{}

func (testDialect) Placeholder(_ int) string { return "?" }
func (testDialect) Convert(v any) (any, error) {
	return v, nil
}
func (testDialect) Deduplicate() bool { return false }
func (testDialect) StatementTimeoutHint(sql string, _ time.Duration) (string, bool) {
	return sql, false
}
func (testDialect) StatementDeadline(timeout time.Duration) time.Duration { return timeout }

var errConvertTest = errors.New("convert failed")

type convertingDialect struct{ testDialect }

func (convertingDialect) Convert(v any) (any, error) {
	if n, ok := v.(int); ok {
		return n + 1, nil
	}

	return v, nil
}

type failingDialect struct{ testDialect }

func (failingDialect) Convert(v any) (any, error) {
	if v == "bad" {
		return nil, errConvertTest
	}

	return v, nil
}

type deduplicatingDialect struct{ testDialect }

func (deduplicatingDialect) Deduplicate() bool { return true }

func TestSQLCacheSeparatesDeduplication(t *testing.T) {
	t.Parallel()

	const sql = "SELECT :cache_id, :cache_id "

	args := map[string]any{"cache_id": 42}
	for _, dialect := range []queries.Dialect{testDialect{}, deduplicatingDialect{}, testDialect{}} {
		gotSQL, gotArgs, err := ProcessArgs(dialect, sql, args)
		if err != nil {
			t.Fatal(err)
		}

		if gotSQL != "SELECT ?, ? " {
			t.Fatalf("SQL = %q, want SELECT ?, ? ", gotSQL)
		}

		want := 2
		if dialect.Deduplicate() {
			want = 1
		}

		if len(gotArgs) != want {
			t.Fatalf("argument count = %d, want %d", len(gotArgs), want)
		}
	}
}

func TestSQLCacheWarmLookupAllocations(t *testing.T) {
	const sql = "SELECT * FROM cache_allocations WHERE id = :id "

	dialect := testDialect{}
	want := lookupOrParse(dialect, sql)

	allocations := testing.AllocsPerRun(1000, func() {
		if got := lookupOrParse(dialect, sql); got != want {
			t.Fatal("warm lookup did not reuse the parsed query")
		}
	})
	if allocations != 0 {
		t.Fatalf("warm SQL lookup allocations = %v, want 0", allocations)
	}
}

func TestRunQueryResultsOwnStats(t *testing.T) {
	query := &deadlineCaptureQuery{}

	first, err := RunQuery(t.Context(), query, noopWrap, testDialect{}, zap.NewNop(), "SELECT 1", nil, 0)
	if err != nil {
		t.Fatal(err)
	}

	second, err := RunQuery(t.Context(), query, noopWrap, testDialect{}, zap.NewNop(), "SELECT 2", nil, 0)
	if err != nil {
		t.Fatal(err)
	}

	if first == second || first.Stats == second.Stats {
		t.Fatal("queries shared mutable result storage")
	}

	first.Stats.Rows = 42
	if second.Stats.Rows != 0 {
		t.Fatal("mutating one result changed another query's statistics")
	}
}

func TestRunQueryUnusedArgumentsContinue(t *testing.T) {
	t.Parallel()

	core, logs := observer.New(zap.WarnLevel)
	query := &deadlineCaptureQuery{}

	result, err := RunQuery(t.Context(), query, noopWrap, testDialect{}, zap.New(core),
		"SELECT :used", map[string]any{"used": 42, "unused": 99}, 0)
	if err != nil || result == nil {
		t.Fatalf("RunQuery() = %v, %v", result, err)
	}

	if query.sql != "SELECT ?" {
		t.Fatalf("executed SQL = %q, want SELECT ?", query.sql)
	}

	entries := logs.All()
	if len(entries) != 1 || entries[0].Message != "unused query arguments ignored; query execution continues" {
		t.Fatalf("warnings = %v", entries)
	}

	if got := entries[0].ContextMap()["error"]; got != "extra arguments provided: [unused]" {
		t.Fatalf("warning detail = %v", got)
	}

	sql, args, err := ProcessArgs(testDialect{}, "SELECT :used", map[string]any{"used": 42, "unused": 99})
	if sql != "SELECT ?" || !reflect.DeepEqual(args, []any{42}) || !errors.Is(err, ErrExtraArgument) {
		t.Fatalf("ProcessArgs() = %q, %v, %v", sql, args, err)
	}
}

func TestReferencedArgsMatchesBinding(t *testing.T) {
	t.Parallel()

	const sql = "SELECT :used, :used::int, :missing"

	input := map[string]any{"used": 42, "unused": 99}

	got := ReferencedArgs(sql, input)
	if !reflect.DeepEqual(got, map[string]any{"used": 42}) {
		t.Fatalf("ReferencedArgs() = %v", got)
	}

	_, _, err := ProcessArgs(testDialect{}, sql, got)
	if !errors.Is(err, ErrMissedArgument) {
		t.Fatalf("missing binding was hidden: %v", err)
	}

	got["used"] = 1

	if input["used"] != 42 {
		t.Fatal("filtered map shares input storage")
	}
}

func TestRunQueryMissingArgumentsStop(t *testing.T) {
	t.Parallel()

	query := &deadlineCaptureQuery{}

	_, err := RunQuery(t.Context(), query, noopWrap, testDialect{}, zap.NewNop(),
		"SELECT :required", nil, 0)
	if !errors.Is(err, ErrMissedArgument) || query.sql != "" {
		t.Fatalf("RunQuery() error = %v, executed SQL = %q", err, query.sql)
	}
}

func TestProcessArgsWarmNoArgumentsAllocations(t *testing.T) {
	const sql = "SELECT * FROM cache_no_arguments WHERE active = true"

	dialect := testDialect{}
	lookupOrParse(dialect, sql)

	allocations := testing.AllocsPerRun(1000, func() {
		gotSQL, gotArgs, err := ProcessArgs(dialect, sql, nil)
		if err != nil || gotSQL != sql || len(gotArgs) != 0 {
			t.Fatalf("ProcessArgs() = %q, %v, %v", gotSQL, gotArgs, err)
		}
	})
	if allocations != 0 {
		t.Fatalf("warm argument-free query allocations = %v, want 0", allocations)
	}
}

func BenchmarkSQLCacheWarmLookup(b *testing.B) {
	const sql = "SELECT * FROM cache_benchmark WHERE id = :id "

	dialect := testDialect{}
	lookupOrParse(dialect, sql)
	b.ReportAllocs()
	b.ResetTimer()

	for b.Loop() {
		lookupOrParse(dialect, sql)
	}
}

func BenchmarkSQLCacheWarmLookupParallel(b *testing.B) {
	const sql = "SELECT * FROM cache_parallel_benchmark WHERE id = :id "

	dialect := testDialect{}
	lookupOrParse(dialect, sql)
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			lookupOrParse(dialect, sql)
		}
	})
}

func TestProcessArgs(t *testing.T) {
	dialect := testDialect{}

	tests := []struct {
		name     string
		sql      string
		args     map[string]any
		wantSQL  string
		wantArgs []any
		wantErr  error
	}{
		{
			name:     "single argument",
			sql:      "SELECT * FROM users WHERE id = :user_id;",
			args:     map[string]any{"user_id": 123},
			wantSQL:  "SELECT * FROM users WHERE id = ?;",
			wantArgs: []any{123},
		},
		{
			name: "multiple arguments",
			sql: `SELECT * FROM users
			       WHERE name = :user_name AND age > :min_age
			       AND status = :status`,
			args: map[string]any{
				"user_name": "John",
				"min_age":   18,
				"status":    true,
			},
			wantSQL: `SELECT * FROM users
			       WHERE name = ? AND age > ?
			       AND status = ?`,
			wantArgs: []any{"John", 18, true},
		},
		{
			name:     "duplicate arg emits value twice",
			sql:      "SELECT * FROM users WHERE id = :user_id AND backup_id = :user_id ",
			args:     map[string]any{"user_id": 123},
			wantSQL:  "SELECT * FROM users WHERE id = ? AND backup_id = ? ",
			wantArgs: []any{123, 123},
		},
		{
			name:     "no arguments in query",
			sql:      "SELECT * FROM users WHERE active = true",
			args:     map[string]any{},
			wantSQL:  "SELECT * FROM users WHERE active = true",
			wantArgs: nil,
		},
		{
			name:     "comma separated values",
			sql:      `INSERT INTO t (a, b) VALUES (:x, :y)`,
			args:     map[string]any{"x": 1, "y": "hello"},
			wantSQL:  `INSERT INTO t (a, b) VALUES (?, ?)`,
			wantArgs: []any{1, "hello"},
		},
		{
			name:     "missing argument",
			sql:      "SELECT * FROM users WHERE id = :user_id ",
			args:     map[string]any{},
			wantSQL:  "",
			wantArgs: nil,
			wantErr:  ErrMissedArgument,
		},
		{
			name:     "multiple missing arguments",
			sql:      "SELECT * FROM t WHERE a = :x AND b = :y AND c = :z",
			args:     map[string]any{"x": 1},
			wantSQL:  "",
			wantArgs: nil,
			wantErr:  ErrMissedArgument,
		},
		{
			name:     "extra argument",
			sql:      "SELECT 1",
			args:     map[string]any{"unused": 42},
			wantSQL:  "SELECT 1",
			wantArgs: nil,
			wantErr:  ErrExtraArgument,
		},
		{
			name:     "typecast syntax",
			sql:      "SELECT * FROM users WHERE id = :user_id::int;",
			args:     map[string]any{"user_id": 123},
			wantSQL:  "SELECT * FROM users WHERE id = ?::int;",
			wantArgs: []any{123},
		},
	}

	t.Parallel()

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			gotSQL, gotArgs, gotErr := ProcessArgs(dialect, tt.sql, tt.args)

			if tt.wantErr != nil {
				if gotErr == nil {
					t.Fatalf("ProcessArgs() error = nil, want %v", tt.wantErr)
				}

				if !errors.Is(gotErr, tt.wantErr) {
					t.Fatalf("ProcessArgs() error = %v, want %v", gotErr, tt.wantErr)
				}

				return
			}

			if gotErr != nil {
				t.Fatalf("ProcessArgs() unexpected error: %v", gotErr)
			}

			if gotSQL != tt.wantSQL {
				t.Errorf("ProcessArgs() SQL = %q, want %q", gotSQL, tt.wantSQL)
			}

			if len(gotArgs) != len(tt.wantArgs) {
				t.Fatalf("ProcessArgs() args len = %d, want %d", len(gotArgs), len(tt.wantArgs))
			}

			for i, v := range gotArgs {
				if v != tt.wantArgs[i] {
					t.Errorf("ProcessArgs() args[%d] = %v, want %v", i, v, tt.wantArgs[i])
				}
			}
		})
	}
}

func TestProcessArgsUsesDialectConvert(t *testing.T) {
	t.Parallel()

	gotSQL, gotArgs, err := ProcessArgs(
		convertingDialect{},
		"SELECT :a, :b ",
		map[string]any{"a": 1, "b": "unchanged"},
	)
	if err != nil {
		t.Fatalf("ProcessArgs() unexpected error: %v", err)
	}

	if gotSQL != "SELECT ?, ? " {
		t.Fatalf("SQL = %q, want %q", gotSQL, "SELECT ?, ? ")
	}

	if len(gotArgs) != 2 {
		t.Fatalf("args len = %d, want 2", len(gotArgs))
	}

	if gotArgs[0] != 2 || gotArgs[1] != "unchanged" {
		t.Fatalf("args = %#v, want []any{2, %q}", gotArgs, "unchanged")
	}
}

func TestProcessArgsConvertErrorIncludesArgName(t *testing.T) {
	t.Parallel()

	_, _, err := ProcessArgs(
		failingDialect{},
		"SELECT :arg ",
		map[string]any{"arg": "bad"},
	)
	if err == nil {
		t.Fatal("expected error, got nil")
	}

	if !errors.Is(err, errConvertTest) {
		t.Fatalf("expected errConvertTest, got %v", err)
	}

	want := `dialect convert arg "arg": convert failed`
	if err.Error() != want {
		t.Fatalf("error = %q, want %q", err.Error(), want)
	}
}

func TestProcessArgsDuplicateArgNoDedupExtraValues(t *testing.T) {
	t.Parallel()

	dialect := testDialect{}
	sql := "SELECT * FROM t WHERE a = :id AND b = :id AND c = :id "
	args := map[string]any{"id": 42}

	gotSQL, gotArgs, err := ProcessArgs(dialect, sql, args)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	wantSQL := "SELECT * FROM t WHERE a = ? AND b = ? AND c = ? "
	if gotSQL != wantSQL {
		t.Errorf("SQL = %q, want %q", gotSQL, wantSQL)
	}

	if len(gotArgs) != 3 {
		t.Fatalf("args len = %d, want 3", len(gotArgs))
	}

	for i, v := range gotArgs {
		if v != 42 {
			t.Errorf("args[%d] = %v, want 42", i, v)
		}
	}
}

func TestProcessArgsMissedErrorMessage(t *testing.T) {
	t.Parallel()

	dialect := testDialect{}

	_, _, err := ProcessArgs(dialect, "SELECT :a AND :b ", map[string]any{})
	if err == nil {
		t.Fatal("expected error, got nil")
	}

	if !errors.Is(err, ErrMissedArgument) {
		t.Fatalf("expected ErrMissedArgument, got %v", err)
	}

	want := fmt.Sprintf("%s: [a, b]", ErrMissedArgument)
	if err.Error() != want {
		t.Errorf("error message = %q, want %q", err.Error(), want)
	}
}

func TestProcessArgsIgnoresCommentsAndQuotedLiterals(t *testing.T) {
	t.Parallel()

	for _, sql := range []string{
		"SELECT 1 /* :USD */",
		"SELECT 1 -- :USD",
		"SELECT ':x', \"a:b\", `c:d`",
		"SELECT 1 /* :a */ -- :b\n, '12:30'",
	} {
		gotSQL, gotArgs, err := ProcessArgs(testDialect{}, sql, nil)
		if err != nil {
			t.Fatalf("ProcessArgs(%q) error = %v", sql, err)
		}

		if gotSQL != sql || len(gotArgs) != 0 {
			t.Fatalf("ProcessArgs(%q) = %q, %v", sql, gotSQL, gotArgs)
		}
	}

	gotSQL, gotArgs, err := ProcessArgs(testDialect{},
		"SELECT /* :ignored */ :real -- :also_ignored", map[string]any{"real": 7})
	if err != nil {
		t.Fatalf("ProcessArgs with comment error = %v", err)
	}

	wantSQL := "SELECT /* :ignored */ ? -- :also_ignored"
	if gotSQL != wantSQL || len(gotArgs) != 1 || gotArgs[0] != 7 {
		t.Fatalf("ProcessArgs = %q, %v; want %q, [7]", gotSQL, gotArgs, wantSQL)
	}
}

func TestRunQueryIgnoresCommentsAndQuotedLiterals(t *testing.T) {
	t.Parallel()

	query := &deadlineCaptureQuery{}

	const sql = "SELECT 1 /* :USD */, ':x', \"a:b\""

	if _, err := RunQuery(t.Context(), query, noopWrap, testDialect{}, zap.NewNop(), sql, nil, 0); err != nil {
		t.Fatalf("RunQuery() error = %v", err)
	}

	if query.sql != sql {
		t.Fatalf("executed SQL = %q, want %q", query.sql, sql)
	}
}
