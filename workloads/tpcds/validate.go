package tpcds

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"math"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/stroppy-io/stroppy/v6/pkg/bench"
	"github.com/stroppy-io/stroppy/v6/pkg/report"
)

// The SF=1 answer comparator treats results as multisets: every actual row
// matches a distinct expected row within numeric tolerance, so row-ordering
// differences (NULLS FIRST vs LAST, tie order) never read as mismatches. Numeric
// cells compare within a small tolerance; everything else compares exact.
// Best-effort: deltas are logged, not thrown. Every supported SQL port uses the
// same qualification answers.

type answerBlock struct {
	Columns []string   `json:"columns"`
	Rows    [][]string `json:"rows"`
}

type answersFile struct {
	Version string                 `json:"version"`
	Source  string                 `json:"source"`
	Answers map[string]answerBlock `json:"answers"`
}

func loadAnswers() (*answersFile, error) {
	data, err := fs.ReadFile(files, "answers_sf1.json")
	if err != nil {
		return nil, err
	}

	var af answersFile
	if err := json.Unmarshal(data, &af); err != nil {
		return nil, err
	}

	return &af, nil
}

const (
	toleranceRel = 1e-3 // 0.1% — covers decimal/float formatting drift
	toleranceAbs = 0.01 // sub-cent money rounding
	maxDeltas    = 5
)

var numericRE = regexp.MustCompile(`^[+-]?(\d+\.?\d*|\.\d+)([eE][+-]?\d+)?$`)

func isNumeric(s string) bool { return s != "" && numericRE.MatchString(s) }

// normalizeCell coerces a DB value to a comparison string (dates → ISO date, nil → "").
func normalizeCell(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return strings.TrimSpace(x)
	case []byte:
		return strings.TrimSpace(string(x))
	case bool:
		if x {
			return "t"
		}

		return "f"
	case float64:
		if math.IsInf(x, 0) || math.IsNaN(x) {
			return ""
		}

		return strconv.FormatFloat(x, 'g', -1, 64)
	case int64:
		return strconv.FormatInt(x, 10)
	case int32:
		return strconv.FormatInt(int64(x), 10)
	case int:
		return strconv.Itoa(x)
	case time.Time:
		return x.UTC().Format("2006-01-02")
	default:
		return fmt.Sprint(v)
	}
}

// cellsMatch: exact string match, else both-numeric within tolerance.
func cellsMatch(got, want string) bool {
	if got == want {
		return true
	}

	gN, errG := strconv.ParseFloat(got, 64)

	wN, errW := strconv.ParseFloat(want, 64)
	if errG != nil || errW != nil || math.IsInf(gN, 0) || math.IsInf(wN, 0) {
		return false
	}
	// Reject when one side is non-numeric text that ParseFloat partially ate.
	if !isNumeric(got) || !isNumeric(want) {
		return false
	}

	abs := math.Abs(gN - wN)
	if abs <= toleranceAbs {
		return true
	}

	return abs/math.Max(math.Abs(wN), 1) <= toleranceRel
}

// rowKey is the sort key for a row. Numeric cells normalize to a canonical
// shortest form so trailing zeros do not split equal rows, and a NUL separator
// ensures different column combinations cannot collide.
func rowKey(cells []string) string {
	parts := make([]string, len(cells))
	for i, c := range cells {
		if isNumeric(c) {
			f, _ := strconv.ParseFloat(c, 64)
			parts[i] = strconv.FormatFloat(f, 'g', -1, 64)
		} else {
			parts[i] = c
		}
	}

	return strings.Join(parts, "\x00")
}

func sortedRows(raw [][]any) [][]string {
	out := make([][]string, len(raw))
	for i, row := range raw {
		cells := make([]string, len(row))
		for c, cv := range row {
			cells[c] = normalizeCell(cv)
		}

		out[i] = cells
	}

	sort.SliceStable(out, func(i, j int) bool { return rowKey(out[i]) < rowKey(out[j]) })

	return out
}

func sortedWant(rows [][]string) [][]string {
	out := make([][]string, len(rows))
	for i, row := range rows {
		cells := make([]string, len(row))
		for c, cv := range row {
			cells[c] = strings.TrimSpace(strings.TrimSpace(cv))
		}

		out[i] = cells
	}

	sort.SliceStable(out, func(i, j int) bool { return rowKey(out[i]) < rowKey(out[j]) })

	return out
}

type compareResult struct {
	query    string
	status   string // ok | diff | skip | error
	gotRows  int
	wantRows int
	deltas   []string
	reason   string
	errMsg   string
}

const qualificationWarning = "Qualification differences or query errors may come from generated data, " +
	"SQL-port semantics, collation, or numeric behavior; they do not by themselves establish a database defect."

type validationReport struct {
	Status  string            `json:"status"`
	Reason  string            `json:"reason,omitempty"`
	Queries []validationQuery `json:"queries"`
	Totals  validationTotals  `json:"totals"`
}

