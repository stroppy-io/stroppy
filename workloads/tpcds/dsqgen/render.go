package dsqgen

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// Dialect controls how a rendered query is adapted to a target SQL engine.
// The generator renders the ANSI template body, injects parameter values, then
// applies the dialect's syntactic and query-specific structural transforms.
type Dialect struct {
	Name      string
	transform func(query, sql string) string
}

// Postgres and MySQL dialects. Postgres needs only the universal fixes plus
// integer-day date arithmetic and derived-table aliases; MySQL adds interval dates,
// WITH ROLLUP, CONCAT, function-paren spacing, and signed casts.
var (
	Postgres = Dialect{Name: "postgres", transform: pgTransform}
	MySQL    = Dialect{Name: "mysql", transform: mysqlTransform}
	MariaDB  = Dialect{Name: "mariadb", transform: mariaDBTransform}
	Trino    = Dialect{Name: "trino", transform: trinoTransform}
	Impala   = Dialect{Name: "impala", transform: impalaTransform}
)

func DialectByName(name string) (Dialect, bool) {
	switch strings.ToLower(name) {
	case "postgres", "pg":
		return Postgres, true
	case "mysql":
		return MySQL, true
	case "mariadb":
		return MariaDB, true
	case "trino":
		return Trino, true
	case "impala":
		return Impala, true
	case "ydb", "yql":
		return YDB, true
	default:
		return Dialect{}, false
	}
}

var refRe = regexp.MustCompile(`\[\s*([A-Za-z_][A-Za-z0-9_]*)(?:\.([A-Za-z0-9]+))?\s*\]`)

// render substitutes the body's [PLACEHOLDER]s with evaluated values and dialect
// limit macros, then applies the dialect transform.
func (d Dialect) render(t *Template, env map[string][]cell, queryNum, streamNum int, seed int64) string {
	limit := "100"
	if v, ok := env["_LIMIT"]; ok && len(v) > 0 {
		limit = v[0].str()
	}

	body := refRe.ReplaceAllStringFunc(t.Body, func(m string) string {
		sub := refRe.FindStringSubmatch(m)
		name, suf := sub[1], sub[2]
		switch name {
		case "_LIMITA", "_LIMITB", "_BEGIN", "_END":
			return ""
		case "_LIMITC":
			return "limit " + limit
		case "_LIMIT":
			return limit
		case "_QUERY":
			return strconv.Itoa(queryNum)
		case "_STREAM":
			return strconv.Itoa(streamNum)
		case "_TEMPLATE":
			return t.Name + ".tpl"
		case "_SEED":
			return strconv.FormatInt(seed, 10)
		}
		vals, ok := env[name]
		if !ok {
			return m // unresolved (e.g. stores fallback) — leave the marker visible
		}
		idx := 0
		if n, err := strconv.Atoi(suf); err == nil && n > 0 {
			idx = n - 1
		}
		if idx >= len(vals) {
			return m
		}
		return vals[idx].str()
	})

	body = strings.TrimSpace(body)
	if d.transform != nil {
		body = d.transform(t.Name, body)
	}
	return body
}

// --- transforms (mirror the hand-applied rules used to build the baked .sql) ---

var (
	daysParenRe  = regexp.MustCompile(`([+-]\s*\d+)\s+days\)`)
	daysIntervRe = regexp.MustCompile(`([+-])\s*(\d+)\s+days\)`)
	rollupRe     = regexp.MustCompile(`(?i)(group by)\s+rollup\s*\(([^)]*)\)`)
	lochierRe    = regexp.MustCompile(`(?i)(grouping\([^)]*\)\s*\+\s*grouping\([^)]*\))\s+as\s+lochierarchy`)
	lochUseRe    = regexp.MustCompile(`(?i)when\s+lochierarchy\s*=\s*0`)
	funcSpaceRe  = regexp.MustCompile(`(?i)\b(sum|avg|count|min|max|cast|coalesce|stddev_samp|grouping|substr|substring|nullif|lower|upper|round|abs|rank|dense_rank)\s+\(`)
	asIntRe      = regexp.MustCompile(`(?i)\bas\s+int\s*\)`)
)

