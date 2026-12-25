package tpcds

import (
	"testing"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/stretchr/testify/require"
)

func TestReadTPCDSSchemaPreservesGeneratorOrder(t *testing.T) {
	tables, err := readS3Schema()
	require.NoError(t, err)
	require.Len(t, tables, 24)
	require.Equal(t, "income_band", tables[0].Name)
	require.Equal(t, "web_returns", tables[len(tables)-1].Name)
}

func TestReadTPCDSSchemaMapsTypes(t *testing.T) {
	tables, err := readS3Schema()
	require.NoError(t, err)

	byName := make(map[string]s3TableSchema, len(tables))
	for _, table := range tables {
		byName[table.Name] = table
	}

	dateDim := byName["date_dim"]

	fields := make(map[string]arrow.DataType, len(dateDim.Columns))
	for _, column := range dateDim.Columns {
		fields[column.Name] = column.Type
	}

	require.Equal(t, arrow.PrimitiveTypes.Int32, fields["d_date_sk"])
	require.Equal(t, arrow.BinaryTypes.String, fields["d_date_id"])
	require.Equal(t, arrow.FixedWidthTypes.Date32, fields["d_date"])

	storeSales := byName["store_sales"]
	decimalFields := 0

	for _, column := range storeSales.Columns {
		if decimal, ok := column.Type.(*arrow.Decimal128Type); ok {
			require.Equal(t, int32(2), decimal.Scale)

			decimalFields++
		}
	}

	require.Positive(t, decimalFields)
}