type validationQuery struct {
	Query        string   `json:"query"`
	Status       string   `json:"status"`
	ActualRows   int      `json:"actual_rows"`
	ExpectedRows int      `json:"expected_rows"`
	Mismatches   []string `json:"mismatches,omitempty"`
	Reason       string   `json:"reason,omitempty"`
	Error        string   `json:"error,omitempty"`
}

type validationTotals struct {
	Total   int `json:"total"`
	OK      int `json:"ok"`
	Diff    int `json:"diff"`
	Skipped int `json:"skipped"`
	Error   int `json:"error"`
}

func (w *workload) validationContribution(snapshot bench.ReportContext) (bench.ReportContribution, error) {
	w.validation.Reason = snapshot.Diagnostic(w.validation.Reason)
	for i := range w.validation.Queries {
		query := &w.validation.Queries[i]
		query.Error = snapshot.Diagnostic(query.Error)
	}

	if w.validation.Status == "" {
		return bench.ReportContribution{
			Status: report.WorkloadReportSkipped, Reason: "answer validation was not selected",
			Data: validationReport{
				Status: "skipped", Reason: "answer validation was not selected", Queries: []validationQuery{},
			},
		}, nil
	}

	if w.validation.Status == "skipped" {
		return bench.ReportContribution{
			Status: report.WorkloadReportSkipped, Reason: w.validation.Reason, Data: w.validation,
		}, nil
	}

	return bench.ReportContribution{Data: w.validation}, nil
}

func compareQuery(query string, got [][]string, want answerBlock) compareResult {
	wantRows := sortedWant(want.Rows)

	// Match within tolerance instead of by a rounded sort key: two rows that
	// differ only in numeric formatting must pair regardless of order. A greedy
	// first match can strand a later row when an early row matches several
	// references, so use augmenting paths to find a complete pairing.
	compat := queryRowPairs(wantRows, got)
	matchWant, matchedGot := queryMatchRows(compat, len(wantRows))

	var deltas []string

	for gi := range got {
		if matchedGot[gi] || len(deltas) >= maxDeltas {
			continue
		}

		deltas = append(deltas, fmt.Sprintf("extra, got=%v", got[gi]))
	}

	for wi := range wantRows {
		if matchWant[wi] >= 0 || len(deltas) >= maxDeltas {
			continue
		}

		deltas = append(deltas, fmt.Sprintf("missing, want=%v", wantRows[wi]))
	}

	status := "ok"
	if len(deltas) > 0 || len(got) != len(wantRows) {
		status = "diff"
	}

	return compareResult{query: query, status: status, gotRows: len(got), wantRows: len(wantRows), deltas: deltas}
}

func queryRowPairs(want, got [][]string) [][]int {
	compat := make([][]int, len(got))

	for gi := range got {
		for wi := range want {
			if len(cellDeltas(0, got[gi], want[wi])) == 0 {
				compat[gi] = append(compat[gi], wi)
			}
		}
	}

	return compat
}

func queryMatchRows(compat [][]int, wantCount int) (matchWant []int, matchedGot []bool) {
	matchWant = make([]int, wantCount)
	for i := range matchWant {
		matchWant[i] = -1
	}

	matchedGot = make([]bool, len(compat))

	for gi := range compat {
		seen := make([]bool, wantCount)
		matchedGot[gi] = queryAugment(compat, gi, matchWant, seen)
	}

	return matchWant, matchedGot
}

func queryAugment(compat [][]int, gi int, matchWant []int, seen []bool) bool {
	for _, wi := range compat[gi] {
		if seen[wi] {
			continue
		}

		seen[wi] = true

		if matchWant[wi] < 0 || queryAugment(compat, matchWant[wi], matchWant, seen) {
			matchWant[wi] = gi

			return true
		}
	}

	return false
}

// cellDeltas compares the cells of one matched row and returns the first
// mismatch description (empty if all cells match).
func cellDeltas(i int, g, w []string) []string {
	colBudget := max(len(g), len(w))
	for c := range colBudget {
		gc, wc := "", ""
		if c < len(g) {
			gc = g[c]
		}

		if c < len(w) {
			wc = w[c]
		}

		if !cellsMatch(gc, wc) {
			return []string{fmt.Sprintf("row %d col %d: got=%s want=%s", i, c, gc, wc)}
		}
	}

	return nil
}

func answerValidationSupported(dt bench.DriverTypeName) bool {
	switch dt {
	case bench.DriverPostgres, bench.DriverMySQL, bench.DriverTiDB, bench.DriverYugabyte, bench.DriverYDB,
		bench.DriverTrino, bench.DriverImpala:
		return true
	default:
		return false
	}
}

func validationIsolation(dt bench.DriverTypeName) bench.TxIsolationName {
	if dt == bench.DriverYDB {
		// YQL query bodies are complete requests; a pinned connection avoids imposing SQL isolation on them.
		return bench.IsoConn
	}

	return bench.IsoReadCommitted
}

