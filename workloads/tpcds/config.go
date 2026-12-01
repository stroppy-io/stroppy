// Package tpcds owns Stroppy's TPC-DS implementation, tests, dialect SQL, and
// answer data. It loads 24 tables through the canonical generator and runs the
// 99 business queries from the baked qualification set or an in-process stream.
// Supported baked dialects share SF=1 multiset comparison against answers_sf1.json.
package tpcds

import "github.com/stroppy-io/stroppy/v6/pkg/bench"

// tpcdsTables is the load order: dimensions and static tables first, fan-out fact
// tables last, each immediately after its parent sales table.
var tpcdsTables = [24]string{
	"income_band", "ship_mode", "reason", "household_demographics",
	"customer_demographics", "date_dim", "time_dim", "warehouse",
	"web_page", "web_site", "catalog_page", "customer_address",
	"customer", "call_center", "store", "promotion", "item", "inventory",
	"store_sales", "store_returns", "catalog_sales", "catalog_returns",
	"web_sales", "web_returns",
}

// dialectFiles maps a driver to its (schema, query) SQL files. Explicit file
// parameters take precedence over driver defaults. The Greenplum-family schema
// differs from the pg one in physical design only, so it runs the pg queries.
func dialectFiles(dt bench.DriverTypeName, gp bool, schemaOverride, queryOverride string) (schema, queries string) {
	switch {
	case gp:
		schema, queries = "schema.gp.sql", "pg.sql"
	default:
		schema, queries = driverFiles(dt)
	}

	if schemaOverride != "" {
		schema = schemaOverride
	}

	if queryOverride != "" {
		queries = queryOverride
	}

	return schema, queries
}

// queryOnlyDriver reports whether the engine accepts queries but no inserts.
// Their tables are created and loaded by tpcds/s3, not by the work load.
func queryOnlyDriver(dt bench.DriverTypeName) bool {
	return dt == bench.DriverTrino || dt == bench.DriverImpala
}

func driverFiles(dt bench.DriverTypeName) (schema, queries string) {
	switch dt {
	case bench.DriverMySQL, bench.DriverTiDB:
		schema, queries = "schema.mysql.sql", "mysql.sql"
	case bench.DriverPicodata:
		schema, queries = "schema.pico.sql", "pico.sql"
	case bench.DriverYDB:
		schema, queries = "schema.ydb.sql", "ydb.sql"
	case bench.DriverTrino:
		// Trino reads the Iceberg REST catalog created by tpcds/s3. The pg schema
		// asset is only carried for preflight loading; schema steps are no-ops.
		schema, queries = "schema.pg.sql", "trino.sql"
	case bench.DriverImpala:
		schema, queries = "schema.impala.sql", "impala.sql"
	default:
		schema, queries = "schema.pg.sql", "pg.sql"
	}

	return schema, queries
}
