package tpcds

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/stroppy-io/stroppy/v6/pkg/bench"
)

var (
	errMaintenanceState = errors.New("tpcds: refresh state mismatch or incomplete prior set; reload or reconcile")
	errMaintenanceSQL   = errors.New("tpcds: missing maintenance SQL")
	errMaintenanceRange = errors.New("tpcds: malformed refresh delete range")
	errStagingRows      = errors.New("tpcds: staging row count mismatch")
)

const maintenanceReadState = "SELECT scale_factor,next_set,active_set " +
	"FROM stroppy_tpcds_refresh WHERE id=1 FOR UPDATE"

// Trino and Impala commit each statement, so SELECT ... FOR UPDATE is not used.
const engineMaintenanceReadState = "SELECT scale_factor,next_set,active_set " +
	"FROM stroppy_tpcds_refresh WHERE id=1"

// engineMaintenance reports whether maintenance runs against a query engine
// instead of a transaction-capable SQL driver.
func engineMaintenance(dt bench.DriverTypeName) bool {
	return dt == bench.DriverTrino || dt == bench.DriverImpala
}

// engineMaintenanceDDL creates the refresh marker in the engine's catalog.
// The marker is updated like the pg one, but each engine statement commits
// separately; a failed growth attempt still leaves the marker at the last set.
func (w *workload) engineMaintenanceDDL() string {
	switch w.driver {
	case bench.DriverTrino:
		return "CREATE TABLE IF NOT EXISTS stroppy_tpcds_refresh (" +
			"id INTEGER, scale_factor VARCHAR, next_set BIGINT, active_set BIGINT) " +
			"WITH (format = 'PARQUET', format_version = 2)"
	case bench.DriverImpala:
		return "CREATE TABLE IF NOT EXISTS stroppy_tpcds_refresh (" +
			"id INT, scale_factor STRING, next_set BIGINT, active_set BIGINT) " +
			"STORED AS ICEBERG TBLPROPERTIES('format-version'='2')"
	default:
		return ""
	}
}

type maintenanceFunction struct {
	name    string
	table   string
	sources []string
}

var maintenanceFunctions = []maintenanceFunction{
	{"DF_CS", "catalog_sales", nil},
	{"DF_SS", "store_sales", nil},
	{"DF_WS", "web_sales", nil},
	{"DF_I", "inventory", nil},
	{"LF_CS", "catalog_sales", []string{"s_catalog_order", "s_catalog_order_lineitem"}},
	{"LF_CR", "catalog_returns", []string{"s_catalog_returns"}},
	{"LF_SS", "store_sales", []string{"s_purchase", "s_purchase_lineitem"}},
	{"LF_SR", "store_returns", []string{"s_store_returns"}},
	{"LF_WS", "web_sales", []string{"s_web_order", "s_web_order_lineitem"}},
	{"LF_WR", "web_returns", []string{"s_web_returns"}},
	{"LF_I", "inventory", []string{"s_inventory"}},
}

type maintenanceAttempt struct {
	Set      int64   `json:"set"`
	Function string  `json:"function"`
	Rows     int64   `json:"committed_rows"`
	Seconds  float64 `json:"seconds"`
	Status   string  `json:"status"`
	Error    string  `json:"error,omitempty"`
}

func (w *workload) initializeMaintenance(ctx context.Context, b *bench.Bench) error {
	if engineMaintenance(w.driver) {
		return w.initializeEngineMaintenance(ctx, b)
	}

	session, err := b.Session(ctx)
	if err != nil {
		return err
	}

	if err := session.Exec(ctx, `CREATE TABLE IF NOT EXISTS stroppy_tpcds_refresh (
 id INTEGER PRIMARY KEY, scale_factor VARCHAR(32) NOT NULL,
 next_set BIGINT NOT NULL, active_set BIGINT NOT NULL)`, nil); err != nil {
		return err
	}

	return session.BeginTx(ctx, bench.BeginOpts{Isolation: bench.IsoReadCommitted}, func(tx *bench.Tx) error {
		rows, err := tx.RawRows(ctx, maintenanceReadState, nil)
		if err != nil {
			return err
		}

		if len(rows) == 0 {
			if w.benchmark.FirstSet != 1 {
				return errMaintenanceState
			}

			return tx.Exec(ctx, "INSERT INTO stroppy_tpcds_refresh VALUES (1, :scale, 1, 0)",
				map[string]any{"scale": strconv.FormatFloat(w.scaleFactor, 'g', -1, 64)})
		}

		return w.checkMaintenanceRow(rows[0], w.benchmark.FirstSet)
	})
}

