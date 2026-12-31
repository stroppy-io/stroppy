package dsqgen

import (
	"strings"
	"testing"
)

func TestYDBTransformRewritesDialectPrimitives(t *testing.T) {
	sql := `select round(x, 2), upper(y), substr(z, 1, 5) from t
where d_date between cast('2000-8-3' as date) and (cast('2000-8-3' as date) + 30)
and cast(d_date as date) < cast('2000-01-01' as date)
and case when a then b end`

	got := ydbTransform("query1", sql)
	for _, want := range []string{
		"PRAGMA AnsiImplicitCrossJoin;",
		"PRAGMA YqlSelectAllowUnnamedGroupByExpr;",
		"Math::Round(x, -2)",
		"Unicode::ToUpper(y)",
		"Unicode::Substring(z, CAST(0 AS Uint32), CAST(5 AS Uint32))",
		"'2000-08-03'",
		"'2000-09-02'",
		"d_date < '2000-01-01'",
		"else null",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("YDB transform missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "Unicode::Unicode::") {
		t.Fatalf("YDB transform duplicated namespace:\n%s", got)
	}
}

func TestYDBTransformAliasesIntersectBranches(t *testing.T) {
	res, err := Generate(YDB, 0.01, 19620718, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, query := range res.Queries {
		if query.Name != "query14" {
			continue
		}
		for _, part := range SplitStatements(query.SQL) {
			for _, want := range []string{
				"iss.i_brand_id brand_id",
				"ics.i_brand_id as brand_id",
				"ics.i_class_id as class_id",
				"ics.i_category_id as category_id",
				"iws.i_brand_id as brand_id",
				"iws.i_class_id as class_id",
				"iws.i_category_id as category_id",
			} {
				if !strings.Contains(part, want) {
					t.Fatalf("query14 branch alias missing %q:\n%s", want, part)
				}
			}
		}
		return
	}
	t.Fatal("query14 missing")
}

func TestYDBTransformCastsQuery78Dividend(t *testing.T) {
	got := ydbTransform("query78", `select round(ss_qty/(coalesce(ws_qty,0)+coalesce(cs_qty,0)),2) ratio`)
	if !strings.Contains(got, "cast(ss_qty as Double)/(coalesce(ws_qty,0)+coalesce(cs_qty,0))") {
		t.Fatalf("query78 integer dividend not cast:\n%s", got)
	}
}

func TestYDBTransformPreservesFractionalRatios(t *testing.T) {
	cases := map[string]struct {
		sql  string
		want string
	}{
		"query21": {"inv_after / inv_before", "cast(inv_after as Double) / inv_before"},
		"query34": {
			"household_demographics.hd_dep_count/ household_demographics.hd_vehicle_count",
			"cast(household_demographics.hd_dep_count as Double)/ household_demographics.hd_vehicle_count",
		},
		"query73": {
			"household_demographics.hd_dep_count/ household_demographics.hd_vehicle_count",
			"cast(household_demographics.hd_dep_count as Double)/ household_demographics.hd_vehicle_count",
		},
		"query83": {
			"sr_item_qty/(sr_item_qty+cr_item_qty+wr_item_qty)/3.0 * 100",
			"cast(sr_item_qty as Double)/(sr_item_qty+cr_item_qty+wr_item_qty)/3.0 * 100",
		},
	}
	for query, tc := range cases {
		got := ydbTransform(query, "select "+tc.sql)
		if !strings.Contains(got, tc.want) {
			t.Fatalf("%s lost fractional division %q:\n%s", query, tc.want, got)
		}
	}
}

func TestYDBTransformRewritesQuery49OrderBy(t *testing.T) {
	got := ydbTransform("query49", `select channel, item, return_ratio, return_rank, currency_rank from x order by 1,4,5,2`)
	if strings.Contains(got, "order by 1,4,5,2") ||
		!strings.Contains(got, "order by channel, return_rank, currency_rank, item") {
		t.Fatalf("query49 ordinal ORDER BY not rewritten:\n%s", got)
	}
}

func TestYDBTransformConvertsStddevNaNToNull(t *testing.T) {
	got := ydbTransform("query17", `select stddev_samp(ss_quantity)/avg(ss_quantity) from store_sales`)
	if !strings.Contains(got, "count(ss_quantity) < 2") ||
		!strings.Contains(got, "then null else stddev_samp(ss_quantity)") {
		t.Fatalf("stddev_samp NaN guard missing:\n%s", got)
	}
}

func TestYDBTransformUsesBacktickAliasesAndLowercasesColumns(t *testing.T) {
	got := ydbTransform("query1", `select sum(SR_REFUNDED_CASH) as "order count" from t`)
	if !strings.Contains(got, "sr_refunded_cash") || !strings.Contains(got, "as `order count`") {
		t.Fatalf("YDB identifiers not normalized:\n%s", got)
	}
	if strings.Contains(got, "SR_REFUNDED_CASH") || strings.Contains(got, `"order count"`) {
		t.Fatalf("YDB identifiers retained PostgreSQL spelling:\n%s", got)
	}
}

func TestYDBTransformDateColumnArithmetic(t *testing.T) {
	got := ydbTransform("query72", `select d1.d_date from t where d3.d_date > d1.d_date + 5`)
	if !strings.Contains(got, "cast(d3.d_date as Date) > cast(d1.d_date as Date) + DateTime::IntervalFromDays(5)") {
		t.Fatalf("YDB date arithmetic not rewritten:\n%s", got)
	}
}

func TestYDBTransformAliasesCTEQualifiedColumns(t *testing.T) {
	q47 := `with v2 as( select v1.s_store_name, v1.s_company_name
        ,v1.d_year, v1.d_moy
        ,v1.avg_monthly_sales
        ,v1.sum_sales, v1_lag.sum_sales psum from v1) select * from v2`
	got := ydbTransform("query47", q47)
	for _, want := range []string{
		"v1.s_store_name as s_store_name",
		"v1.d_year as d_year",
		"v1.sum_sales as sum_sales",
		"v1_lag.sum_sales psum",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("query47 CTE alias missing %q:\n%s", want, got)
		}
	}

	got = ydbTransform("query95", `with ws_wh as(select ws1.ws_order_number,ws1.ws_warehouse_sk wh1 from web_sales ws1) select * from ws_wh`)
	if !strings.Contains(got, "ws1.ws_order_number as ws_order_number") {
		t.Fatalf("query95 CTE alias missing:\n%s", got)
	}
}

func TestYDBTransformAddsCaseElseNested(t *testing.T) {
	got := ydbTransform("query36", `select case when a then case when b then c end else d end, case when e then f end`)
	if strings.Count(got, "else null") != 2 {
		t.Fatalf("expected the two missing ELSE branches to be added:\n%s", got)
	}
	for _, want := range []string{
		"case when b then c else null end",
		"case when e then f else null",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing ELSE insertion %q:\n%s", want, got)
		}
	}
}

