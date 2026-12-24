package tpch

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/stroppy-io/stroppy/v6/pkg/bench"
)

var errLiteralParameter = errors.New("TPC-H query parameter cannot be rendered as SQL literal")

func literalParamsDriver(dt bench.DriverTypeName) bool {
	return dt == bench.DriverTrino || dt == bench.DriverImpala
}

func isDateParam(name string) bool {
	switch name {
	case "date", "date_1m", "date_3m", "date_1y", "shipdate_cutoff":
		return true
	default:
		return false
	}
}

func isNumericParam(name string) bool {
	switch name {
	case "delta", "size", "discount", "quantity", "fraction",
		"s1", "s2", "s3", "s4", "s5", "s6", "s7", "s8",
		"q1", "q2", "q3":
		return true
	default:
		return false
	}
}

// queryArgs renders named parameters as SQL literals for engines that reject
// bound arguments (Trino and Impala), keeping one execution path for both query
// engines.
func (w *workload) queryArgs(body string, args map[string]any) (sqlText string, boundArgs map[string]any, err error) {
	if !literalParamsDriver(w.driverType) {
		return body, args, nil
	}

	rendered, err := renderQuerySQL(body, args)
	if err != nil {
		return "", nil, err
	}

	return rendered, nil, nil
}

// renderQuerySQL replaces named :parameter tokens with SQL literals.
func renderQuerySQL(body string, params map[string]any) (string, error) {
	var out strings.Builder

	out.Grow(len(body))

	for i := 0; i < len(body); {
		if end, ok := skipLiteralOrComment(body, i); ok {
			out.WriteString(body[i:end])

			i = end

			continue
		}

		if body[i] == ':' && i+1 < len(body) && isIdentStart(body[i+1]) {
			end := i + 1
			for end < len(body) && isIdentChar(body[end]) {
				end++
			}

			literal, err := paramLiteral(body[i+1:end], params)
			if err != nil {
				return "", err
			}

			out.WriteString(literal)

			i = end

			continue
		}

		out.WriteByte(body[i])

		i++
	}

	return out.String(), nil
}

func skipLiteralOrComment(body string, i int) (int, bool) {
	switch body[i] {
	case '\'', '"', '`':
		return quotedEnd(body, i, body[i]), true
	case '-':
		if i+1 < len(body) && body[i+1] == '-' {
			if newline := strings.IndexByte(body[i:], '\n'); newline >= 0 {
				return i + newline + 1, true
			}

			return len(body), true
		}
	case '/':
		if i+1 < len(body) && body[i+1] == '*' {
			if closeComment := strings.Index(body[i+2:], "*/"); closeComment >= 0 {
				return i + 2 + closeComment + 2, true
			}

			return len(body), true
		}
	}

	return 0, false
}

func quotedEnd(body string, start int, quote byte) int {
	for i := start + 1; i < len(body); i++ {
		if body[i] != quote {
			continue
		}

		if i+1 < len(body) && body[i+1] == quote {
			i++

			continue
		}

		return i + 1
	}

	return len(body)
}

func paramLiteral(name string, params map[string]any) (string, error) {
	value, ok := params[name]
	if !ok {
		return "", fmt.Errorf("%w: missing %s", errLiteralParameter, name)
	}

	return sqlLiteral(name, value)
}

func isIdentStart(c byte) bool {
	return c == '_' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

func isIdentChar(c byte) bool {
	return isIdentStart(c) || (c >= '0' && c <= '9')
}

func sqlLiteral(name string, value any) (string, error) {
	if isDateParam(name) {
		text, ok := value.(string)
		if !ok {
			return "", fmt.Errorf("%w: %s is %T, want date string", errLiteralParameter, name, value)
		}

		return "DATE '" + strings.ReplaceAll(text, "'", "''") + "'", nil
	}

	if isNumericParam(name) {
		return numericLiteral(name, value)
	}

	text, ok := value.(string)
	if !ok {
		return "", fmt.Errorf("%w: %s is %T, want string", errLiteralParameter, name, value)
	}

	return "'" + strings.ReplaceAll(text, "'", "''") + "'", nil
}

func numericLiteral(name string, value any) (string, error) {
	switch v := value.(type) {
	case int:
		return strconv.Itoa(v), nil
	case int64:
		return strconv.FormatInt(v, 10), nil
	case float64:
		return strconv.FormatFloat(v, 'g', -1, 64), nil
	case string:
		if _, err := strconv.ParseFloat(strings.TrimSpace(v), 64); err != nil {
			return "", fmt.Errorf("%w: %s is not numeric: %w", errLiteralParameter, name, err)
		}

		return strings.TrimSpace(v), nil
	default:
		return "", fmt.Errorf("%w: %s is %T, want number", errLiteralParameter, name, value)
	}
}
