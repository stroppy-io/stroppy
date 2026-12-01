package dsqgen

import (
	"strings"
	"testing"
)

func TestEngineTransformUsesIntervalDateArithmetic(t *testing.T) {
	sql := "and (cast('2000-08-23' as date) + 30 days)"

	got := engineTransform("query12", sql)
	if strings.Contains(got, "+ 30 days") {
		t.Fatalf("date arithmetic retained keyword days: %s", got)
	}
	if !strings.Contains(got, "+ interval '30' day") ||
		!strings.Contains(got, "cast(date '2000-08-23' as date)") {
		t.Fatalf("date arithmetic not rendered with interval: %s", got)
	}
}

func TestEngineTransformWrapsBareDateLiteral(t *testing.T) {
	got := engineTransform("query58", "where d_date = '2000-01-03'")
	if !strings.Contains(got, "d_date = date '2000-01-03'") {
		t.Fatalf("bare date literal not wrapped: %s", got)
	}
}

func TestEngineTransformKeepsReturnSharePrecision(t *testing.T) {
	got := engineTransform("query83", "sr_item_qty/(sr_item_qty+cr_item_qty+wr_item_qty)/3.0 * 100 sr_dev")
	if !strings.Contains(got, "cast(sr_item_qty as decimal(38,10))/") {
		t.Fatalf("query83 dividend lost precision: %s", got)
	}
}

func TestEngineTransformComparesGrowthByCrossProduct(t *testing.T) {
	ratio := func(channel, other, fallback string) string {
		return "case when t_" + channel + "_firstyear.year_total > 0 then t_" + channel +
			"_secyear.year_total / t_" + channel + "_firstyear.year_total else " + fallback + " end"
	}

	sql := ratio("w", "s", "0.0") + "\n > " + ratio("s", "w", "0.0")

	got := engineTransform("query11", sql)
	if strings.Contains(got, "year_total / ") {
		t.Fatalf("growth comparison kept fixed-scale division: %s", got)
	}
	for _, want := range []string{
		"t_w_secyear.year_total * t_s_firstyear.year_total",
		"t_s_secyear.year_total * t_w_firstyear.year_total",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("growth comparison missing cross product %q: %s", want, got)
		}
	}
}

func TestEngineTransformCastsIntegerDividends(t *testing.T) {
	cases := map[string]string{
		"query21": "inv_after / inv_before",
		"query34": "household_demographics.hd_dep_count/ household_demographics.hd_vehicle_count",
		"query78": "round(ss_qty/(coalesce(ws_qty,0)+coalesce(cs_qty,0)),2) ratio",
	}

	for query, sql := range cases {
		got := engineTransform(query, sql)
		if !strings.Contains(got, "cast(") || !strings.Contains(got, "as decimal(") {
			t.Fatalf("%s: integer dividend not cast: %s", query, got)
		}
	}
}

func TestEngineTransformDropsPostgresOnlySyntax(t *testing.T) {
	sql := "select ca_state collate \"C\", cast(x as numeric)"

	got := engineTransform("query18", sql)
	if strings.Contains(got, "collate") || strings.Contains(got, "as numeric") {
		t.Fatalf("postgres-only syntax survived: %s", got)
	}
}

func TestEngineTransformWrapsGroupingOrder(t *testing.T) {
	sql := `select sum(a) total_sum, s_state,
grouping(s_state)+grouping(s_county) as lochierarchy
from t
group by rollup(s_state,s_county)
 order by
   grouping(s_state)+grouping(s_county) desc
  ,case when grouping(s_state)+grouping(s_county) = 0 then s_state end
  ,rank_within_parent
 limit 100`

	got := engineTransform("query70", sql)
	if !strings.HasPrefix(strings.TrimSpace(got), "select total_sum, s_state, s_county, lochierarchy, rank_within_parent") {
		t.Fatalf("grouping query not wrapped: %s", got)
	}
	if !strings.Contains(got, "case when lochierarchy = 0 then s_state end") {
		t.Fatalf("order tie-break not rewritten through the output alias: %s", got)
	}
	finalOrder := got[strings.LastIndex(got, "order by"):]
	if strings.Contains(finalOrder, "grouping(") {
		t.Fatalf("grouping() remains in top-level ORDER BY: %s", finalOrder)
	}
}

func TestImpalaTransformFactorsQuery41Correlation(t *testing.T) {
	sql := "where (i_manufact = i1.i_manufact and\n        ((a = 'x' or b = 'y') or\n        (c = 'z'))) or\n" +
		"       (i_manufact = i1.i_manufact and\n        ((d = 'w')))"

	got := impalaTransform("query41", sql)
	if strings.Count(got, "i_manufact = i1.i_manufact") != 1 {
		t.Fatalf("query41 correlation was not factored out: %s", got)
	}
	if !strings.Contains(got, "where i_manufact = i1.i_manufact and (") {
		t.Fatalf("query41 correlation prefix missing: %s", got)
	}
}

func TestEngineTransformWidensSmallDivisions(t *testing.T) {
	q21 := engineTransform("query21", "between 2.0/3.0 and 3.0/2.0")
	if !strings.Contains(q21, "cast(2 as decimal(38,10))/3") {
		t.Fatalf("query21 lower bound was not widened: %s", q21)
	}

	q58 := engineTransform("query58", "ss_item_rev/((ss_item_rev+cs_item_rev+ws_item_rev)/3)")
	if !strings.Contains(q58, "cast(ss_item_rev as decimal(38,10))") {
		t.Fatalf("query58 dividend was not widened: %s", q58)
	}

	q83 := engineTransform("query83", "(sr_item_qty+cr_item_qty+wr_item_qty)/3.0 average")
	if !strings.Contains(q83, "cast((sr_item_qty+cr_item_qty+wr_item_qty) as decimal(38,10))/3.0 average") {
		t.Fatalf("query83 average was not widened: %s", q83)
	}
}

func TestImpalaTransformUsesInlineIntervalAndQuotedAliases(t *testing.T) {
	got := impalaTransform("query5", "and (cast('2000-08-23' as date) + 30 days) as returns")
	if strings.Contains(got, "interval '30'") {
		t.Fatalf("quoted interval survived: %s", got)
	}
	if !strings.Contains(got, "interval 30 day") || !strings.Contains(got, "as `returns`") {
		t.Fatalf("impala interval/alias rewrite missing: %s", got)
	}
}

func TestImpalaTransformRewritesOrExistsAsUnionProbe(t *testing.T) {
	sql := `and (exists (select *
          from web_sales,date_dim
          where c.c_customer_sk = ws_bill_customer_sk and d_qoy < 4) or
    exists (select *
          from catalog_sales,date_dim
          where c.c_customer_sk = cs_ship_customer_sk and d_qoy < 4))`

	got := impalaTransform("query35", sql)
	if strings.Contains(got, " or \n") || strings.Contains(got, " or exists") {
		t.Fatalf("or-linked exists survived: %s", got)
	}
	for _, want := range []string{"from (select ws_bill_customer_sk as customer_sk", "union all", "x.customer_sk"} {
		if !strings.Contains(got, want) {
			t.Fatalf("impala exists rewrite missing %q: %s", want, got)
		}
	}
}