func TestSplitStatementsKeepsPragmasWithQuery(t *testing.T) {
	got := SplitStatements("PRAGMA A;\nPRAGMA B;\nselect 1;\nPRAGMA A;\nselect 2;")
	if len(got) != 2 {
		t.Fatalf("got %d statements, want 2: %#v", len(got), got)
	}
	for i, stmt := range got {
		if !strings.HasPrefix(stmt, "PRAGMA A;") || !strings.Contains(stmt, "select") {
			t.Fatalf("statement %d lost pragma attachment: %q", i, stmt)
		}
	}
}

func TestYDBQualificationSQLKeepsPragmas(t *testing.T) {
	result, err := Qualification(YDB)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Queries) != 99 {
		t.Fatalf("got %d queries, want 99", len(result.Queries))
	}
	out := QualificationSQL(YDB, result)
	if strings.Count(out, "--= query_") != 103 {
		t.Fatalf("got %d query statements, want 103", strings.Count(out, "--= query_"))
	}
	if strings.Contains(out, "--= query_1_a") || strings.Contains(out, "--= query_1_b") {
		t.Fatalf("YDB pragmas became separate statements:\n%s", out[:300])
	}
	for _, block := range strings.Split(out, "--= ")[1:] {
		if !strings.Contains(block, "PRAGMA AnsiImplicitCrossJoin;") ||
			!strings.Contains(block, "PRAGMA YqlSelectAllowUnnamedGroupByExpr;") {
			t.Fatalf("qualification statement lost YDB pragmas: %q", block[:min(200, len(block))])
		}
	}
	if strings.Contains(out, " rpad(") || !strings.Contains(out, "String::RightPad") {
		t.Fatalf("YDB qualification query84 did not use YDB right-pad")
	}
	if strings.Contains(out, "Regenerate with make gen-tpcds-qualification") ||
		!strings.Contains(out, "workloads/tpcds/ydb.sql is maintained separately") {
		t.Fatalf("YDB qualification header claims unsupported regeneration:\n%s", out[:300])
	}
}

