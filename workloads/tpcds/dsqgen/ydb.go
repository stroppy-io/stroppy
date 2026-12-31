package dsqgen

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// YDB renders the ANSI template body for YDB's YQL SQL dialect.
// The transforms keep the query portable over the typed YDB schema: Utf8 ISO
// dates, Double decimals, and YQL builtin names.
var YDB = Dialect{Name: "ydb", transform: ydbTransform}

var (
	ydbDecimalCastRe = regexp.MustCompile(`(?i)\bas\s+decimal\s*\([^)]*\)`)
	ydbNumericCastRe = regexp.MustCompile(`(?i)\bas\s+numeric\b`)
	ydbIntCastRe     = regexp.MustCompile(`(?i)\bas\s+(?:int|integer)\b`)
	ydbDateLiteralRe = regexp.MustCompile(`'(\d{4})-(\d{1,2})-(\d{1,2})'`)
	ydbDateCastLitRe = regexp.MustCompile(`(?i)cast\s*\(\s*'(\d{4})-(\d{1,2})-(\d{1,2})'\s+as\s+date\s*\)\s*([+-])\s*(\d+)`)
	ydbDateCastRe    = regexp.MustCompile(`(?i)cast\s*\(\s*'(\d{4})-(\d{1,2})-(\d{1,2})'\s+as\s+date\s*\)`)
	ydbDateColCastRe = regexp.MustCompile(`(?i)cast\s*\(\s*([a-z0-9_.]*d_date)\s+as\s+date\s*\)`)
	ydbDateAddRe     = regexp.MustCompile(`(?i)\b([a-z0-9_]+)\.d_date\s*>\s*([a-z0-9_]+)\.d_date\s*\+\s*(\d+)`)
	ydbCollateRe     = regexp.MustCompile(`(?i)\s+collate\s+"[^"]*"`)

	ydbQ95SelectRe = regexp.MustCompile(`(?is)(select\s+)ws1\.ws_order_number(\s*,)`)
	ydbQ58OrderRe  = regexp.MustCompile(`(?is)(order\s+by\s+)item_id\b`)
	ydbQ72SelectRe = regexp.MustCompile(`(?is)select\s+i_item_desc\s*,\s*w_warehouse_name\s*,\s*d1\.d_week_seq`)
	ydbQ72OrderRe  = regexp.MustCompile(`(?is)(order\s+by\s+total_cnt\s+desc\s*,\s*)i_item_desc\s*,\s*w_warehouse_name\s*,\s*d_week_seq`)
	ydbQ79SelectRe = regexp.MustCompile(`(?is)(select\s+)ss_ticket_number(\s*,\s*)ss_customer_sk(\s*,\s*)store\.s_city`)
	ydbQ14ICSRe    = regexp.MustCompile(`(?is)(select\s+ics\.i_brand_id)(\s*,\s*ics\.i_class_id)(\s*,\s*ics\.i_category_id)`)
	ydbQ14IWSRe    = regexp.MustCompile(`(?is)(select\s+iws\.i_brand_id)(\s*,\s*iws\.i_class_id)(\s*,\s*iws\.i_category_id)`)
)

func ydbTransform(query, sql string) string {
	sql = pgTransform(query, sql)
	statements := splitSQLStatements(sql)
	out := make([]string, 0, len(statements))
	for _, stmt := range statements {
		stmt = strings.TrimSpace(stmt)
		if stmt == "" {
			continue
		}
		stmt = ydbRewriteStatement(query, stmt)
		out = append(out, ydbPragmas+"\n"+stmt)
	}
	return strings.Join(out, ";\n")
}

// YDB 26.3 can select the legacy planner for either storage mode. It rejects
// CTEs and aggregate ordering, so pin the planner on every generated statement.
const ydbPragmas = `PRAGMA YqlSelect="force";
PRAGMA AnsiImplicitCrossJoin;
PRAGMA YqlSelectAllowUnnamedGroupByExpr;`