// universal fixes applied to every dialect.
func universalTransform(sql string) string {
	sql = strings.ReplaceAll(sql, "c_last_review_date_sk", "c_last_review_date")
	// lochierarchy alias cannot be referenced inside an ORDER BY expression.
	if m := lochierRe.FindStringSubmatch(sql); m != nil {
		sql = lochUseRe.ReplaceAllString(sql, "when "+m[1]+" = 0")
	}
	// Full returns can leave query 75's previous-year group with zero net quantity.
	sql = strings.ReplaceAll(sql,
		"CAST(curr_yr.sales_cnt AS DECIMAL(17,2))/CAST(prev_yr.sales_cnt AS DECIMAL(17,2))",
		"CAST(curr_yr.sales_cnt AS DECIMAL(17,2))/NULLIF(CAST(prev_yr.sales_cnt AS DECIMAL(17,2)),0)")
	// guard query 90's ratio against an empty denominator.
	sql = strings.ReplaceAll(sql,
		"cast(amc as decimal(15,4))/cast(pmc as decimal(15,4))",
		"cast(amc as decimal(15,4))/nullif(cast(pmc as decimal(15,4)),0)")
	// A small-scale run can have no revenue in a class and divide by zero.
	sql = ratioWindowRe.ReplaceAllStringFunc(sql, func(m string) string { return "nullif(" + m + ",0)" })
	return sql
}

func pgTransform(_, sql string) string {
	sql = universalTransform(sql)
	// Postgres: date + integer adds days.
	sql = daysParenRe.ReplaceAllString(sql, "$1)")
	// PostgreSQL before 16, and so every Greenplum release, rejects an unaliased derived table.
	sql = aliasDerivedTables(sql)
	return sql
}

var (
	daysKeywordRe    = regexp.MustCompile(`(?i)([+-])\s*(\d+)\s+days\)`)
	dateColumnAddRe  = regexp.MustCompile(`(?i)(\b(?:[a-z0-9_]+\.)?d_date\b)\s*([+-])\s*(\d+)\b`)
	dateLiteralRe    = regexp.MustCompile(`'(\d{4})-(\d{1,2})-(\d{1,2})'`)
	collateRe        = regexp.MustCompile(`(?i)\s+collate\s+"[^"]*"`)
	numericCastRe    = regexp.MustCompile(`(?i)\bas\s+numeric\b`)
	lochierOrderRe   = regexp.MustCompile(`(?i)\blochierarchy\s+desc\b`)
	intervalDayCount = "day"
	ratioWindowRe    = regexp.MustCompile(`(?is)sum\(sum\((cs|ss|ws)_ext_sales_price\)\)\s+over\s+\(partition by i_class\)`)
	limitValueRe     = regexp.MustCompile(`(?i)\blimit\s+([0-9]+)`)

	// grouping() expressions are not valid in a top-level ORDER BY on Trino and
	// Impala; only the selected output alias is. The grouped query is wrapped so
	// the order runs over its output columns instead of recomputing grouping().
	lochierColumns = map[string]string{
		"query36": "gross_margin, i_category, i_class, lochierarchy, rank_within_parent",
		"query70": "total_sum, s_state, s_county, lochierarchy, rank_within_parent",
		"query86": "total_sum, i_category, i_class, lochierarchy, rank_within_parent",
	}
	lochierTieColumn = map[string]string{
		"query36": "i_category",
		"query70": "s_state",
		"query86": "i_category",
	}
)

// engineTransform adapts the ANSI template body for object-store query engines.
// The changes are syntactic: date arithmetic needs explicit intervals, date
// columns compared to string literals need the ANSI DATE literal, and the
// grouping() output alias cannot be referenced from ORDER BY.
func engineTransform(query, sql string) string {
	sql = universalTransform(sql)
	sql = daysKeywordRe.ReplaceAllString(sql, "$1 interval '$2' "+intervalDayCount+")")
	sql = dateColumnAddRe.ReplaceAllString(sql, "$1 $2 interval '$3' "+intervalDayCount)
	sql = dateLiteralRe.ReplaceAllString(sql, "date '$1-$2-$3'")
	sql = collateRe.ReplaceAllString(sql, "")
	sql = numericCastRe.ReplaceAllString(sql, "as decimal(18,2)")
	sql = addDecimalDividends(query, sql)
	sql = boostRatioPrecision(query, sql)
	sql = widenDivisionInputs(query, sql)

	switch query {
	case "query4", "query11", "query31", "query74":
		sql = rewriteGrowthComparisons(sql)
	}

	sql = wrapGroupingOrder(query, sql)
	sql = lochierOrderRe.ReplaceAllString(sql, "lochierarchy desc")

	return aliasDerivedTables(sql)
}

