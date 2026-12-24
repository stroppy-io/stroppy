package sqldriver

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.uber.org/zap"

	"github.com/stroppy-io/stroppy/v6/pkg/driver"
	"github.com/stroppy-io/stroppy/v6/pkg/driver/sqldriver/queries"
	"github.com/stroppy-io/stroppy/v6/pkg/driver/stats"
)

var (
	ErrMissedArgument = errors.New("missed arguments present")
	ErrExtraArgument  = errors.New("extra arguments provided")
	// Match named :parameter tokens at SQL boundaries.
	argsRe = regexp.MustCompile(`(\s|^|\()(:[a-zA-Z0-9_]+)(\s|$|;|::|,|\))`)
)

// parsedQuery is the dialect-specific, value-independent decomposition of a SQL template.
// It is computed once per unique (dialect, sqlStr) pair and reused across all calls.
type parsedQuery struct {
	processedSQL   string
	argOrder       []string            // positional slot → arg name; may repeat when dedup=false
	referencedArgs map[string]struct{} // unique set of arg names for extra-arg detection
}

type sqlCacheKey struct {
	placeholder string
	sql         string
	deduplicate bool
}

// sqlCache stores *parsedQuery values keyed by dialect syntax and SQL text.
// sync.Map is used because the load-test workload is read-heavy after warmup.
var (
	sqlCache     sync.Map
	sqlCacheSize atomic.Int32
)

const sqlCacheMaxSize = 1000

// lookupOrParse returns the cached parsedQuery for the given (dialect, sql) pair,
// parsing and caching it on the first call. New entries are rejected once the
// cache reaches sqlCacheMaxSize to guard against unbounded growth from
// dynamically constructed SQL strings.
func lookupOrParse(dialect queries.Dialect, sqlStr string) *parsedQuery {
	key := sqlCacheKey{dialect.Placeholder(0), sqlStr, dialect.Deduplicate()}

	if v, ok := sqlCache.Load(key); ok {
		return v.(*parsedQuery) //nolint:errcheck,forcetypeassert // map stores only *parsedQuery values
	}

	return cacheParsedQuery(key, dialect)
}

func cacheParsedQuery(key sqlCacheKey, dialect queries.Dialect) *parsedQuery {
	pq := parseQueryTemplate(dialect, key.sql)

	if sqlCacheSize.Load() < sqlCacheMaxSize {
		if cached, loaded := sqlCache.LoadOrStore(key, pq); loaded {
			return cached.(*parsedQuery) //nolint:errcheck,forcetypeassert // map stores only *parsedQuery values
		}

		sqlCacheSize.Add(1)
	}

	return pq
}

// parseQueryTemplate runs the expensive parse phase: regex + string building.
// The result is dialect-specific but value-independent and safe to cache.
func parseQueryTemplate(dialect queries.Dialect, sqlStr string) *parsedQuery {
	dedup := dialect.Deduplicate()
	seenArgs := make(map[string]int) // argName → first paramCounter assigned
	referencedArgs := make(map[string]struct{})

	var argOrder []string

	var sb strings.Builder

	lastIndex := 0
	paramCounter := 0

	for _, match := range argsRe.FindAllStringSubmatchIndex(maskSQLForArgs(sqlStr), -1) {
		fullEnd := match[1]
		argStart, argEnd := match[4], match[5]

		argName := sqlStr[argStart+1 : argEnd] // strip leading ":"

		sb.WriteString(sqlStr[lastIndex:argStart])

		idx, seen := seenArgs[argName]
		if dedup && seen {
			sb.WriteString(dialect.Placeholder(idx))
		} else {
			sb.WriteString(dialect.Placeholder(paramCounter))
			seenArgs[argName] = paramCounter
			argOrder = append(argOrder, argName)
			paramCounter++
		}

		referencedArgs[argName] = struct{}{}

		sb.WriteString(sqlStr[argEnd:fullEnd])
		lastIndex = fullEnd
	}

	sb.WriteString(sqlStr[lastIndex:])

	return &parsedQuery{
		processedSQL:   sb.String(),
		argOrder:       argOrder,
		referencedArgs: referencedArgs,
	}
}