func ydbRewriteStatement(query, stmt string) string {
	stmt = ydbCollateRe.ReplaceAllString(stmt, "")
	stmt = rewriteYDBQuotedIdentifiers(stmt)
	stmt = lowercaseYDBUnquotedIdentifiers(stmt)
	stmt = rewriteYDBDateLiterals(stmt)
	stmt = ydbDecimalCastRe.ReplaceAllString(stmt, "as Double")
	stmt = ydbNumericCastRe.ReplaceAllString(stmt, "as Double")
	stmt = ydbIntCastRe.ReplaceAllString(stmt, "as Int64")
	stmt = rewriteFunctionCalls(stmt, "round", ydbRoundArgs)
	stmt = rewriteFunctionCalls(stmt, "upper", ydbUpperArgs)
	stmt = ydbGroupedProjections(query, stmt)
	stmt = rewriteFunctionCalls(stmt, "substr", ydbSubstrArgs)
	stmt = rewriteFunctionCalls(stmt, "stddev_samp", ydbStddevSampArgs)
	switch query {
	case "query21":
		stmt = strings.ReplaceAll(stmt, "inv_after / inv_before", "cast(inv_after as Double) / inv_before")
	case "query34", "query73":
		stmt = strings.ReplaceAll(stmt,
			"household_demographics.hd_dep_count/ household_demographics.hd_vehicle_count",
			"cast(household_demographics.hd_dep_count as Double)/ household_demographics.hd_vehicle_count")
	case "query83":
		for _, channel := range []string{"sr", "cr", "wr"} {
			stmt = strings.ReplaceAll(stmt,
				channel+"_item_qty/(",
				"cast("+channel+"_item_qty as Double)/(")
		}
	case "query49":
		stmt = strings.ReplaceAll(stmt, "order by 1,4,5,2", "order by channel, return_rank, currency_rank, item")
	case "query14":
		// The row-table planner cannot combine the week subqueries with
		// scalar subqueries in HAVING. Filter both totals after the inner join.
		if strings.Contains(stmt, "where this_year.i_brand_id=") {
			stmt = strings.ReplaceAll(stmt, "having sum(ss_quantity*ss_list_price) > (select average_sales from avg_sales)", "")
			stmt = strings.Replace(stmt, "where this_year.i_brand_id=",
				"where this_year.sales > (select average_sales from avg_sales) and "+
					"last_year.sales > (select average_sales from avg_sales) and this_year.i_brand_id=", 1)
		}
		stmt = ydbQ14ICSRe.ReplaceAllString(stmt,
			"${1} as brand_id${2} as class_id${3} as category_id")
		stmt = ydbQ14IWSRe.ReplaceAllString(stmt,
			"${1} as brand_id${2} as class_id${3} as category_id")
	case "query78":
		stmt = strings.ReplaceAll(stmt,
			"ss_qty/(coalesce(ws_qty,0)+coalesce(cs_qty,0))",
			"cast(ss_qty as Double)/(coalesce(ws_qty,0)+coalesce(cs_qty,0))")
	case "query47", "query57":
		stmt = aliasYDBCTEQualifiedColumns(stmt, "v2 as(")
	case "query58":
		stmt = ydbQ58OrderRe.ReplaceAllString(stmt, "${1}ss_items.item_id")
	case "query95":
		stmt = ydbQ95SelectRe.ReplaceAllString(stmt, "${1}ws1.ws_order_number as ws_order_number${2}")
	case "query79":
		stmt = ydbQ79SelectRe.ReplaceAllString(stmt,
			"${1}store_sales.ss_ticket_number as ss_ticket_number${2}store_sales.ss_customer_sk as ss_customer_sk${3}store.s_city as s_city")
		stmt = strings.ReplaceAll(stmt,
			"group by ss_ticket_number,ss_customer_sk,ss_addr_sk,store.s_city",
			"group by store_sales.ss_ticket_number,store_sales.ss_customer_sk,store_sales.ss_addr_sk,store.s_city")
	case "query72":
		stmt = ydbDateAddRe.ReplaceAllString(stmt,
			"cast($1.d_date as Date) > cast($2.d_date as Date) + DateTime::IntervalFromDays($3)")
		stmt = ydbQ72SelectRe.ReplaceAllString(stmt,
			"select item.i_item_desc as i_item_desc, warehouse.w_warehouse_name as w_warehouse_name, d1.d_week_seq as d_week_seq")
		stmt = strings.ReplaceAll(stmt, "join inventory on (cs_item_sk = inv_item_sk)", "join inventory on (catalog_sales.cs_item_sk = inventory.inv_item_sk)")
		stmt = strings.ReplaceAll(stmt, "join warehouse on (w_warehouse_sk=inv_warehouse_sk)", "join warehouse on (warehouse.w_warehouse_sk=inventory.inv_warehouse_sk)")
		stmt = strings.ReplaceAll(stmt, "join item on (i_item_sk = cs_item_sk)", "join item on (item.i_item_sk = catalog_sales.cs_item_sk)")
		stmt = strings.ReplaceAll(stmt, "join customer_demographics on (cs_bill_cdemo_sk = cd_demo_sk)", "join customer_demographics on (catalog_sales.cs_bill_cdemo_sk = customer_demographics.cd_demo_sk)")
		stmt = strings.ReplaceAll(stmt, "join household_demographics on (cs_bill_hdemo_sk = hd_demo_sk)", "join household_demographics on (catalog_sales.cs_bill_hdemo_sk = household_demographics.hd_demo_sk)")
		stmt = strings.ReplaceAll(stmt, "join date_dim d1 on (cs_sold_date_sk = d1.d_date_sk)", "join date_dim d1 on (catalog_sales.cs_sold_date_sk = d1.d_date_sk)")
		stmt = strings.ReplaceAll(stmt, "join date_dim d2 on (inv_date_sk = d2.d_date_sk)", "join date_dim d2 on (inventory.inv_date_sk = d2.d_date_sk)")
		stmt = strings.ReplaceAll(stmt, "join date_dim d3 on (cs_ship_date_sk = d3.d_date_sk)", "join date_dim d3 on (catalog_sales.cs_ship_date_sk = d3.d_date_sk)")
		stmt = strings.ReplaceAll(stmt, "left outer join promotion on (cs_promo_sk=p_promo_sk)", "left outer join promotion on (catalog_sales.cs_promo_sk=promotion.p_promo_sk)")
		stmt = strings.ReplaceAll(stmt, "left outer join catalog_returns on (cr_item_sk = cs_item_sk and cr_order_number = cs_order_number)", "left outer join catalog_returns on (catalog_returns.cr_item_sk = catalog_sales.cs_item_sk and catalog_returns.cr_order_number = catalog_sales.cs_order_number)")
		stmt = strings.ReplaceAll(stmt, "group by i_item_desc,w_warehouse_name,d1.d_week_seq", "group by item.i_item_desc,warehouse.w_warehouse_name,d1.d_week_seq")
		stmt = ydbQ72OrderRe.ReplaceAllString(stmt, "${1}item.i_item_desc, warehouse.w_warehouse_name, d1.d_week_seq")
	}
	stmt = addYDBcaseElse(stmt)
	return stmt
}