func (w *workload) checkMaintenanceRow(row []any, set int64) error {
	if len(row) != 3 {
		return errMaintenanceState
	}

	scale, err := strconv.ParseFloat(fmt.Sprint(row[0]), 64)
	if err != nil || scale != w.scaleFactor || fmt.Sprint(row[1]) != strconv.FormatInt(set, 10) ||
		fmt.Sprint(row[2]) != "0" {
		return errMaintenanceState
	}

	return nil
}

func (w *workload) initializeEngineMaintenance(ctx context.Context, b *bench.Bench) error {
	if err := b.Exec(ctx, w.engineMaintenanceDDL(), nil); err != nil {
		return fmt.Errorf("create maintenance marker: %w", err)
	}

	if err := w.refreshEngine(ctx, b, "stroppy_tpcds_refresh"); err != nil {
		return fmt.Errorf("refresh maintenance marker: %w", err)
	}

	row, err := b.QueryRow(ctx, engineMaintenanceReadState, nil)
	if err != nil && !errors.Is(err, bench.ErrNoRows) {
		return err
	}

	if errors.Is(err, bench.ErrNoRows) {
		if w.benchmark.FirstSet != 1 {
			return errMaintenanceState
		}

		scale := escapeSQLLiteral(strconv.FormatFloat(w.scaleFactor, 'g', -1, 64))

		if err := b.Exec(ctx, fmt.Sprintf(
			"INSERT INTO stroppy_tpcds_refresh VALUES (1, '%s', %d, 0)", scale, w.benchmark.FirstSet), nil); err != nil {
			return err
		}

		if err := w.refreshEngine(ctx, b, "stroppy_tpcds_refresh"); err != nil {
			return err
		}

		return nil
	}

	return w.checkMaintenanceRow(row.Values(), w.benchmark.FirstSet)
}

func (w *workload) claimMaintenanceEngine(ctx context.Context, b *bench.Bench, set int64) error {
	if err := w.refreshEngine(ctx, b, "stroppy_tpcds_refresh"); err != nil {
		return err
	}

	row, err := b.QueryRow(ctx, engineMaintenanceReadState, nil)
	if err != nil {
		return err
	}

	if err := w.checkMaintenanceRow(row.Values(), set); err != nil {
		return err
	}

	if err := b.Exec(ctx, fmt.Sprintf(
		"UPDATE stroppy_tpcds_refresh SET active_set = %d WHERE id=1", set), nil); err != nil {
		return err
	}

	return w.refreshEngine(ctx, b, "stroppy_tpcds_refresh")
}

// engineLoadBatch bounds one staging INSERT. Engine DML commits per statement,
// so a small batch turns a refresh set into hundreds of catalog snapshots.
const engineLoadBatch = 10000

// engineSQLChars leaves room under Trino's default query.max-length of 1,000,000.
const engineSQLChars = 900_000

// engineCatalogWait bounds the catalog propagation delay after Impala DDL/DML.
const engineCatalogWait = 5 * time.Minute

const engineLoadCommitWait = 5 * time.Minute

// refreshEngine waits for catalogd to observe a table name before the next
// statement. A successful REFRESH does not show that the table exists yet, so
// the sleep covers the catalog version handoff.
func (w *workload) refreshEngine(ctx context.Context, b *bench.Bench, table string) error {
	if w.driver != bench.DriverImpala {
		return nil
	}

	return refreshUntil(ctx, engineCatalogWait, func() error { return b.Exec(ctx, "REFRESH "+table, nil) })
}

func (w *workload) execEngineRetry(ctx context.Context, b *bench.Bench, sql string) error {
	var err error
	for range 5 {
		if err = b.Exec(ctx, sql, nil); err == nil {
			return nil
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(300 * time.Millisecond):
		}
	}

	return err
}

