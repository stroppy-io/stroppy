package tpch

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/decimal128"
	"github.com/stretchr/testify/require"

	"github.com/stroppy-io/stroppy/v6/pkg/bench"
	"github.com/stroppy-io/stroppy/v6/pkg/icebergs3"
)

func TestReadTPCHSchemaPreservesTableAndColumnOrder(t *testing.T) {
	data, err := files.ReadFile("pg.sql")
	require.NoError(t, err)

	tables, err := icebergs3.ParseSchema(data)
	require.NoError(t, err)
	require.Len(t, tables, len(tpchTables))

	for index, name := range tpchTables {
		require.Equal(t, name, tables[index].Name)
	}

	byName := make(map[string]icebergs3.Schema, len(tables))
	for _, table := range tables {
		byName[table.Name] = table
	}

	region := byName["region"]
	require.Equal(t, []string{"r_regionkey", "r_name", "r_comment"}, columnNames(region))
	require.Equal(t, arrow.PrimitiveTypes.Int32, region.Columns[0].Type)
	require.Equal(t, arrow.BinaryTypes.String, region.Columns[1].Type)

	part := byName["part"]

	fields := make(map[string]arrow.DataType, len(part.Columns))
	for _, column := range part.Columns {
		fields[column.Name] = column.Type
	}

	require.Equal(t, arrow.PrimitiveTypes.Int64, fields["p_partkey"])
	require.Equal(t, arrow.PrimitiveTypes.Int32, fields["p_size"])

	decimal, ok := fields["p_retailprice"].(*arrow.Decimal128Type)
	require.True(t, ok)
	require.Equal(t, int32(12), decimal.Precision)
	require.Equal(t, int32(2), decimal.Scale)

	orders := byName["orders"]
	require.Equal(t, arrow.FixedWidthTypes.Date32, columnType(orders, "o_orderdate"))

	lineitem := byName["lineitem"]
	require.Len(t, lineitem.Columns, 16)
	require.Equal(t, arrow.PrimitiveTypes.Int32, columnType(lineitem, "l_suppkey"))
	require.Equal(t, arrow.FixedWidthTypes.Date32, columnType(lineitem, "l_shipdate"))
}

func TestTPCHSchemaHashCoversOnlyTableDDL(t *testing.T) {
	data, err := files.ReadFile("pg.sql")
	require.NoError(t, err)

	base := tpchSchemaHash(data)
	withQuery := append(append([]byte{}, data...), []byte("\n--+ extra_query\nSELECT 1;\n")...)
	require.Equal(t, base, tpchSchemaHash(withQuery))

	changed := strings.Replace(string(data), "r_regionkey  INTEGER", "r_regionkey  BIGINT", 1)
	require.NotEqual(t, base, tpchSchemaHash([]byte(changed)))
}

func TestTPCHS3RowConverterConvertsGeneratorTypes(t *testing.T) {
	data, err := files.ReadFile("pg.sql")
	require.NoError(t, err)

	tables, err := icebergs3.ParseSchema(data)
	require.NoError(t, err)

	var lineitem icebergs3.Schema

	for _, table := range tables {
		if table.Name == "lineitem" {
			lineitem = table
		}
	}

	row := []any{
		int64(1), int64(2), int64(3), int64(4), int64(5),
		12.34, 0.05, 0.06,
		"R", "F",
		"1995-01-01", "1995-02-01", "1995-03-01",
		"DELIVER IN PERSON", "AIR", "comment",
	}

	require.NoError(t, tpchS3RowConverter(lineitem.ArrowSchema())(row))

	require.Equal(t, int64(1), row[0])
	require.Equal(t, int64(2), row[1])
	require.Equal(t, int32(3), row[2])
	require.Equal(t, int32(4), row[3])

	quantity, err := decimal128.FromString("5.00", 12, 2)
	require.NoError(t, err)
	require.Equal(t, quantity, row[4])

	price, err := decimal128.FromString("12.34", 12, 2)
	require.NoError(t, err)
	require.Equal(t, price, row[5])

	shipDate := arrow.Date32FromTime(time.Date(1995, 1, 1, 0, 0, 0, 0, time.UTC))
	require.Equal(t, shipDate, row[10])
	require.Equal(t, "comment", row[15])
}