func rewriteYDBDateLiterals(sql string) string {
	// Date arithmetic on literal dates is evaluated here because the YDB
	// schema stores dates as ISO Utf8 text.
	sql = ydbDateCastLitRe.ReplaceAllStringFunc(sql, func(m string) string {
		parts := ydbDateCastLitRe.FindStringSubmatch(m)
		date := parseYDBDate(parts[1], parts[2], parts[3])
		days, err := strconv.Atoi(parts[5])
		if err != nil {
			return m
		}
		if parts[4] == "-" {
			days = -days
		}
		return "'" + date.AddDate(0, 0, days).Format("2006-01-02") + "'"
	})
	sql = ydbDateCastRe.ReplaceAllStringFunc(sql, func(m string) string {
		parts := ydbDateCastRe.FindStringSubmatch(m)
		return "'" + parseYDBDate(parts[1], parts[2], parts[3]).Format("2006-01-02") + "'"
	})
	sql = ydbDateLiteralRe.ReplaceAllStringFunc(sql, func(m string) string {
		parts := ydbDateLiteralRe.FindStringSubmatch(m)
		return "'" + parseYDBDate(parts[1], parts[2], parts[3]).Format("2006-01-02") + "'"
	})
	// The schema's d_date columns are ISO Utf8 text, so comparing them with
	// normalized date strings must not cast them to Date.
	sql = ydbDateColCastRe.ReplaceAllString(sql, "$1")
	return sql
}

