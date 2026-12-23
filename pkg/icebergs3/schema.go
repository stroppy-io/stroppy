// Package icebergs3 holds the shared Iceberg REST catalog and S3 object-store
// plumbing used by the TPC-DS and TPC-H Parquet loaders.
package icebergs3

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/apache/arrow-go/v18/arrow"
)

var (
	ErrConfiguration = errors.New("iceberg S3: invalid configuration")
	ErrSchema        = errors.New("iceberg S3: invalid schema asset")
)

var (
	createTableRe  = regexp.MustCompile(`^CREATE TABLE (?:IF NOT EXISTS )?([a-z_][a-z0-9_]*)\s*\(`)
	columnRe       = regexp.MustCompile(`^([a-z_][a-z0-9_]*)\s+(.+?),?\s*$`)
	notNullRe      = regexp.MustCompile(`(?i)\s+NOT\s+NULL$`)
	constraintRe   = regexp.MustCompile(`(?i)^(?:PRIMARY KEY|UNIQUE|CONSTRAINT|FOREIGN KEY)\b`)
	decimalRe      = regexp.MustCompile(`^decimal\(\s*(\d+)\s*,\s*(\d+)\s*\)$`)
	charRe         = regexp.MustCompile(`^(?:char|varchar|character|text)\s*(?:\(\d+\))?$`)
	errDecimalType = errors.New("invalid decimal type")
	errColumnType  = errors.New("unsupported column type")
)

// Schema is one parsed SQL table definition. Columns keep the SQL declaration
// order, which is also the generator's emission and Parquet column order.
type Schema struct {
	Name    string
	Columns []Field
}

// Field is one Arrow column in a parsed table schema.
type Field struct {
	Name string
	Type arrow.DataType
}

// ArrowSchema converts the parsed table into the nullable Arrow schema used
// for Parquet writes and Iceberg table creation.
func (s Schema) ArrowSchema() *arrow.Schema {
	fields := make([]arrow.Field, len(s.Columns))
	for i, column := range s.Columns {
		fields[i] = arrow.Field{Name: column.Name, Type: column.Type, Nullable: true}
	}

	return arrow.NewSchema(fields, nil)
}

// ParseSchema parses CREATE TABLE statements from a PostgreSQL schema asset.
// Constraint lines are skipped and NOT NULL suffixes are stripped; the
// generator emits the canonical column order and types.
func ParseSchema(data []byte) ([]Schema, error) {
	var (
		tables []Schema
		cur    *Schema
	)

	for _, raw := range strings.Split(string(data), "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "--") {
			continue
		}

		if m := createTableRe.FindStringSubmatch(line); m != nil {
			cur = &Schema{Name: m[1]}

			continue
		}

		if cur == nil {
			continue
		}

		if line == ");" {
			if len(cur.Columns) == 0 {
				return nil, fmt.Errorf("%w: table %s has no columns", ErrSchema, cur.Name)
			}

			tables = append(tables, *cur)
			cur = nil

			continue
		}

		if constraintRe.MatchString(line) {
			continue
		}

		m := columnRe.FindStringSubmatch(line)
		if m == nil {
			return nil, fmt.Errorf("%w: unrecognized schema line %q", ErrSchema, line)
		}

		text := notNullRe.ReplaceAllString(strings.TrimSpace(m[2]), "")

		typ, err := parseArrowType(text)
		if err != nil {
			return nil, fmt.Errorf("%w: %s.%s: %w", ErrSchema, cur.Name, m[1], err)
		}

		cur.Columns = append(cur.Columns, Field{Name: m[1], Type: typ})
	}

	if cur != nil {
		return nil, fmt.Errorf("%w: unterminated CREATE TABLE %s", ErrSchema, cur.Name)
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