func TestTPCHS3RowConverterRejectsMismatches(t *testing.T) {
	data, err := files.ReadFile("pg.sql")
	require.NoError(t, err)

	tables, err := icebergs3.ParseSchema(data)
	require.NoError(t, err)

	convert := tpchS3RowConverter(tables[0].ArrowSchema())

	require.Error(t, convert([]any{int64(1)}))
	require.Error(t, convert([]any{"not-an-int", "name", "comment"}))
	require.Error(t, convert([]any{int64(1), 42, "comment"}))
	require.NoError(t, convert([]any{int64(1), "name", nil}))
}

func TestTPCHS3ReportContributionSumsTableStats(t *testing.T) {
	w := &s3Workload{report: s3LoadReport{
		ScaleFactor: 0.01, SchemaSHA256: "0123456789abcdef",
		Tables: []s3TableStat{
			{Name: "region", Rows: 5, Files: 1, Bytes: 10},
			{Name: "lineitem", Rows: 60, Files: 2, Bytes: 20},
		},
	}}

	contribution, err := w.loadContribution(bench.ReportContext{})
	require.NoError(t, err)

	value, ok := contribution.Data.(s3LoadReport)
	require.True(t, ok)
	require.Equal(t, int64(65), value.TotalRows)
	require.Equal(t, 3, value.TotalFiles)
	require.Equal(t, int64(30), value.TotalBytes)
}

func TestTPCHS3RefusesLoadWithoutCreateTables(t *testing.T) {
	catalog, err := bench.NewCatalog(S3)
	require.NoError(t, err)

	_, err = catalog.ResolveRun("tpch/s3", bench.RunOptions{Steps: []string{"load_data"}})
	require.ErrorIs(t, err, errS3Configuration)
}

func TestTPCHS3RowGroupRowsParameter(t *testing.T) {
	unsetEnv(t, "ROW_GROUP_ROWS", "FILE_ROWS")

	catalog, err := bench.NewCatalog(S3)
	require.NoError(t, err)

	description, err := catalog.ResolveRun("tpch/s3", bench.RunOptions{})
	require.NoError(t, err)
	require.Equal(t, 1_000_000, description.Values["row-group-rows"].Value)

	for _, inputs := range []bench.ParamInputs{
		{CLI: map[string]string{"row-group-rows": "4096"}},
		{CLI: map[string]string{"file-rows": "100", "row-group-rows": "1000"}},
	} {
		_, err := catalog.ResolveRun("tpch/s3", bench.RunOptions{Params: inputs})
		require.NoError(t, err)
	}

	for _, inputs := range []bench.ParamInputs{
		{CLI: map[string]string{"row-group-rows": "0"}},
		{CLI: map[string]string{"row-group-rows": "-1"}},
		{WorkloadConfig: map[string]json.RawMessage{"rowGroupRows": json.RawMessage(`0`)}},
	} {
		_, err := catalog.ResolveRun("tpch/s3", bench.RunOptions{Params: inputs})
		require.Error(t, err)
	}
}

func TestImpalaSchemaRegistersCatalogTables(t *testing.T) {
	data, err := files.ReadFile("schema.impala.sql")
	require.NoError(t, err)

	sql := bench.ParseSQL(string(data))
	require.Len(t, sql.Section("create_schema"), len(tpchTables))

	body := strings.Join(sql.Section("create_schema"), "\n")
	require.Contains(t, body, "'iceberg.catalog'='tpch_rest'")

	for _, name := range tpchTables {
		require.Contains(t, body, "'tpch."+name+"'", name)
	}
}

func columnNames(schema icebergs3.Schema) []string {
	names := make([]string, len(schema.Columns))
	for index, column := range schema.Columns {
		names[index] = column.Name
	}

	return names
}

func columnType(schema icebergs3.Schema, name string) arrow.DataType {
	for _, column := range schema.Columns {
		if column.Name == name {
			return column.Type
		}
	}

	return nil
}