func refreshUntil(ctx context.Context, timeout time.Duration, refresh func() error) error {
	deadline := time.Now().Add(timeout)

	var err error
	for {
		if err = refresh(); err == nil {
			// Give catalogd a moment to publish the table or snapshot.
			time.Sleep(250 * time.Millisecond)

			return nil
		}

		if time.Now().After(deadline) {
			return err
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
}

func escapeSQLLiteral(value string) string {
	return strings.ReplaceAll(value, "'", "''")
}

func (w *workload) claimMaintenance(ctx context.Context, session *bench.Session, set int64) error {
	return session.BeginTx(ctx, bench.BeginOpts{Isolation: bench.IsoReadCommitted}, func(tx *bench.Tx) error {
		rows, err := tx.RawRows(ctx, maintenanceReadState, nil)
		if err != nil {
			return err
		}

		if len(rows) != 1 {
			return errMaintenanceState
		}

		if err := w.checkMaintenanceRow(rows[0], set); err != nil {
			return err
		}

		return tx.Exec(ctx, "UPDATE stroppy_tpcds_refresh SET active_set = :set WHERE id=1", map[string]any{"set": set})
	})
}

func (w *workload) runMaintenance(ctx context.Context, b *bench.Bench, first int64) error {
	if engineMaintenance(w.driver) {
		return w.runEngineMaintenance(ctx, b, first)
	}

	session, err := b.Session(ctx)
	if err != nil {
		return err
	}

	for set := first; set < first+int64(w.streams/2); set++ {
		if err := w.claimMaintenance(ctx, session, set); err != nil {
			return err
		}

		for _, function := range maintenanceFunctions {
			if err := w.runMaintenanceFunction(ctx, session, set, function); err != nil {
				return err
			}

			attempt := w.benchmark.Attempts[len(w.benchmark.Attempts)-1]
			b.Log.Info("maintenance completed", "set", set, "function", function.name,
				"rows", attempt.Rows, "seconds", attempt.Seconds)
		}

		if err := session.BeginTx(ctx, bench.BeginOpts{Isolation: bench.IsoReadCommitted}, func(tx *bench.Tx) error {
			return tx.Exec(ctx, "UPDATE stroppy_tpcds_refresh SET next_set = :next, active_set=0 "+
				"WHERE id=1 AND active_set = :set", map[string]any{"set": set, "next": set + 1})
		}); err != nil {
			w.benchmark.NextSet = 0

			return err
		}

		w.benchmark.NextSet = set + 1
	}

	return nil
}

func (w *workload) runEngineMaintenance(ctx context.Context, b *bench.Bench, first int64) error {
	for set := first; set < first+int64(w.streams/2); set++ {
		if err := w.claimMaintenanceEngine(ctx, b, set); err != nil {
			return err
		}

		for _, function := range maintenanceFunctions {
			if err := w.runMaintenanceFunctionEngine(ctx, b, set, function); err != nil {
				return err
			}

			attempt := w.benchmark.Attempts[len(w.benchmark.Attempts)-1]
			b.Log.Info("maintenance completed", "set", set, "function", function.name,
				"rows", attempt.Rows, "seconds", attempt.Seconds)
		}

		if err := b.Exec(ctx, fmt.Sprintf(
			"UPDATE stroppy_tpcds_refresh SET next_set = %d, active_set = 0 "+
				"WHERE id=1 AND active_set = %d", set+1, set), nil); err != nil {
			w.benchmark.NextSet = 0

			return err
		}

		w.benchmark.NextSet = set + 1

		if w.driver == bench.DriverImpala {
			for _, table := range []string{
				"store_sales", "store_returns", "catalog_sales", "catalog_returns",
				"web_sales", "web_returns", "inventory", "stroppy_tpcds_refresh",
			} {
				if err := w.refreshEngine(ctx, b, table); err != nil {
					return fmt.Errorf("refresh %s: %w", table, err)
				}
			}
		}
	}

	return nil
}

func (w *workload) runMaintenanceFunctionEngine(
	ctx context.Context, b *bench.Bench, set int64, function maintenanceFunction,
) error {
	attempt := maintenanceAttempt{Set: set, Function: function.name, Status: "failed"}
	started := time.Now()

	var rows int64

	var err error
	if len(function.sources) == 0 {
		rows, err = w.deleteMaintenanceEngine(ctx, b, set, function.table)
	} else {
		rows, err = w.insertMaintenanceEngine(ctx, b, set, function)
	}

	attempt.Seconds = time.Since(started).Seconds()
	if err == nil {
		attempt.Rows, attempt.Status = rows, "completed"
	} else {
		attempt.Error = err.Error()
	}

	w.benchmark.Attempts = append(w.benchmark.Attempts, attempt)
	if err != nil {
		w.benchmark.NextSet = 0

		return fmt.Errorf("set %d %s: %w", set, function.name, err)
	}

	return nil
}

//nolint:gocognit // staging lifecycle and catalog waits are one linear sequence.
func (w *workload) insertMaintenanceEngine(
	ctx context.Context, b *bench.Bench, set int64, function maintenanceFunction,
) (int64, error) {
	unique := map[string]string{}

	for _, source := range function.sources {
		ddl, found := w.maintenanceSQL.Query("staging", source)
		if !found {
			return 0, fmt.Errorf("%w: staging %s", errMaintenanceSQL, source)
		}

		table := fmt.Sprintf("%s_%d", source, time.Now().UnixNano())
		unique[source] = table
		ddl = strings.Replace(ddl, "CREATE TABLE "+source, "CREATE TABLE "+table, 1)

		if err := b.Exec(ctx, ddl, nil); err != nil {
			return 0, err
		}

		if err := w.refreshEngine(ctx, b, table); err != nil {
			return 0, err
		}

		path := filepath.Join(w.benchmark.directory, strconv.FormatInt(set, 10), source+".dat")

		loaded, err := w.loadMaintenanceEngineFile(ctx, b, table, path, ddl)
		if err != nil {
			return 0, err
		}

		if err := w.refreshEngine(ctx, b, table); err != nil {
			return 0, err
		}

		if err := w.waitEngineRows(ctx, b, table, loaded); err != nil {
			return 0, err
		}
	}

	defer func() {
		for _, table := range unique {
			_ = b.Exec(ctx, "DROP TABLE IF EXISTS "+table, nil)
		}
	}()

	query, found := w.maintenanceSQL.Query(function.name, "rows")
	if !found {
		return 0, fmt.Errorf("%w: %s", errMaintenanceSQL, function.name)
	}

	query = strings.TrimSuffix(strings.TrimSpace(query), ";")

	for source, table := range unique {
		pattern := regexp.MustCompile(`\b` + regexp.QuoteMeta(source) + `\b`)
		query = pattern.ReplaceAllString(query, table)
	}

	query, err := w.castImpalaDecimals(function.table, query)
	if err != nil {
		return 0, err
	}

	rows, err := b.QueryValue[int64](ctx, "SELECT COUNT(*) FROM ("+query+") affected", nil)
	if err != nil {
		return 0, err
	}

	if err := b.Exec(ctx, "INSERT INTO "+function.table+" "+query, nil); err != nil {
		return 0, err
	}

	if err := w.refreshEngine(ctx, b, function.table); err != nil {
		return 0, err
	}

	return rows, nil
}

// castImpalaDecimals makes the TPC-DS maintenance select assignable to
// DECIMAL(38,2) targets. Impala rejects implicit narrowing of wide arithmetic.
func (w *workload) castImpalaDecimals(table, query string) (string, error) {
	if w.driver != bench.DriverImpala {
		return query, nil
	}

	ddl, found := w.schemaSQL.Query("create_schema", table)
	if !found {
		return "", fmt.Errorf("%w: %s", errSchemaDDL, table)
	}

	decimals := decimalColumnNames(ddl)

	selectAt := strings.Index(strings.ToUpper(query), "SELECT ")
	if selectAt < 0 {
		return query, nil
	}

	body := query[selectAt+len("SELECT "):]

	fromAt := selectFromIndex(body)
	if fromAt < 0 {
		return query, nil
	}

	prefix := query[:selectAt+len("SELECT ")]
	items := splitSelectList(body[:fromAt])
	list := make([]string, 0, len(items))

	for _, item := range items {
		expr, alias := splitSelectAlias(item)
		if decimals[strings.ToLower(alias)] {
			expr = "CAST(" + expr + " AS DECIMAL(38,2))"
		}

		list = append(list, expr+" "+alias)
	}

	return prefix + strings.Join(list, ", ") + " " + body[fromAt:], nil
}

func decimalColumnNames(ddl string) map[string]bool {
	open, end := strings.Index(ddl, "("), strings.LastIndex(ddl, ")")
	if open < 0 || end <= open {
		return nil
	}

	quoted := make(map[string]bool)

	for _, part := range splitSelectList(ddl[open+1 : end]) {
		fields := strings.Fields(part)
		if len(fields) < 2 || !strings.HasPrefix(strings.ToUpper(fields[1]), "DECIMAL(") {
			continue
		}

		quoted[strings.ToLower(fields[0])] = true
	}

	return quoted
}

func selectFromIndex(query string) int {
	depth := 0
	upper := strings.ToUpper(query)

	for i := range len(query) {
		switch query[i] {
		case '(':
			depth++
		case ')':
			depth--
		}

		if depth == 0 && i+4 < len(upper) && upper[i:i+4] == "FROM" &&
			(i == 0 || !isSQLIdent(query[i-1])) &&
			(i+4 == len(query) || !isSQLIdent(query[i+4])) {
			return i
		}
	}

	return -1
}

func isSQLIdent(ch byte) bool {
	return ch == '_' || ch >= 'a' && ch <= 'z' || ch >= 'A' && ch <= 'Z' || ch >= '0' && ch <= '9'
}

func splitSelectList(query string) []string {
	var items []string

	depth := 0
	start := 0

	for i := range len(query) {
		switch query[i] {
		case '(':
			depth++
		case ')':
			depth--
		case ',':
			if depth == 0 {
				items = append(items, strings.TrimSpace(query[start:i]))
				start = i + 1
			}
		}
	}

	items = append(items, strings.TrimSpace(query[start:]))

	return items
}

func splitSelectAlias(item string) (expr, alias string) {
	item = strings.TrimSpace(item)

	index := strings.LastIndexAny(item, " \t\n\r")
	if index < 0 {
		return item, item
	}

	alias = strings.TrimSpace(item[index+1:])
	expr = strings.TrimSpace(item[:index])

	if strings.EqualFold(expr, "AS") {
		return expr, alias
	}

	if len(expr) >= 3 && strings.EqualFold(expr[len(expr)-3:], " AS") {
		expr = strings.TrimSpace(expr[:len(expr)-3])
	}

	return expr, alias
}

func (w *workload) waitEngineRows(ctx context.Context, b *bench.Bench, table string, expected int64) error {
	deadline := time.Now().Add(engineLoadCommitWait)

	for {
		count, err := b.QueryValue[int64](ctx, "SELECT COUNT(*) FROM "+table, nil)
		if err == nil && count == expected {
			return nil
		}

		if time.Now().After(deadline) {
			return fmt.Errorf("%w: table %s rows: got %d, want %d", errStagingRows, table, count, expected)
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
}

func (w *workload) runMaintenanceFunction(
	ctx context.Context, session *bench.Session, set int64, function maintenanceFunction,
) error {
	attempt := maintenanceAttempt{Set: set, Function: function.name, Status: "failed"}
	started := time.Now()

	var rows int64

	err := session.BeginTx(ctx, bench.BeginOpts{Isolation: bench.IsoReadCommitted, Name: function.name},
		func(tx *bench.Tx) error {
			var err error
			if len(function.sources) == 0 {
				rows, err = w.deleteMaintenance(ctx, tx, set, function.table)
			} else {
				rows, err = w.insertMaintenance(ctx, tx, set, function)
			}

			return err
		})

	attempt.Seconds = time.Since(started).Seconds()
	if err == nil {
		attempt.Rows, attempt.Status = rows, "completed"
	} else {
		attempt.Error = err.Error()
	}

	w.benchmark.Attempts = append(w.benchmark.Attempts, attempt)
	if err != nil {
		w.benchmark.NextSet = 0

		return fmt.Errorf("set %d %s: %w", set, function.name, err)
	}

	return nil
}

func (w *workload) deleteMaintenanceEngine(
	ctx context.Context, b *bench.Bench, set int64, table string,
) (int64, error) {
	file := "delete"
	if table == "inventory" {
		file = "inventory_delete"
	}

	ranges, err := os.Open(filepath.Join(w.benchmark.directory, strconv.FormatInt(set, 10), file+".dat"))
	if err != nil {
		return 0, err
	}
	defer ranges.Close()

	scanner := bufio.NewScanner(ranges)

	var total int64

	for scanner.Scan() {
		parts := strings.Split(scanner.Text(), "|")
		if len(parts) != 3 {
			return 0, errMaintenanceRange
		}

		statements, err := w.engineDeleteStatements(table, parts[:2])
		if err != nil {
			return 0, err
		}

		for _, statement := range statements {
			count, err := b.QueryValue[int64](ctx, statement.countSQL, nil)
			if err != nil {
				return 0, err
			}

			if err := b.Exec(ctx, statement.deleteSQL, nil); err != nil {
				return 0, err
			}

			total += count
		}
	}

	if err := scanner.Err(); err != nil {
		return 0, err
	}

	if err := w.refreshEngine(ctx, b, table); err != nil {
		return 0, err
	}

	if table != "inventory" {
		if err := w.refreshEngine(ctx, b, strings.Replace(table, "sales", "returns", 1)); err != nil {
			return 0, err
		}
	}

	return total, nil
}

type engineDelete struct {
	deleteSQL, countSQL string
}

func (w *workload) engineDeleteStatements(table string, dates []string) ([]engineDelete, error) {
	first, last := dates[0], dates[1]
	if first > last {
		first, last = last, first
	}

	for _, date := range dates {
		if _, err := time.Parse("2006-01-02", date); err != nil {
			return nil, err
		}
	}

	dateRange := "d_date BETWEEN DATE '" + first + "' AND DATE '" + last + "'"
	if w.driver == bench.DriverImpala {
		dateRange = "d_date BETWEEN CAST('" + first + "' AS DATE) AND CAST('" + last + "' AS DATE)"
	}

	if table == "inventory" {
		where := "inv_date_sk IN (SELECT d_date_sk FROM date_dim WHERE " + dateRange + ")"

		return []engineDelete{{"DELETE FROM inventory WHERE " + where, "SELECT COUNT(*) FROM inventory WHERE " + where}}, nil
	}

	prefix := map[string]string{"store_sales": "ss", "catalog_sales": "cs", "web_sales": "ws"}[table]
	returns := strings.Replace(table, "sales", "returns", 1)
	returnPrefix := prefix[:1] + "r"

	key := "order_number"
	if prefix == "ss" {
		key = "ticket_number"
	}

	sales := prefix + "_sold_date_sk"
	where := "EXISTS (SELECT 1 FROM " + table + " WHERE " +
		prefix + "_" + key + "=" + returnPrefix + "_" + key + " AND " +
		prefix + "_item_sk=" + returnPrefix + "_item_sk AND " +
		sales + " IN (SELECT d_date_sk FROM date_dim WHERE " + dateRange + "))"

	returnsDelete := "DELETE FROM " + returns + " WHERE " + where
	returnsCount := "SELECT COUNT(*) FROM " + returns + " WHERE " + where

	salesWhere := sales + " IN (SELECT d_date_sk FROM date_dim WHERE " + dateRange + ")"
	salesDelete := "DELETE FROM " + table + " WHERE " + salesWhere
	salesCount := "SELECT COUNT(*) FROM " + table + " WHERE " + salesWhere

	return []engineDelete{
		{returnsDelete, returnsCount},
		{salesDelete, salesCount},
	}, nil
}

//nolint:gocognit // row parsing mirrors the source flat-file format.
func (w *workload) loadMaintenanceEngineFile(
	ctx context.Context, b *bench.Bench, table, path, ddl string,
) (count int64, err error) {
	file, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer func() { err = errors.Join(err, file.Close()) }()

	quoted := stagingQuotedColumns(ddl)
	scanner := bufio.NewScanner(file)

	var (
		values     []string
		batchChars int
	)

	flush := func() error {
		if len(values) == 0 {
			return nil
		}

		if err := b.Exec(ctx, "INSERT INTO "+table+" VALUES "+strings.Join(values, ", "), nil); err != nil {
			return err
		}

		values = nil
		batchChars = 0

		return nil
	}

	for scanner.Scan() {
		if err := ctx.Err(); err != nil {
			return 0, err
		}

		columns := strings.Split(strings.TrimSuffix(scanner.Text(), "|"), "|")
		if len(columns) != len(quoted) {
			return 0, fmt.Errorf("%w: %s row has %d columns, expected %d",
				errMaintenanceSQL, table, len(columns), len(quoted))
		}

		cells := make([]string, len(columns))

		for i, value := range columns {
			switch {
			case value == "":
				cells[i] = "NULL"
			case quoted[i]:
				cells[i] = "'" + escapeSQLLiteral(value) + "'"
			default:
				cells[i] = value
			}
		}

		row := "(" + strings.Join(cells, ", ") + ")"
		if batchChars > 0 && batchChars+len(row) > engineSQLChars {
			if err := flush(); err != nil {
				return 0, err
			}
		}

		values = append(values, row)
		batchChars += len(row)
		count++

		if len(values) == engineLoadBatch {
			if err := flush(); err != nil {
				return 0, err
			}
		}
	}

	if err := scanner.Err(); err != nil {
		return 0, err
	}

	return count, flush()
}

// stagingQuotedColumns returns which staging columns need SQL string quoting.
func stagingQuotedColumns(ddl string) []bool {
	open, end := strings.Index(ddl, "("), strings.LastIndex(ddl, ")")
	if open < 0 || end <= open {
		return nil
	}

	body := ddl[open+1 : end]

	var quoted []bool

	depth := 0
	start := 0

	add := func(part string) {
		fields := strings.Fields(part)
		if len(fields) < 2 {
			return
		}

		kind := strings.ToLower(fields[1])
		quoted = append(quoted, strings.HasPrefix(kind, "char") ||
			strings.HasPrefix(kind, "varchar") || strings.HasPrefix(kind, "string"))
	}

	for i, ch := range body {
		switch ch {
		case '(':
			depth++
		case ')':
			depth--
		case ',':
			if depth == 0 {
				add(body[start:i])
				start = i + 1
			}
		}
	}

	add(body[start:])

	return quoted
}

func (w *workload) insertMaintenance(
	ctx context.Context, tx *bench.Tx, set int64, function maintenanceFunction,
) (int64, error) {
	for _, source := range function.sources {
		ddl, found := w.maintenanceSQL.Query("staging", source)
		if !found {
			return 0, fmt.Errorf("%w: staging %s", errMaintenanceSQL, source)
		}

		if err := tx.Exec(ctx, ddl, nil); err != nil {
			return 0, err
		}

		path := filepath.Join(w.benchmark.directory, strconv.FormatInt(set, 10), source+".dat")
		if err := loadMaintenanceFile(ctx, tx, source, path); err != nil {
			return 0, err
		}
	}

	query, found := w.maintenanceSQL.Query(function.name, "rows")
	if !found {
		return 0, fmt.Errorf("%w: %s", errMaintenanceSQL, function.name)
	}

	if w.driver == bench.DriverMySQL {
		query = strings.ReplaceAll(query, " AS integer)", " AS SIGNED)")
	}

	rows, err := w.maintenanceAffected(ctx, tx, "INSERT INTO "+function.table+" "+query)
	if err != nil {
		return 0, err
	}

	for _, source := range function.sources {
		drop := "DROP TABLE "
		if w.driver == bench.DriverMySQL {
			drop = "DROP TEMPORARY TABLE "
		}

		if err := tx.Exec(ctx, drop+source, nil); err != nil {
			return 0, err
		}
	}

	return rows, nil
}

func (w *workload) maintenanceAffected(ctx context.Context, tx *bench.Tx, statement string) (int64, error) {
	statement = strings.TrimSuffix(strings.TrimSpace(statement), ";")
	if w.driver == bench.DriverMySQL {
		if err := tx.Exec(ctx, statement, nil); err != nil {
			return 0, err
		}

		return tx.QueryValue[int64](ctx, "SELECT ROW_COUNT()", nil)
	}

	if w.sqlDialect == "gp" {
		return maintenanceMPPAffected(ctx, tx, statement)
	}

	return tx.QueryValue[int64](ctx, "WITH affected AS ("+statement+" RETURNING 1) SELECT COUNT(*) FROM affected", nil)
}

func maintenanceMPPAffected(ctx context.Context, tx *bench.Tx, statement string) (int64, error) {
	var query string

	if strings.HasPrefix(statement, "INSERT INTO ") {
		_, selectSQL, found := strings.Cut(statement, " SELECT ")
		if !found {
			return 0, errMaintenanceSQL
		}

		query = "SELECT COUNT(*) FROM (SELECT " + selectSQL + ") affected"
	} else {
		query = strings.Replace(statement, "DELETE FROM ", "SELECT COUNT(*) FROM ", 1)
	}

	count, err := tx.QueryValue[int64](ctx, query, nil)
	if err != nil {
		return 0, err
	}

	if err := tx.Exec(ctx, statement, nil); err != nil {
		return 0, err
	}

	return count, nil
}

func maintenanceDeleteStatements(table string, dates []string) []string {
	first, last := dates[0], dates[1]
	if first > last {
		first, last = last, first
	}

	dateRange := "SELECT d_date_sk FROM date_dim WHERE d_date BETWEEN '" + first + "' AND '" + last + "'"
	if table == "inventory" {
		return []string{"DELETE FROM inventory WHERE inv_date_sk IN (" + dateRange + ")"}
	}

	prefix := map[string]string{"store_sales": "ss", "catalog_sales": "cs", "web_sales": "ws"}[table]
	returns := strings.Replace(table, "sales", "returns", 1)
	returnPrefix := prefix[:1] + "r"

	key := "order_number"
	if prefix == "ss" {
		key = "ticket_number"
	}

	return []string{
		"DELETE FROM " + returns + " WHERE EXISTS (SELECT 1 FROM " + table + " WHERE " +
			prefix + "_" + key + "=" + returnPrefix + "_" + key + " AND " +
			prefix + "_item_sk=" + returnPrefix + "_item_sk AND " +
			prefix + "_sold_date_sk IN (" + dateRange + "))",
		"DELETE FROM " + table + " WHERE " + prefix + "_sold_date_sk IN (" + dateRange + ")",
	}
}

func (w *workload) deleteMaintenance(ctx context.Context, tx *bench.Tx, set int64, table string) (int64, error) {
	file := "delete"
	if table == "inventory" {
		file = "inventory_delete"
	}

	ranges, err := os.Open(filepath.Join(w.benchmark.directory, strconv.FormatInt(set, 10), file+".dat"))
	if err != nil {
		return 0, err
	}
	defer ranges.Close()

	scanner := bufio.NewScanner(ranges)

	var total int64

	for scanner.Scan() {
		parts := strings.Split(scanner.Text(), "|")
		if len(parts) != 3 {
			return 0, errMaintenanceRange
		}

		for _, date := range parts[:2] {
			if _, err := time.Parse("2006-01-02", date); err != nil {
				return 0, err
			}
		}

		for _, statement := range maintenanceDeleteStatements(table, parts) {
			count, err := w.maintenanceAffected(ctx, tx, statement)
			if err != nil {
				return 0, err
			}

			total += count
		}
	}

	return total, scanner.Err()
}

func loadMaintenanceFile(ctx context.Context, tx *bench.Tx, table, path string) (err error) {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, file.Close()) }()

	scanner := bufio.NewScanner(file)

	var values []string

	arguments := map[string]any{}
	flush := func() error {
		if len(values) == 0 {
			return nil
		}

		if err := tx.Exec(ctx, "INSERT INTO "+table+" VALUES "+strings.Join(values, ","), arguments); err != nil {
			return err
		}

		values = nil
		arguments = map[string]any{}

		return nil
	}

	for scanner.Scan() {
		if err := ctx.Err(); err != nil {
			return err
		}

		columns := strings.Split(strings.TrimSuffix(scanner.Text(), "|"), "|")

		parameters := make([]string, len(columns))
		for i, value := range columns {
			name := "v" + strconv.Itoa(len(arguments))
			parameters[i] = ":" + name

			var cell any
			if value != "" {
				cell = value
			}

			arguments[name] = cell
		}

		values = append(values, "("+strings.Join(parameters, ", ")+")")
		if len(values) == 250 {
			if err := flush(); err != nil {
				return err
			}
		}
	}

	if err := scanner.Err(); err != nil {
		return err
	}

	return flush()
}