// Per-query transactions pin planner/session settings without letting one query
// error abort all following queries. YDB runs its complete YQL requests on a pinned connection.
func validateAnswers(
	ctx context.Context, b *bench.Bench,
	schema, queries *bench.SQL, names []string,
	scaleFactor float64, dt bench.DriverTypeName, force bool,
) validationReport {
	lg := b.Log

	if !answerValidationSupported(dt) {
		reason := fmt.Sprintf("answers_sf1 requires a supported baked query dialect; driverType=%s", dt)
		lg.Info("[tpcds_validate] skipped: " + reason)

		return validationReport{Status: "skipped", Reason: reason, Queries: []validationQuery{}}
	}

	if math.Abs(scaleFactor-1) > 1e-9 && !force {
		const reason = "answers_sf1 is SF=1 only (set VALIDATE_FORCE=1 to run anyway)"
		lg.Info("[tpcds_validate] skipped: " + reason)

		return validationReport{Status: "skipped", Reason: reason, Queries: []validationQuery{}}
	}

	af, err := loadAnswers()
	if err != nil {
		lg.Error(fmt.Sprintf("[tpcds_validate] failed to load answers: %v", err))

		return validationReport{Status: "error", Reason: err.Error(), Queries: []validationQuery{}}
	}

	sets := []string{}
	for _, section := range []string{"set_timeout", "preconfigure_db"} {
		sets = append(sets, schema.Section(section)...)
	}

	iso := validationIsolation(dt)

	results := make([]compareResult, 0, len(names))
	for _, name := range names {
		want, hasWant := af.Answers[name]

		body, ok := queries.Query("", name)
		if !ok {
			results = append(results, compareResult{query: name, status: "skip", reason: "query text missing"})

			continue
		}

		if !hasWant {
			results = append(results, compareResult{query: name, status: "skip", reason: "no reference answer"})

			continue
		}

		var (
			gotRows [][]any
			qerr    error
		)

		txErr := b.BeginTx(ctx, bench.BeginOpts{Isolation: iso, Name: "tpcds_validate"}, func(tx *bench.Tx) error {
			for _, set := range sets {
				_ = tx.Exec(ctx, set, nil) // best-effort; a failed SET must not abort
			}

			gotRows, qerr = tx.RawRows(ctx, body, nil)

			return qerr
		})
		if txErr != nil {
			results = append(results, compareResult{
				query: name, status: "error",
				wantRows: len(want.Rows), errMsg: txErr.Error(),
			})

			continue
		}

		results = append(results, compareQuery(name, sortedRows(gotRows), want))
	}

	logSummary(b, results)

	return newValidationReport(results)
}

func newValidationReport(results []compareResult) validationReport {
	validation := validationReport{
		Status: "ok", Queries: make([]validationQuery, 0, len(results)),
		Totals: validationTotals{Total: len(results)},
	}
	for _, result := range results {
		query := validationQuery{
			Query: result.query, Status: result.status, ActualRows: result.gotRows,
			ExpectedRows: result.wantRows, Mismatches: slices.Clone(result.deltas),
			Reason: result.reason, Error: result.errMsg,
		}
		switch result.status {
		case "ok":
			validation.Totals.OK++
		case "diff":
			validation.Totals.Diff++
		case "skip":
			validation.Totals.Skipped++
		case "error":
			validation.Totals.Error++
		}

		validation.Queries = append(validation.Queries, query)
	}

	switch {
	case validation.Totals.Diff > 0 || validation.Totals.Error > 0:
		validation.Status = "failed"
		validation.Reason = qualificationWarning
	case validation.Totals.OK == 0:
		validation.Status = "skipped"
	}

	return validation
}

func logSummary(b *bench.Bench, results []compareResult) {
	var ok, mismatch, skipped, errN int

	lines := []string{"===== TPC-DS query validation vs answers_sf1.json ====="}

	for _, r := range results {
		switch r.status {
		case "ok":
			ok++

			lines = append(lines, fmt.Sprintf("  %-12s: OK      rows=%d", r.query, r.gotRows))
		case "diff":
			mismatch++

			preview := strings.Join(r.deltas[:min(3, len(r.deltas))], "; ")
			if len(r.deltas) > 3 {
				preview += " …"
			}

			lines = append(lines, fmt.Sprintf("  %-12s: DIFF    rows=%d/%d  %s", r.query, r.gotRows, r.wantRows, preview))
		case "skip":
			skipped++

			lines = append(lines, fmt.Sprintf("  %-12s: SKIP    %s", r.query, r.reason))
		case "error":
			errN++

			lines = append(lines, fmt.Sprintf("  %-12s: ERROR   %s", r.query, r.errMsg))
		}
	}

	lines = append(lines, fmt.Sprintf(
		"  total=%d  ok=%d  diff=%d  skipped=%d  error=%d",
		len(results), ok, mismatch, skipped, errN),
	)
	b.Log.Info(strings.Join(lines, "\n"))

	if mismatch > 0 || errN > 0 {
		b.Log.Warn(qualificationWarning)
	}
}