// growthClauseRe matches one TPC-DS growth ratio and growthPairRe matches the
// two-ratio comparison that decides rank. Engine decimal division rounds each
// ratio to the result scale, so 100.49 over 100.00 ties with 100.00 over
// 100.00. Cross-multiplying the sealed totals preserves the exact order.
var (
	growthClauseRe = regexp.MustCompile(`(?is)case\s+when\s+([a-z0-9_.]+)\.([a-z0-9_]+)\s*>\s*0\s+then\s+` +
		`([a-z0-9_.]+)\.([a-z0-9_]+)\s*/\s*([a-z0-9_.]+)\.([a-z0-9_]+)\s+else\s+(null|0\.0)\s+end`)
	growthPairRe = regexp.MustCompile(`(?is)` + growthClauseRe.String() + `\s*>\s*` + growthClauseRe.String())
)

func rewriteGrowthComparisons(sql string) string {
	return growthPairRe.ReplaceAllStringFunc(sql, func(pair string) string {
		clauses := growthClauseRe.FindAllStringSubmatch(pair, 2)
		if len(clauses) != 2 {
			return pair
		}

		denominator := func(c []string) string { return c[1] + "." + c[2] }
		numerator := func(c []string) string { return c[3] + "." + c[4] }
		product := func(c, other []string) string {
			return "case when " + denominator(c) + " > 0 and " + denominator(other) +
				" > 0 then " + numerator(c) + " * " + denominator(other) + " else " + c[7] + " end"
		}

		return product(clauses[0], clauses[1]) + " > " + product(clauses[1], clauses[0])
	})
}

func wrapGroupingOrder(query, sql string) string {
	columns, ok := lochierColumns[query]
	if !ok {
		return sql
	}

	lower := strings.ToLower(sql)
	groupAt := strings.LastIndex(lower, "group by rollup")
	orderAt := strings.LastIndex(lower, "order by")
	if groupAt < 0 || orderAt <= groupAt {
		return sql
	}

	limit := "100"
	if m := limitValueRe.FindStringSubmatch(sql[orderAt:]); m != nil {
		limit = m[1]
	}

	tie := lochierTieColumn[query]
	inner := strings.TrimRight(sql[:orderAt], " \n")

	return "select " + columns + "\nfrom (\n" + inner + "\n) t\n" +
		"order by\n  lochierarchy desc\n" +
		"  ,case when lochierarchy = 0 then " + tie + " end\n" +
		"  ,rank_within_parent\nlimit " + limit
}

// addDecimalDividends casts integer numerators so engine division keeps the
// fractional result the specification expects instead of truncating.
func addDecimalDividends(query, sql string) string {
	const (
		cast = "cast(%s as decimal(18,2))"
		// query83 divides the quantity twice (share of the channel's returns,
		// then by the channel count), so the intermediate scale must hold the
		// precision the final *100 exposes.
		preciseCast = "cast(%s as decimal(38,10))"
	)

	switch query {
	case "query21":
		sql = strings.ReplaceAll(sql, "inv_after / inv_before",
			fmt.Sprintf(cast, "inv_after")+" / inv_before")
	case "query34", "query73":
		sql = strings.ReplaceAll(sql, "household_demographics.hd_dep_count/",
			fmt.Sprintf(cast, "household_demographics.hd_dep_count")+"/")
	case "query83":
		for _, channel := range []string{"sr", "cr", "wr"} {
			sql = strings.ReplaceAll(sql, channel+"_item_qty/(",
				fmt.Sprintf(preciseCast, channel+"_item_qty")+"/(")
		}
	case "query78":
		sql = strings.ReplaceAll(sql, "round(ss_qty/",
			"round("+fmt.Sprintf(cast, "ss_qty")+"/")
	}

	return sql
}

var (
	avgMonthlyRe   = regexp.MustCompile(`(?is)avg\(sum\(ss_sales_price\)\)\s+over\s+\(partition by [^)]*\)`)
	avgMonthlyCsRe = regexp.MustCompile(`(?is)avg\(sum\(cs_sales_price\)\)\s+over\s+\(partition by [^)]*\)`)
)