// maskSQLForArgs replaces comments and quoted literals with non-whitespace
// sentinel bytes so parameter matching ignores colons inside them while keeping
// all outside byte offsets and SQL boundaries unchanged.
func maskSQLForArgs(sqlStr string) string {
	masked := []byte(sqlStr)

	for i := 0; i < len(masked); {
		if end, ok := maskSQLCommentOrLiteral(masked, sqlStr, i); ok {
			i = end

			continue
		}

		i++
	}

	return string(masked)
}

const commentDelimiterLen = 2

func maskSQLCommentOrLiteral(masked []byte, sqlStr string, i int) (int, bool) {
	switch masked[i] {
	case '\'', '"', '`':
		end := quotedSQLForArgs(masked, i, masked[i])
		maskSQLRegion(masked, i, end)

		return end, true
	case '-':
		if i+1 < len(masked) && masked[i+1] == '-' {
			end := len(masked)
			if newline := strings.IndexByte(sqlStr[i:], '\n'); newline >= 0 {
				end = i + newline
			}

			maskSQLRegion(masked, i, end)

			return end, true
		}
	case '/':
		if i+1 < len(masked) && masked[i+1] == '*' {
			end := len(masked)
			if closeComment := strings.Index(sqlStr[i+commentDelimiterLen:], "*/"); closeComment >= 0 {
				end = i + commentDelimiterLen + closeComment + commentDelimiterLen
			}

			maskSQLRegion(masked, i, end)

			return end, true
		}
	}

	return i, false
}

func maskSQLRegion(masked []byte, start, end int) {
	for i := start; i < end; i++ {
		if masked[i] != '\n' && masked[i] != '\r' {
			masked[i] = 'x'
		}
	}
}

func quotedSQLForArgs(sqlStr []byte, start int, quote byte) int {
	for i := start + 1; i < len(sqlStr); i++ {
		if sqlStr[i] != quote {
			continue
		}

		if i+1 < len(sqlStr) && sqlStr[i+1] == quote {
			i++

			continue
		}

		return i + 1
	}

	return len(sqlStr)
}

// ReferencedArgs uses the same parameter-token rules as ProcessArgs so callers
// can adapt shared parameter sets without hiding missing bindings.
func ReferencedArgs(sqlStr string, args map[string]any) map[string]any {
	filtered := make(map[string]any)

	for _, match := range argsRe.FindAllStringSubmatch(maskSQLForArgs(sqlStr), -1) {
		name := match[2][1:]
		if value, ok := args[name]; ok {
			filtered[name] = value
		}
	}

	return filtered
}

// StatementTimeout returns a child context bounded by timeout, or ctx unchanged
// (with a no-op cancel) when timeout is non-positive. Callers release the child
// once the statement and any result-row iteration complete.
func StatementTimeout(ctx context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	if timeout <= 0 {
		return ctx, func() {}
	}

	return context.WithTimeout(ctx, timeout)
}

type cancelRows struct {
	driver.Rows
	cancel context.CancelFunc
	once   sync.Once
}

func (r *cancelRows) Next() bool {
	next := r.Rows.Next()
	if !next {
		r.release()
	}

	return next
}

func (r *cancelRows) ReadAll(limit int) [][]any {
	defer r.release()

	return r.Rows.ReadAll(limit)
}

func (r *cancelRows) Close() error {
	defer r.release()

	return r.Rows.Close()
}

func (r *cancelRows) release() {
	r.once.Do(r.cancel)
}

// RunQuery executes sql with named :arg placeholders and returns rows cursor.
// timeout > 0 bounds the single statement: every call derives a child context
// so the deadline applies per statement rather than to an entire query suite,
// and a dialect-provided server-side hint (MySQL MAX_EXECUTION_TIME) bounds the
// backend where client-side cancellation alone would not keep the pooled
// connection reusable.
func RunQuery[R any](
	ctx context.Context,
	db QueryContext[R],
	wrapRows func(R) driver.Rows,
	dialect queries.Dialect,
	lg *zap.Logger,
	sqlStr string,
	args map[string]any,
	timeout time.Duration,
) (*driver.QueryResult, error) {
	return runQuery(ctx, db, wrapRows, dialect, lg, sqlStr, args, timeout, nil)
}

