package tpcds

import (
	"bufio"
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/stroppy-io/stroppy/v6/pkg/bench"
	"github.com/stroppy-io/stroppy/v6/pkg/gen"
)

// A missing marker must never be treated as proof that a partial load is usable.
func (w *workload) completeYDBLoad(ctx context.Context, b *bench.Bench) error {
	if err := b.Exec(ctx, w.engineMaintenanceDDL(), nil); err != nil {
		return err
	}

	return b.Exec(ctx, fmt.Sprintf(`INSERT INTO stroppy_tpcds_refresh
 (id, scale_factor, next_set, active_set, is_column) VALUES (1, '%s', 1, 0, %t)`,
		strconv.FormatFloat(w.scaleFactor, 'g', -1, 64), w.ydbColumn), nil)
}

// DELETE ON takes the full primary key. Returns must match both the sale's
// item and its order, not the date when the customer returned it.
func ydbDeletes(table, first, last string) []engineDelete {
	dates := " IN (SELECT d_date_sk FROM date_dim WHERE d_date BETWEEN '" + first + "'u AND '" + last + "'u)"
	remove := func(target, keys, from string) engineDelete {
		return engineDelete{"DELETE FROM " + target + " ON SELECT " + keys + from, "SELECT COUNT(*)" + from}
	}

	if table == "inventory" {
		return []engineDelete{remove(table, "inv_date_sk, inv_item_sk, inv_warehouse_sk",
			" FROM inventory WHERE inv_date_sk"+dates)}
	}

	sale := table[:1] + "s_"
	ret := table[:1] + "r_"
	returns := strings.Replace(table, "sales", "returns", 1)

	key := "order_number"
	if table == "store_sales" {
		key = "ticket_number"
	}

	where := " WHERE " + table + "." + sale + "sold_date_sk" + dates
	join := " FROM " + returns + " JOIN " + table + " ON " + returns + "." + ret + key + " = " + table + "." + sale + key +
		" AND " + returns + "." + ret + "item_sk = " + table + "." + sale + "item_sk"

	return []engineDelete{
		remove(returns, returns+"."+ret+"item_sk AS "+ret+"item_sk, "+returns+"."+ret+key+" AS "+ret+key, join+where),
		remove(table, sale+"item_sk, "+sale+key, " FROM "+table+where),
	}
}

// A synthetic key keeps duplicate source lines distinct under BulkUpsert.
// The YDB driver converts text fields using the staging table's column types.
func loadYDBStaging(ctx context.Context, b *bench.Bench, table, ddl string, scanner *bufio.Scanner) (int64, error) {
	const chunk = 4096

	builder := gen.NewSchemaBuilder()
	id := builder.Int64("row_id")

	var columns []gen.Column

	for _, line := range strings.Split(ddl, "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 && (fields[1] == "Utf8," || fields[1] == "Int64," || fields[1] == "Double,") {
			columns = append(columns, builder.Bytes(fields[0], 128))
		}
	}

	schema := builder.Build()
	rows := make([][]string, 0, chunk)

	var count int64

	for {
		rows = rows[:0]
		for len(rows) < chunk && scanner.Scan() {
			values := strings.Split(strings.TrimSuffix(scanner.Text(), "|"), "|")
			if len(values) != len(columns) {
				return count, fmt.Errorf("%w: %s row has %d columns, expected %d",
					errMaintenanceSQL, table, len(values), len(columns))
			}

			rows = append(rows, values)
		}

		if len(rows) == 0 || scanner.Err() != nil {
			return count, scanner.Err()
		}

		source := gen.NewIndexedSource(schema, gen.Root{}, "tpcds/staging@1", int64(len(rows)), 256,
			func(row gen.Row, index uint64) error {
				//nolint:gosec // index is bounded by the staging chunk size.
				row.SetInt64(id, count+int64(index))

				return setStagingFields(row, columns, rows[index])
			})
		if _, err := b.Insert(ctx, table, source, bench.InsertMethod(bench.InsertNative)); err != nil {
			return count, err
		}

		count += int64(len(rows))
	}
}

func setStagingFields(row gen.Row, columns []gen.Column, values []string) error {
	for i, value := range values {
		if value == "" {
			row.SetNull(columns[i])

			continue
		}

		dst, err := row.Bytes(columns[i], len(value))
		if err != nil {
			return err
		}

		copy(dst, value)
	}

	return nil
}