// boostRatioPrecision widens decimal division that decides row membership or
// rank. Fixed-scale division truncates at the engine's result scale, so a value
// just under a filter boundary or a tie in a window order can differ from the
// reference's arbitrary-precision numeric.
func boostRatioPrecision(query, sql string) string {
	switch query {
	case "query21":
		sql = strings.ReplaceAll(sql,
			"cast(inv_after as decimal(18,2)) / inv_before",
			"cast(inv_after as decimal(38,10)) / inv_before")
		// The filter's constant boundary must keep the ratio's fractional scale:
		// an integer denominator keeps 2/3 exact at the widened scale.
		sql = strings.ReplaceAll(sql, "2.0/3.0", "cast(2 as decimal(38,10))/3")
	case "query75":
		sql = strings.ReplaceAll(sql, "DECIMAL(17,2)", "DECIMAL(38,10)")
	case "query36":
		sql = strings.ReplaceAll(sql,
			"sum(ss_net_profit)/sum(ss_ext_sales_price)",
			"cast(sum(ss_net_profit) as decimal(38,10))/cast(sum(ss_ext_sales_price) as decimal(38,10))")
	case "query89", "query47", "query53", "query63":
		sql = strings.ReplaceAll(sql,
			"sum(ss_sales_price) sum_sales",
			"cast(sum(ss_sales_price) as decimal(38,10)) sum_sales")
		// Trino's decimal AVG returns at the input scale, so widen the sum
		// before the average instead of padding the rounded result.
		sql = avgMonthlyRe.ReplaceAllStringFunc(sql, func(m string) string {
			return strings.Replace(m, "sum(ss_sales_price)",
				"cast(sum(ss_sales_price) as decimal(38,10))", 1)
		})
	case "query57":
		sql = strings.ReplaceAll(sql,
			"sum(cs_sales_price) sum_sales",
			"cast(sum(cs_sales_price) as decimal(38,10)) sum_sales")
		sql = avgMonthlyCsRe.ReplaceAllStringFunc(sql, func(m string) string {
			return strings.Replace(m, "sum(cs_sales_price)",
				"cast(sum(cs_sales_price) as decimal(38,10))", 1)
		})
	}

	return sql
}

// widenDivisionInputs preserves fractional amounts an engine would otherwise
// round at an intermediate division scale before an enclosing aggregate.
func widenDivisionInputs(query, sql string) string {
	switch query {
	case "query4":
		sql = strings.ReplaceAll(sql,
			"sum(((ss_ext_list_price-ss_ext_wholesale_cost-ss_ext_discount_amt)+ss_ext_sales_price)/2)",
			"sum(cast(((ss_ext_list_price-ss_ext_wholesale_cost-ss_ext_discount_amt)"+
				"+ss_ext_sales_price) as decimal(38,10))/2)")
		sql = strings.ReplaceAll(sql,
			"sum((((cs_ext_list_price-cs_ext_wholesale_cost-cs_ext_discount_amt)+cs_ext_sales_price)/2) )",
			"sum(cast(((cs_ext_list_price-cs_ext_wholesale_cost-cs_ext_discount_amt)"+
				"+cs_ext_sales_price) as decimal(38,10))/2)")
		sql = strings.ReplaceAll(sql,
			"sum((((ws_ext_list_price-ws_ext_wholesale_cost-ws_ext_discount_amt)+ws_ext_sales_price)/2) )",
			"sum(cast(((ws_ext_list_price-ws_ext_wholesale_cost-ws_ext_discount_amt)"+
				"+ws_ext_sales_price) as decimal(38,10))/2)")
	case "query58":
		total := "cast((ss_item_rev+cs_item_rev+ws_item_rev) as decimal(38,10))"

		for _, channel := range []string{"ss", "cs", "ws"} {
			sql = strings.ReplaceAll(sql,
				channel+"_item_rev/((ss_item_rev+cs_item_rev+ws_item_rev)/3)",
				"cast("+channel+"_item_rev as decimal(38,10))/("+total+"/3)")
		}

		sql = strings.ReplaceAll(sql, "(ss_item_rev+cs_item_rev+ws_item_rev)/3 average", total+"/3 average")
	case "query83":
		sql = strings.ReplaceAll(sql,
			"(sr_item_qty+cr_item_qty+wr_item_qty)/3.0 average",
			"cast((sr_item_qty+cr_item_qty+wr_item_qty) as decimal(38,10))/3.0 average")
	}

	return sql
}

func trinoTransform(query, sql string) string { return engineTransform(query, sql) }