func lowercaseYDBUnquotedIdentifiers(sql string) string {
	var b strings.Builder
	b.Grow(len(sql))
	inSingle, inBacktick := false, false
	inLineComment, inBlockComment := false, false
	for i := 0; i < len(sql); {
		c := sql[i]
		if inLineComment {
			b.WriteByte(c)
			if c == '\n' {
				inLineComment = false
			}
			i++
			continue
		}
		if inBlockComment {
			b.WriteByte(c)
			if c == '*' && i+1 < len(sql) && sql[i+1] == '/' {
				b.WriteByte('/')
				i += 2
				inBlockComment = false
				continue
			}
			i++
			continue
		}
		if inSingle {
			b.WriteByte(c)
			if c == '\'' {
				if i+1 < len(sql) && sql[i+1] == '\'' {
					b.WriteByte('\'')
					i += 2
					continue
				}
				inSingle = false
			}
			i++
			continue
		}
		if inBacktick {
			b.WriteByte(c)
			if c == '`' {
				inBacktick = false
			}
			i++
			continue
		}
		switch c {
		case '\'':
			inSingle = true
			b.WriteByte(c)
			i++
			continue
		case '`':
			inBacktick = true
			b.WriteByte(c)
			i++
			continue
		case '-':
			if i+1 < len(sql) && sql[i+1] == '-' {
				inLineComment = true
				b.WriteString("--")
				i += 2
				continue
			}
		case '/':
			if i+1 < len(sql) && sql[i+1] == '*' {
				inBlockComment = true
				b.WriteString("/*")
				i += 2
				continue
			}
		}
		if isIdentStart(c) {
			j := i + 1
			for j < len(sql) && isIdentPart(sql[j]) {
				j++
			}
			b.WriteString(strings.ToLower(sql[i:j]))
			i = j
			continue
		}
		b.WriteByte(c)
		i++
	}
	return b.String()
}

func parseYDBDate(year, month, day string) time.Time {
	y, _ := strconv.Atoi(year)
	m, _ := strconv.Atoi(month)
	d, _ := strconv.Atoi(day)
	return time.Date(y, time.Month(m), d, 0, 0, 0, 0, time.UTC)
}

func rewriteYDBQuotedIdentifiers(sql string) string {
	var b strings.Builder
	b.Grow(len(sql))
	inSingle := false
	for i := 0; i < len(sql); i++ {
		c := sql[i]
		if inSingle {
			b.WriteByte(c)
			if c == '\'' {
				if i+1 < len(sql) && sql[i+1] == '\'' {
					b.WriteByte(sql[i+1])
					i++
				} else {
					inSingle = false
				}
			}
			continue
		}
		switch c {
		case '\'':
			inSingle = true
			b.WriteByte(c)
		case '"':
			end := strings.IndexByte(sql[i+1:], '"')
			if end < 0 {
				b.WriteByte('`')
				continue
			}
			b.WriteByte('`')
			b.WriteString(sql[i+1 : i+1+end])
			b.WriteByte('`')
			i += end + 1
		default:
			b.WriteByte(c)
		}
	}
	return b.String()
}

func ydbRoundArgs(args []string) string {
	if len(args) != 2 {
		return "round(" + strings.Join(args, ", ") + ")"
	}
	value := strings.TrimSpace(args[0])
	precision := strings.TrimSpace(args[1])
	if n, err := strconv.Atoi(precision); err == nil {
		return fmt.Sprintf("Math::Round(%s, %d)", value, -n)
	}
	if strings.HasPrefix(precision, "-") {
		return fmt.Sprintf("Math::Round(%s, %s)", value, strings.TrimSpace(precision[1:]))
	}
	return fmt.Sprintf("Math::Round(%s, -(%s))", value, precision)
}

