// Command tpcds_answers checks that object-store engines return the same TPC-DS
// answer multisets as a PostgreSQL reference. It runs the baked qualification
// queries from the tpcds preset asset, so both sides use the specification's
// fixed substitutions and only differ in dialect syntax.
package main

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"math"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/stroppy-io/stroppy/v6/pkg/bench"
	"github.com/stroppy-io/stroppy/v6/workloads"
	_ "github.com/stroppy-io/stroppy/v6/workloads/tpcds" // registers the preset asset

	_ "github.com/beltran/gohive/v2"
	_ "github.com/jackc/pgx/v5/stdlib"
	_ "github.com/trinodb/trino-go-client/trino"
)

var (
	errPGRequired     = errors.New("-pg is required")
	errTargetRequired = errors.New("at least one of -trino or -impala is required")
	errMaxDeltas      = errors.New("-max-deltas must be positive")
)

const (
	relTolerance     = 1e-3
	absTolerance     = 0.01
	queryTimeout     = 2 * time.Minute
	pingTimeout      = 30 * time.Second
	defaultMaxDeltas = 3
	preset           = string(workloads.PresetTPCDS)
	exitFailure      = 1
	exitUsage        = 2
)

type engine struct {
	name string
	db   *sql.DB
}

func main() { os.Exit(run()) }

func validateArgs(pgDSN, trinoDSN, impalaDSN string, maxDeltas int) error {
	switch {
	case pgDSN == "":
		return errPGRequired
	case trinoDSN == "" && impalaDSN == "":
		return errTargetRequired
	case maxDeltas < 1:
		return errMaxDeltas
	}

	return nil
}

func run() int {
	pgDSN := flag.String("pg", "", "PostgreSQL reference DSN")
	trinoDSN := flag.String("trino", "", "Trino DSN (empty skips Trino)")
	impalaDSN := flag.String("impala", "", "Impala hive:// DSN (empty skips Impala)")
	maxDeltas := flag.Int("max-deltas", defaultMaxDeltas, "deltas to print per query")

	flag.Parse()

	if err := validateArgs(*pgDSN, *trinoDSN, *impalaDSN, *maxDeltas); err != nil {
		fmt.Fprintln(os.Stderr, err)

		return exitUsage
	}

	reference, err := openEngine("postgres", "pgx", *pgDSN)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)

		return exitFailure
	}
	defer reference.db.Close()

	referenceQueries, names, err := assetQueries("pg.sql")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)

		return exitFailure
	}

	type target struct {
		engine *engine
		asset  string
	}

	var targets []target

	if *trinoDSN != "" {
		trino, err := openEngine("trino", "trino", *trinoDSN)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)

			return exitFailure
		}
		defer trino.db.Close()

		targets = append(targets, target{trino, "trino.sql"})
	}

	if *impalaDSN != "" {
		impala, err := openEngine("impala", "hive", *impalaDSN)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)

			return exitFailure
		}
		defer impala.db.Close()

		targets = append(targets, target{impala, "impala.sql"})
	}

	failures := 0

	for _, target := range targets {
		queries, _, err := assetQueries(target.asset)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)

			return exitFailure
		}

		failed, checked := compareAll(reference, target.engine, referenceQueries, queries, names, *maxDeltas)
		if failed > 0 {
			failures++
		}

		fmt.Fprintf(os.Stdout, "== %s vs postgres: checked=%d mismatched=%d\n", target.engine.name, checked, failed)
	}

	if failures > 0 {
		return exitFailure
	}

	return 0
}

func openEngine(name, driver, dsn string) (*engine, error) {
	db, err := sql.Open(driver, dsn)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), pingTimeout)
	defer cancel()

	if err := db.PingContext(ctx); err != nil {
		db.Close()

		return nil, fmt.Errorf("%s: ping: %w", name, err)
	}

	return &engine{name: name, db: db}, nil
}

func assetQueries(name string) (queries map[string]string, names []string, err error) {
	data, err := workloads.ReadPresetFile(preset, name)
	if err != nil {
		return nil, nil, fmt.Errorf("read %s: %w", name, err)
	}

	parsed := bench.ParseSQL(string(data))
	names = parsed.Names("")

	queries = make(map[string]string, len(names))
	for _, queryName := range names {
		if body, ok := parsed.Query("", queryName); ok {
			queries[queryName] = body
		}
	}

	return queries, names, nil
}

func compareAll(
	reference, target *engine,
	referenceQueries, targetQueries map[string]string,
	names []string,
	maxDeltas int,
) (failed, checked int) {
	for _, name := range names {
		referenceSQL, ok := referenceQueries[name]
		if !ok {
			continue
		}

		targetSQL, ok := targetQueries[name]
		if !ok {
			fmt.Fprintf(os.Stdout, "%s: %s missing from asset\n", target.name, name)

			failed++

			continue
		}

		want, err := rows(reference, referenceSQL)
		if err != nil {
			fmt.Fprintf(os.Stdout, "postgres: %s error: %v\n", name, err)

			failed++

			continue
		}

		got, err := rows(target, targetSQL)
		if err != nil {
			fmt.Fprintf(os.Stdout, "%s: %s error: %v\n", target.name, name, err)

			failed++

			continue
		}

		checked++

		deltas := compare(want, got, maxDeltas)
		if len(deltas) > 0 {
			fmt.Fprintf(os.Stdout, "%s: %s mismatch (%d vs %d rows)\n", target.name, name, len(got), len(want))

			for _, delta := range deltas {
				fmt.Fprintf(os.Stdout, "  %s\n", delta)
			}

			failed++
		}
	}

	return failed, checked
}