var (
	impalaIntervalRe    = regexp.MustCompile(`(?i)interval\s+'([0-9]+)'\s+day`)
	impalaMultiExistsRe = regexp.MustCompile(`(?is)\((exists\s*\(\s*select\s+\*.*?from\s+web_sales.*?d_(?:moy|qoy).*?\))\s+or\s+(exists\s*\(\s*select\s+\*.*?from\s+catalog_sales.*?d_(?:moy|qoy).*?\))\)`)
	impalaCorrelationRe = regexp.MustCompile(`(?i)c\.c_customer_sk\s*=\s*(?:ws_bill_customer_sk|cs_ship_customer_sk)\s+and\s*`)
	impalaReturnsIdent  = regexp.MustCompile(`(?i)\breturns\b`)
	impalaAtIdent       = regexp.MustCompile(`(?i)\bat\b`)
	impalaSelectStar    = regexp.MustCompile(`(?is)^select\s+\*`)
)

func impalaTransform(query, sql string) string {
	sql = engineTransform(query, sql)
	// Impala inline intervals take an integer, not a quoted string.
	sql = impalaIntervalRe.ReplaceAllString(sql, "interval $1 day")
	// Reserved words cannot be bare column identifiers. The engine-specific
	// qualification assets never use these words in string literals.
	sql = impalaReturnsIdent.ReplaceAllString(sql, "`returns`")
	if query == "query90" {
		sql = impalaAtIdent.ReplaceAllString(sql, "`at`")
	}
	if query == "query41" {
		// Impala rejects a disjunction containing a correlated predicate, so
		// move the shared manufacturer correlation outside the OR.
		sql = strings.Replace(sql,
			"where (i_manufact = i1.i_manufact and\n        ((",
			"where i_manufact = i1.i_manufact and (\n        ((", 1)
		sql = strings.Replace(sql,
			"))) or\n       (i_manufact = i1.i_manufact and\n        ((",
			")) or\n        ((", 1)
	}
	// Impala rejects a union of select blocks directly inside a correlated
	// subquery and OR-linked exists expressions. Move both channel probes into
	// one derived union and test the customer key from the outer query.
	sql = impalaMultiExistsRe.ReplaceAllStringFunc(sql, func(m string) string {
		parts := impalaMultiExistsRe.FindStringSubmatch(m)
		web := impalaChannelSubquery(parts[1], "ws_bill_customer_sk")
		cat := impalaChannelSubquery(parts[2], "cs_ship_customer_sk")

		return "exists (select *\n from (" + web + "\n union all\n " + cat +
			") x\n where c.c_customer_sk = x.customer_sk)"
	})

	return sql
}

func impalaChannelSubquery(capture, key string) string {
	body := strings.TrimSpace(capture)
	body = strings.TrimPrefix(body, "exists")
	body = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(body), "("))
	body = strings.TrimSuffix(body, ")")
	body = impalaCorrelationRe.ReplaceAllString(body, "")

	return impalaSelectStar.ReplaceAllString(body, "select "+key+" as customer_sk")
}

func mysqlTransform(query, sql string) string {
	sql = universalTransform(sql)
	// MySQL: interval date arithmetic.
	sql = daysIntervRe.ReplaceAllString(sql, "$1 interval $2 day)")
	// GROUP BY ... WITH ROLLUP.
	sql = rollupRe.ReplaceAllString(sql, "$1 $2 with rollup")
	// '||' is logical OR in MySQL; the templates use it for string concat.
	sql = rewritePipeConcat(sql)
	// No space between a built-in function name and '('.
	sql = funcSpaceRe.ReplaceAllString(sql, "$1(")
	// CAST target int -> signed.
	sql = asIntRe.ReplaceAllString(sql, "as signed)")
	// Every FROM/JOIN derived table needs an alias.
	sql = aliasDerivedTables(sql)
	// Decorrelate query 6's per-category average (O(n²) on MySQL otherwise).
	if query == "query6" {
		sql = decorrelateQ6(sql)
	}
	return emulateFullOuterJoin(query, sql)
}

var (
	pipeWordRe    = regexp.MustCompile(`'([A-Za-z_]+)'\s*\|\|\s*([A-Za-z_][A-Za-z0-9_]*)`)
	pipeCarrierRe = regexp.MustCompile(`('(?:[^']|'')*')\s*\|\|\s*','\s*\|\|\s*('(?:[^']|'')*')`)
)

func rewritePipeConcat(sql string) string {
	sql = pipeWordRe.ReplaceAllString(sql, "concat('$1', $2)")
	sql = pipeCarrierRe.ReplaceAllString(sql, "concat($1, ',', $2)")
	sql = strings.ReplaceAll(sql,
		"coalesce(c_last_name,'') || ', ' || coalesce(c_first_name,'')",
		"concat(coalesce(c_last_name,''), ', ', coalesce(c_first_name,''))")
	return sql
}