// YqlSelect in 26.3 cannot hash Unicode UDFs in grouped projections. Compute
// prefixes outside the grouping level, keeping the full ZIP and reason keys
// where the template groups by more than the displayed prefix.
func ydbGroupedProjections(query, stmt string) string {
	switch query {
	case "query8":
		return strings.Replace(stmt, "select ca_zip\n      from (select substr(ca_zip,1,5) ca_zip,count(*) cnt",
			"select substr(ca_zip,1,5) ca_zip\n      from (select ca_zip,count(*) cnt", 1)
	case "query23":
		stmt = strings.ReplaceAll(stmt, "substr(i_item_desc,1,30)", "item_prefix")
		return strings.Replace(stmt, ",item\n", ",(select i_item_sk, substr(i_item_desc,1,30) as item_prefix from item) i\n", 1)
	case "query62", "query99":
		stmt = strings.ReplaceAll(stmt, "substr(w_warehouse_name,1,20)", "warehouse_prefix")
		return strings.Replace(stmt, ",warehouse\n",
			",(select w_warehouse_sk, substr(w_warehouse_name,1,20) as warehouse_prefix from warehouse) w\n", 1)
	case "query85":
		stmt = strings.ReplaceAll(stmt, "substr(r_reason_desc,1,20)", "reason_prefix")
		stmt = strings.Replace(stmt, "date_dim, reason",
			"date_dim, (select r_reason_sk, r_reason_desc, substr(r_reason_desc,1,20) as reason_prefix from reason) r", 1)
		return strings.Replace(stmt, "group by r_reason_desc", "group by r_reason_desc, reason_prefix", 1)
	default:
		return wrapGroupingOrder(query, stmt)
	}
}

func ydbStddevSampArgs(args []string) string {
	if len(args) != 1 {
		return "stddev_samp(" + strings.Join(args, ", ") + ")"
	}
	arg := strings.TrimSpace(args[0])
	// Avoid Math::IsNaN in the grouped SELECT. The sample deviation is
	// undefined for fewer than two non-null observations.
	return fmt.Sprintf("(case when count(%s) < 2 then null else stddev_samp(%s) end)", arg, arg)
}

func ydbUpperArgs(args []string) string {
	if len(args) != 1 {
		return "Unicode::ToUpper(" + strings.Join(args, ", ") + ")"
	}
	return "Unicode::ToUpper(" + strings.TrimSpace(args[0]) + ")"
}

func ydbSubstrArgs(args []string) string {
	if len(args) != 3 {
		return "Unicode::Substring(" + strings.Join(args, ", ") + ")"
	}
	value := strings.TrimSpace(args[0])
	start := strings.TrimSpace(args[1])
	length := strings.TrimSpace(args[2])
	startExpr := "CAST(" + start + " AS Uint32)"
	if n, err := strconv.Atoi(start); err == nil {
		startExpr = fmt.Sprintf("CAST(%d AS Uint32)", n-1)
	}
	lengthExpr := "CAST(" + length + " AS Uint32)"
	return fmt.Sprintf("Unicode::Substring(%s, %s, %s)", value, startExpr, lengthExpr)
}

// rewriteFunctionCalls rewrites calls to a SQL builtin by scanning balanced
// parentheses, so nested expressions in arguments remain intact.
func rewriteFunctionCalls(sql, name string, render func([]string) string) string {
	var b strings.Builder
	b.Grow(len(sql))
	lowerName := strings.ToLower(name)
	inSingle, inBacktick := false, false
	for i := 0; i < len(sql); {
		c := sql[i]
		if inSingle {
			b.WriteByte(c)
			if c == '\'' {
				if i+1 < len(sql) && sql[i+1] == '\'' {
					b.WriteByte(sql[i+1])
					i += 2
					continue
				}
				inSingle = false
			}
			i++
			continue
		}
		if inBacktick {
			b.WriteByte(c)
			if c == '`' {
				inBacktick = false
			}
			i++
			continue
		}
		if c == '\'' {
			inSingle = true
			b.WriteByte(c)
			i++
			continue
		}
		if c == '`' {
			inBacktick = true
			b.WriteByte(c)
			i++
			continue
		}
		if !isIdentStart(c) || (i > 0 && isIdentPart(sql[i-1])) {
			b.WriteByte(c)
			i++
			continue
		}
		j := i + 1
		for j < len(sql) && isIdentPart(sql[j]) {
			j++
		}
		if strings.ToLower(sql[i:j]) != lowerName {
			b.WriteString(sql[i:j])
			i = j
			continue
		}
		k := j
		for k < len(sql) && isSpaceByte(sql[k]) {
			k++
		}
		if k >= len(sql) || sql[k] != '(' {
			b.WriteString(sql[i:j])
			i = j
			continue
		}
		end := matchingParen(sql, k)
		if end < 0 {
			b.WriteString(sql[i:j])
			i = j
			continue
		}
		args := splitArgs(sql[k+1 : end])
		b.WriteString(render(args))
		i = end + 1
	}
	return b.String()
}