func rows(engine *engine, statement string) ([][]string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), queryTimeout)
	defer cancel()

	statement = strings.TrimSuffix(strings.TrimSpace(statement), ";")

	sqlRows, err := engine.db.QueryContext(ctx, statement)
	if err != nil {
		return nil, err
	}
	defer sqlRows.Close()

	columns, err := sqlRows.Columns()
	if err != nil {
		return nil, err
	}

	var out [][]string

	for sqlRows.Next() {
		values := make([]any, len(columns))

		ptrs := make([]any, len(columns))
		for i := range values {
			ptrs[i] = &values[i]
		}

		if err := sqlRows.Scan(ptrs...); err != nil {
			return nil, err
		}

		cells := make([]string, len(values))
		for i, value := range values {
			cells[i] = normalize(value)
		}

		out = append(out, cells)
	}

	if err := sqlRows.Err(); err != nil {
		return nil, err
	}

	return out, nil
}

func normalize(value any) string {
	switch v := value.(type) {
	case nil:
		return ""
	case string:
		return strings.TrimSpace(v)
	case []byte:
		return strings.TrimSpace(string(v))
	case bool:
		return strconv.FormatBool(v)
	case time.Time:
		return v.Format("2006-01-02")
	case int64:
		return strconv.FormatInt(v, 10)
	case int32:
		return strconv.FormatInt(int64(v), 10)
	case int:
		return strconv.Itoa(v)
	case float64:
		return strconv.FormatFloat(v, 'g', -1, 64)
	case float32:
		return strconv.FormatFloat(float64(v), 'g', -1, 64)
	default:
		return fmt.Sprint(v)
	}
}

// compare matches rows as multisets: each actual row must pair with a
// reference row whose cells are equal within tolerance, regardless of sort
// order. Sorting text would let rows that differ only in numeric formatting
// land in different positions.
//
// A greedy first match can strand a later row when an early row matches
// several references, so the pairing is found with augmenting paths.
func compare(want, got [][]string, maxDeltas int) []string {
	compat := rowPairs(want, got)
	matchWant, matchedGot := matchRows(compat, len(want))

	if len(got) == len(want) && allMatched(matchedGot) {
		return nil
	}

	var deltas []string

	for gi := range got {
		if matchedGot[gi] || len(deltas) >= maxDeltas {
			continue
		}

		deltas = append(deltas, fmt.Sprintf("extra %v", got[gi]))
	}

	for wi := range matchWant {
		if matchWant[wi] >= 0 || len(deltas) >= maxDeltas {
			continue
		}

		deltas = append(deltas, fmt.Sprintf("missing %v", want[wi]))
	}

	return deltas
}

// rowPairs lists the reference rows each actual row can match.
func rowPairs(want, got [][]string) [][]int {
	compat := make([][]int, len(got))

	for gi := range got {
		for wi := range want {
			if answerRowsCompatible(got[gi], want[wi]) {
				compat[gi] = append(compat[gi], wi)
			}
		}
	}

	return compat
}

func answerRowsCompatible(got, want []string) bool {
	if len(got) != len(want) {
		return false
	}

	for c := range got {
		if !cellsMatch(got[c], want[c]) {
			return false
		}
	}

	return true
}

// matchRows finds a maximum bipartite matching between actual and reference rows.
func matchRows(compat [][]int, wantCount int) (matchWant []int, matchedGot []bool) {
	matchWant = make([]int, wantCount)
	for i := range matchWant {
		matchWant[i] = -1
	}

	matchedGot = make([]bool, len(compat))

	for gi := range compat {
		seen := make([]bool, wantCount)
		matchedGot[gi] = augmentRow(compat, gi, matchWant, seen)
	}

	return matchWant, matchedGot
}

func augmentRow(compat [][]int, gi int, matchWant []int, seen []bool) bool {
	for _, wi := range compat[gi] {
		if seen[wi] {
			continue
		}

		seen[wi] = true

		if matchWant[wi] < 0 || augmentRow(compat, matchWant[wi], matchWant, seen) {
			matchWant[wi] = gi

			return true
		}
	}

	return false
}

func allMatched(matched []bool) bool {
	for _, value := range matched {
		if !value {
			return false
		}
	}

	return true
}

func cellsMatch(got, want string) bool {
	if got == want {
		return true
	}

	gn, errG := strconv.ParseFloat(strings.TrimSpace(got), 64)

	wn, errW := strconv.ParseFloat(strings.TrimSpace(want), 64)
	if errG != nil || errW != nil || math.IsInf(gn, 0) || math.IsNaN(gn) || math.IsInf(wn, 0) || math.IsNaN(wn) {
		return false
	}

	abs := math.Abs(gn - wn)
	if abs <= absTolerance {
		return true
	}

	return abs/math.Max(math.Abs(wn), 1) <= relTolerance
}