func TestYDBGroupedProjections(t *testing.T) {
	res, err := Generate(YDB, 10, 19620718, 0)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string][]string{
		"query8":  {"select Unicode::Substring(ca_zip", "from (select ca_zip,count(*) cnt", "group by ca_zip"},
		"query23": {"Unicode::Substring(i_item_desc", "group by item_prefix,i_item_sk,d_date"},
		"query62": {"Unicode::Substring(w_warehouse_name", "group by warehouse_prefix", "order by warehouse_prefix"},
		"query85": {"Unicode::Substring(r_reason_desc", "group by r_reason_desc, reason_prefix", "order by reason_prefix"},
		"query99": {"Unicode::Substring(w_warehouse_name", "group by warehouse_prefix", "order by warehouse_prefix"},
		"query36": {"group by rollup(i_category,i_class)", "case when lochierarchy = 0 then i_category"},
		"query70": {"group by rollup(s_state,s_county)", "case when lochierarchy = 0 then s_state"},
		"query86": {"group by rollup(i_category,i_class)", "case when lochierarchy = 0 then i_category"},
	}
	for _, q := range res.Queries {
		for _, statement := range SplitStatements(q.SQL) {
			if !strings.HasPrefix(statement, `PRAGMA YqlSelect="force";`) {
				t.Fatalf("%s missing YqlSelect", q.Name)
			}
			sql := strings.Join(strings.Fields(statement), " ")
			for _, fragment := range want[q.Name] {
				if !strings.Contains(sql, fragment) {
					t.Errorf("%s missing %q", q.Name, fragment)
				}
			}
		}
		delete(want, q.Name)
	}
	if len(want) != 0 {
		t.Fatalf("missing queries: %v", want)
	}
}

func TestYDBGeneratedStreamIsComplete(t *testing.T) {
	res, err := Generate(YDB, 0.01, 19620718, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Skipped) != 0 {
		t.Fatalf("skipped queries: %v", res.Skipped)
	}
	if len(res.Queries) != 99 {
		t.Fatalf("got %d queries, want 99", len(res.Queries))
	}
	statements := 0
	for _, query := range res.Queries {
		parts := SplitStatements(query.SQL)
		for _, part := range parts {
			statements++
			if !strings.Contains(part, "PRAGMA AnsiImplicitCrossJoin;") ||
				!strings.Contains(part, "PRAGMA YqlSelectAllowUnnamedGroupByExpr;") {
				t.Fatalf("%s missing YDB pragmas: %s", query.Name, part)
			}
			if strings.Contains(part, "Unicode::Unicode::") {
				t.Fatalf("%s duplicated YQL namespace: %s", query.Name, part)
			}
		}
	}
	if statements != 103 {
		t.Fatalf("got %d statements, want 103", statements)
	}
}