func runQuery[R any](
	ctx context.Context,
	db QueryContext[R],
	wrapRows func(R) driver.Rows,
	dialect queries.Dialect,
	lg *zap.Logger,
	sqlStr string,
	args map[string]any,
	timeout time.Duration,
	buffer *[]any,
) (*driver.QueryResult, error) {
	var destination []any
	if buffer != nil {
		destination = *buffer
	}

	processedSQL, argsArr, err := ProcessArgsInto(dialect, sqlStr, args, destination)
	if buffer != nil && argsArr != nil {
		*buffer = argsArr
	}

	if err != nil {
		if errors.Is(err, ErrExtraArgument) {
			lg.Warn("unused query arguments ignored; query execution continues", zap.Error(err), zap.String("sql", sqlStr))
		} else {
			lg.Error("arguments processing error", zap.String("sql", sqlStr), zap.Error(err))

			return nil, fmt.Errorf("arguments processing error: %w", err)
		}
	}

	hintedSQL, serverTimeoutActive := dialect.StatementTimeoutHint(processedSQL, timeout)

	deadline := timeout
	if serverTimeoutActive {
		deadline = dialect.StatementDeadline(timeout)
	}

	queryCtx, cancel := StatementTimeout(ctx, deadline)

	start := time.Now()
	rawRows, err := db.QueryContext(queryCtx, hintedSQL, argsArr...)
	elapsed := time.Since(start)

	if err != nil {
		cancel()

		return nil, fmt.Errorf("failed to execute sql: %w", err)
	}

	rows := wrapRows(rawRows)
	if rows != nil {
		if rowsErr := rows.Err(); rowsErr != nil {
			_ = rows.Close()

			cancel()

			return nil, fmt.Errorf("failed to execute sql: %w", rowsErr)
		}
	}

	if timeout > 0 && rows != nil {
		rows = &cancelRows{Rows: rows, cancel: cancel}
	} else {
		cancel()
	}

	result := &struct {
		driver.QueryResult
		stats stats.Query
	}{stats: stats.Query{Elapsed: elapsed}}
	result.Stats = &result.stats
	result.Rows = rows

	return &result.QueryResult, nil
}

// ProcessArgs takes sql which contains ":arg" marks and args map "arg" -> value.
// It returns sql where all marks are replaced with dialect-specific placeholders,
// and an array of any containing the arguments in the right order.
// When dialect.Deduplicate() is true, repeated named parameters share a single
// positional placeholder (e.g. pgx's $1 back-references).
//
// The regex + string-building parse phase is cached per (dialect, sqlStr) pair
// so that repeated calls with the same template pay only a map lookup.
func ProcessArgs(
	dialect queries.Dialect, sqlStr string, args map[string]any,
) (newSQL string, argsArr []any, err error) {
	return ProcessArgsInto(dialect, sqlStr, args, nil)
}

func argumentDestination(destination []any, size int) []any {
	if size == 0 {
		return nil
	}

	if cap(destination) < size {
		return make([]any, size)
	}

	destination = destination[:size]
	clear(destination)

	return destination
}

// ProcessArgsInto reuses caller-owned storage. The caller must not refill it
// until the previous query has finished consuming all arguments and rows.
func ProcessArgsInto(
	dialect queries.Dialect, sqlStr string, args map[string]any, destination []any,
) (newSQL string, argsArr []any, err error) {
	if len(args) == 0 && !strings.Contains(sqlStr, ":") {
		return sqlStr, nil, nil
	}

	pq := lookupOrParse(dialect, sqlStr)

	argsSlice := argumentDestination(destination, len(pq.argOrder))

	var missedArgs []string

	for i, name := range pq.argOrder {
		val, ok := args[name]
		if !ok {
			if !slices.Contains(missedArgs, name) {
				missedArgs = append(missedArgs, name)
			}

			continue
		}

		conv, convErr := dialect.Convert(val)
		if convErr != nil {
			clear(argsSlice)

			return "", nil, fmt.Errorf("dialect convert arg %q: %w", name, convErr)
		}

		argsSlice[i] = conv
	}

	if len(missedArgs) > 0 {
		clear(argsSlice)

		return "", nil, fmt.Errorf("%w: [%s]", ErrMissedArgument, strings.Join(missedArgs, ", "))
	}

	// args supplied by the caller but never referenced in the SQL
	if len(args) > len(pq.referencedArgs) {
		var diff []string

		for k := range args {
			if _, ok := pq.referencedArgs[k]; !ok {
				diff = append(diff, k)
			}
		}

		sort.Strings(diff)

		return pq.processedSQL, argsSlice, fmt.Errorf(
			"%w: [%s]",
			ErrExtraArgument,
			strings.Join(diff, ", "),
		)
	}

	return pq.processedSQL, argsSlice, nil
}