func matchingParen(sql string, open int) int {
	depth := 0
	inSingle, inBacktick := false, false
	for i := open; i < len(sql); i++ {
		c := sql[i]
		if inSingle {
			if c == '\'' {
				if i+1 < len(sql) && sql[i+1] == '\'' {
					i++
				} else {
					inSingle = false
				}
			}
			continue
		}
		if inBacktick {
			if c == '`' {
				inBacktick = false
			}
			continue
		}
		switch c {
		case '\'':
			inSingle = true
		case '`':
			inBacktick = true
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

func splitArgs(s string) []string {
	var args []string
	depth := 0
	inSingle, inBacktick := false, false
	start := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if inSingle {
			if c == '\'' {
				if i+1 < len(s) && s[i+1] == '\'' {
					i++
				} else {
					inSingle = false
				}
			}
			continue
		}
		if inBacktick {
			if c == '`' {
				inBacktick = false
			}
			continue
		}
		switch c {
		case '\'':
			inSingle = true
		case '`':
			inBacktick = true
		case '(':
			depth++
		case ')':
			depth--
		case ',':
			if depth == 0 {
				args = append(args, strings.TrimSpace(s[start:i]))
				start = i + 1
			}
		}
	}
	args = append(args, strings.TrimSpace(s[start:]))
	return args
}

var ydbQualifiedColumnRe = regexp.MustCompile(`^([A-Za-z_][A-Za-z0-9_]*)\s*\.\s*([A-Za-z_][A-Za-z0-9_]*)$`)

// aliasYDBCTEQualifiedColumns adds output aliases to unaliased qualified
// columns in a CTE's SELECT list. YDB loses the column name when such a CTE is
// referenced more than once or joined.
func aliasYDBCTEQualifiedColumns(sql, marker string) string {
	lower := strings.ToLower(sql)
	markerAt := strings.Index(lower, strings.ToLower(marker))
	if markerAt < 0 {
		return sql
	}
	selectAt := strings.Index(lower[markerAt:], "select")
	if selectAt < 0 {
		return sql
	}
	selectAt += markerAt
	fromAt := strings.Index(lower[selectAt:], " from ")
	if fromAt < 0 {
		return sql
	}
	fromAt += selectAt
	list := sql[selectAt+len("select") : fromAt]
	items := splitArgs(list)
	changed := false
	for i, item := range items {
		trimmed := strings.TrimSpace(item)
		if m := ydbQualifiedColumnRe.FindStringSubmatch(trimmed); m != nil {
			items[i] = trimmed + " as " + m[2]
			changed = true
		}
	}
	if !changed {
		return sql
	}
	return sql[:selectAt+len("select")] + " " + strings.Join(items, ", ") + sql[fromAt:]
}

// addYDBcaseElse inserts ELSE NULL into CASE expressions that omit it; YQL
// requires an ELSE branch.
func addYDBcaseElse(sql string) string {
	type caseFrame struct{ hasElse bool }
	var stack []caseFrame
	var b strings.Builder
	b.Grow(len(sql))
	inSingle, inBacktick := false, false
	inLineComment, inBlockComment := false, false
	for i := 0; i < len(sql); {
		c := sql[i]
		if inLineComment {
			b.WriteByte(c)
			if c == '\n' {
				inLineComment = false
			}
			i++
			continue
		}
		if inBlockComment {
			b.WriteByte(c)
			if c == '*' && i+1 < len(sql) && sql[i+1] == '/' {
				b.WriteByte('/')
				i += 2
				inBlockComment = false
				continue
			}
			i++
			continue
		}
		if inSingle {
			b.WriteByte(c)
			if c == '\'' {
				if i+1 < len(sql) && sql[i+1] == '\'' {
					b.WriteByte('\'')
					i += 2
					continue
				}
				inSingle = false
			}
			i++
			continue
		}
		if inBacktick {
			b.WriteByte(c)
			if c == '`' {
				inBacktick = false
			}
			i++
			continue
		}
		switch c {
		case '\'':
			inSingle = true
			b.WriteByte(c)
			i++
			continue
		case '`':
			inBacktick = true
			b.WriteByte(c)
			i++
			continue
		case '-':
			if i+1 < len(sql) && sql[i+1] == '-' {
				inLineComment = true
				b.WriteString("--")
				i += 2
				continue
			}
		case '/':
			if i+1 < len(sql) && sql[i+1] == '*' {
				inBlockComment = true
				b.WriteString("/*")
				i += 2
				continue
			}
		}
		if isIdentStart(c) && (i == 0 || !isIdentPart(sql[i-1])) {
			j := i + 1
			for j < len(sql) && isIdentPart(sql[j]) {
				j++
			}
			word := strings.ToLower(sql[i:j])
			switch word {
			case "case":
				stack = append(stack, caseFrame{})
			case "else":
				if len(stack) > 0 {
					stack[len(stack)-1].hasElse = true
				}
			case "end":
				if len(stack) > 0 {
					frame := stack[len(stack)-1]
					stack = stack[:len(stack)-1]
					if !frame.hasElse {
						// Preserve preceding whitespace before END.
						out := b.String()
						trimmed := strings.TrimRight(out, " \t\r\n")
						b.Reset()
						b.WriteString(trimmed)
						b.WriteString(" else null ")
					}
				}
			}
			b.WriteString(sql[i:j])
			i = j
			continue
		}
		b.WriteByte(c)
		i++
	}
	return b.String()
}

// splitSQLStatements splits SQL on semicolons outside quotes and comments.
func splitSQLStatements(sql string) []string {
	var statements []string
	start := 0
	inSingle, inDouble, inBacktick := false, false, false
	inLineComment, inBlockComment := false, false
	for i := 0; i < len(sql); i++ {
		c := sql[i]
		if inLineComment {
			if c == '\n' {
				inLineComment = false
			}
			continue
		}
		if inBlockComment {
			if c == '*' && i+1 < len(sql) && sql[i+1] == '/' {
				inBlockComment = false
				i++
			}
			continue
		}
		if inSingle {
			if c == '\'' {
				if i+1 < len(sql) && sql[i+1] == '\'' {
					i++
				} else {
					inSingle = false
				}
			}
			continue
		}
		if inDouble {
			if c == '"' {
				inDouble = false
			}
			continue
		}
		if inBacktick {
			if c == '`' {
				inBacktick = false
			}
			continue
		}
		switch c {
		case '\'':
			inSingle = true
		case '"':
			inDouble = true
		case '`':
			inBacktick = true
		case '-':
			if i+1 < len(sql) && sql[i+1] == '-' {
				inLineComment = true
				i++
			}
		case '/':
			if i+1 < len(sql) && sql[i+1] == '*' {
				inBlockComment = true
				i++
			}
		case ';':
			statements = append(statements, sql[start:i])
			start = i + 1
		}
	}
	statements = append(statements, sql[start:])
	return statements
}

// SplitStatements returns logical statements, keeping leading PRAGMA lines
// attached to the statement they configure.
func SplitStatements(sql string) []string {
	raw := splitSQLStatements(sql)
	var out []string
	var pragmas []string
	for _, piece := range raw {
		trimmed := strings.TrimSpace(piece)
		if trimmed == "" {
			continue
		}
		if strings.HasPrefix(strings.ToUpper(trimmed), "PRAGMA") {
			pragmas = append(pragmas, trimmed)
			continue
		}
		if len(pragmas) > 0 {
			trimmed = strings.Join(pragmas, ";\n") + ";\n" + trimmed
			pragmas = nil
		}
		out = append(out, trimmed)
	}
	if len(pragmas) > 0 {
		out = append(out, strings.Join(pragmas, ";\n"))
	}
	return out
}
