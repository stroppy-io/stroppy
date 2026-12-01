package s3

import (
	"testing"
	"time"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/stretchr/testify/require"
)

func mustDate(t *testing.T) time.Time {
	t.Helper()

	parsed, err := time.Parse("2006-01-02", "2000-08-23")
	require.NoError(t, err)

	return parsed
}

func TestTextRowConverterParsesTypedCells(t *testing.T) {
	schema := arrow.NewSchema([]arrow.Field{
		{Name: "a", Type: arrow.PrimitiveTypes.Int32},
		{Name: "b", Type: arrow.PrimitiveTypes.Int64},
		{Name: "c", Type: arrow.BinaryTypes.String},
		{Name: "d", Type: arrow.FixedWidthTypes.Date32},
		{Name: "e", Type: &arrow.Decimal128Type{Precision: 7, Scale: 2}},
	}, nil)

	row := []any{" 7", "-9000000000", "text", "2000-08-23", "12.34"}
	require.NoError(t, TextRowConverter(schema)(row))

	require.Equal(t, int32(7), row[0])
	require.Equal(t, int64(-9000000000), row[1])
	require.Equal(t, "text", row[2])
	require.Equal(t, arrow.Date32FromTime(mustDate(t)), row[3])
	require.NotNil(t, row[4])
}

func TestTextRowConverterKeepsNulls(t *testing.T) {
	schema := arrow.NewSchema([]arrow.Field{{Name: "a", Type: arrow.PrimitiveTypes.Int32}}, nil)

	row := []any{nil}
	require.NoError(t, TextRowConverter(schema)(row))
	require.Nil(t, row[0])
}

func TestTextRowConverterRejectsMalformedText(t *testing.T) {
	schema := arrow.NewSchema([]arrow.Field{{Name: "a", Type: arrow.PrimitiveTypes.Int32}}, nil)

	row := []any{"not-a-number"}
	require.ErrorIs(t, TextRowConverter(schema)(row), errValue)
}

func TestTextRowConverterRejectsWrongGoType(t *testing.T) {
	schema := arrow.NewSchema([]arrow.Field{{Name: "a", Type: arrow.PrimitiveTypes.Int32}}, nil)

	row := []any{int64(1)}
	require.ErrorIs(t, TextRowConverter(schema)(row), errValue)
}

func TestTextRowConverterRejectsWidthMismatch(t *testing.T) {
	schema := arrow.NewSchema([]arrow.Field{{Name: "a", Type: arrow.PrimitiveTypes.Int32}}, nil)

	row := []any{"1", "2"}
	require.ErrorIs(t, TextRowConverter(schema)(row), errValue)
}
