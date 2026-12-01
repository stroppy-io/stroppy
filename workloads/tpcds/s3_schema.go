package tpcds

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/apache/arrow-go/v18/arrow"
)

var (
	createTableRe  = regexp.MustCompile(`^CREATE TABLE ([a-z_][a-z0-9_]*)\s*\(`)
	columnRe       = regexp.MustCompile(`^([a-z_][a-z0-9_]*)\s+(.+?),?\s*$`)
	decimalRe      = regexp.MustCompile(`^decimal\(\s*(\d+)\s*,\s*(\d+)\s*\)$`)
	charRe         = regexp.MustCompile(`^(?:char|varchar|character|text)\s*(?:\(\d+\))?$`)
	errDecimalType = errors.New("invalid decimal type")
	errColumnType  = errors.New("unsupported column type")
)

// s3TableSchema mirrors the parsed TPC-DS schema asset: emission order is the
// generator's column order, which is also the Iceberg/Parquet column order.
type s3TableSchema struct {
	name    string
	columns []s3ArrowField
}

type s3ArrowField struct {
	name string
	typ  arrow.DataType
}

// readS3Schema parses the PostgreSQL schema asset from this package. The asset
// is the canonical TPC-DS column order and types; the generator emits the same
// order, so no separate mapping is maintained here.
func readS3Schema() ([]s3TableSchema, error) {
	data, err := files.ReadFile("schema.pg.sql")
	if err != nil {
		return nil, err
	}

	var (
		tables []s3TableSchema
		cur    *s3TableSchema
	)

	for _, raw := range strings.Split(string(data), "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "--") {
			continue
		}

		if m := createTableRe.FindStringSubmatch(line); m != nil {
			cur = &s3TableSchema{name: m[1]}

			continue
		}

		if cur == nil {
			continue
		}

		if line == ");" {
			if len(cur.columns) == 0 {
				return nil, fmt.Errorf("%w: table %s has no columns", errS3Schema, cur.name)
			}

			tables = append(tables, *cur)
			cur = nil

			continue
		}

		m := columnRe.FindStringSubmatch(line)
		if m == nil {
			return nil, fmt.Errorf("%w: unrecognized schema line %q", errS3Schema, line)
		}

		typ, err := parseArrowType(strings.TrimSpace(m[2]))
		if err != nil {
			return nil, fmt.Errorf("%w: %s.%s: %w", errS3Schema, cur.name, m[1], err)
		}

		cur.columns = append(cur.columns, s3ArrowField{name: m[1], typ: typ})
	}

	if cur != nil {
		return nil, fmt.Errorf("%w: unterminated CREATE TABLE %s", errS3Schema, cur.name)
	}

	return tables, nil
}

func parseArrowType(text string) (arrow.DataType, error) {
	text = strings.ToLower(text)

	if m := decimalRe.FindStringSubmatch(text); m != nil {
		precision, err := strconv.Atoi(m[1])
		if err != nil {
			return nil, err
		}

		scale, err := strconv.Atoi(m[2])
		if err != nil {
			return nil, err
		}

		if precision < 1 || precision > 38 || scale < 0 || scale > precision {
			return nil, fmt.Errorf("%w: decimal(%d,%d)", errDecimalType, precision, scale)
		}

		//nolint:gosec // precision and scale are bounded to 38 by the check above.
		return &arrow.Decimal128Type{Precision: int32(precision), Scale: int32(scale)}, nil
	}

	switch {
	case text == "integer" || text == "int" || text == "smallint":
		return arrow.PrimitiveTypes.Int32, nil
	case text == "bigint":
		return arrow.PrimitiveTypes.Int64, nil
	case charRe.MatchString(text):
		return arrow.BinaryTypes.String, nil
	case text == "date":
		return arrow.FixedWidthTypes.Date32, nil
	default:
		return nil, fmt.Errorf("%w %q", errColumnType, text)
	}
}

func (t s3TableSchema) arrowSchema() *arrow.Schema {
	fields := make([]arrow.Field, len(t.columns))
	for i, column := range t.columns {
		fields[i] = arrow.Field{Name: column.name, Type: column.typ, Nullable: true}
	}

	return arrow.NewSchema(fields, nil)
}
