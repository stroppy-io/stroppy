package tpch

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/stroppy-io/stroppy/v6/pkg/bench"
	"github.com/stroppy-io/stroppy/v6/workloads/tpch/dbgen"
	"github.com/stroppy-io/stroppy/v6/workloads/tpch/tpchgen"
)

// YDB prepends one DECLARE per positional placeholder to the query text;
// keeping batches under the default 10 KB query-text limit avoids BAD_REQUEST
// for large multi-row refresh inserts.
const ydbRefreshParamBudget = 240

var (
	refreshOrderColumns = []string{
		"o_orderkey", "o_custkey", "o_orderstatus", "o_totalprice", "o_orderdate",
		"o_orderpriority", "o_clerk", "o_shippriority", "o_comment",
	}
	refreshLineColumns = []string{
		"l_orderkey", "l_partkey", "l_suppkey", "l_linenumber", "l_quantity", "l_extendedprice",
		"l_discount", "l_tax", "l_returnflag", "l_linestatus", "l_shipdate", "l_commitdate",
		"l_receiptdate", "l_shipinstruct", "l_shipmode", "l_comment",
	}
)

func refreshRows(order *dbgen.Order, driverType bench.DriverTypeName) (row []any, lines [][]any, err error) {
	date := func(value string) (any, error) {
		if driverType != bench.DriverYDB {
			return value, nil
		}

		parsed, parseErr := time.Parse("2006-01-02", value)
		if parseErr != nil {
			return nil, parseErr
		}

		return parsed, nil
	}

	orderDate, err := date(order.Date)
	if err != nil {
		return nil, nil, fmt.Errorf("refresh order %d date: %w", order.OKey, err)
	}

	row = []any{
		int64(order.OKey), int64(order.CustKey), order.Status, dbgen.Money(int64(order.TotalPrice)),
		orderDate, order.OrderPriority, order.Clerk, order.ShipPriority, order.Comment,
	}

	lines = make([][]any, 0, len(order.Lines))
	for i := range order.Lines {
		line := &order.Lines[i]

		shipDate, err := date(line.SDate)
		if err != nil {
			return nil, nil, fmt.Errorf("refresh line %d/%d shipdate: %w", line.OKey, line.LCnt, err)
		}

		commitDate, err := date(line.CDate)
		if err != nil {
			return nil, nil, fmt.Errorf("refresh line %d/%d commitdate: %w", line.OKey, line.LCnt, err)
		}

		receiptDate, err := date(line.RDate)
		if err != nil {
			return nil, nil, fmt.Errorf("refresh line %d/%d receiptdate: %w", line.OKey, line.LCnt, err)
		}

		lines = append(lines, []any{
			int64(line.OKey), int64(line.PartKey), int64(line.SuppKey), int64(line.LCnt), int64(line.Quantity),
			dbgen.Money(int64(line.EPrice)), dbgen.Money(int64(line.Discount)), dbgen.Money(int64(line.Tax)),
			line.RFlag, line.LStatus, shipDate, commitDate, receiptDate, line.ShipInstruct, line.ShipMode, line.Comment,
		})
	}

	return row, lines, nil
}

type refreshExecutor interface {
	Exec(ctx context.Context, sql string, args map[string]any) error
	RawRow(ctx context.Context, sql string, args map[string]any) ([]any, error)
}

func insertRefresh(
	ctx context.Context, session *bench.Session, generator *tpchgen.RefreshGenerator,
	attempt *refreshAttempt, driverType bench.DriverTypeName,
) error {
	for {
		orders, lines := make([][]any, 0, refreshBatchOrders), make([][]any, 0, refreshBatchOrders*4)
		for range refreshBatchOrders {
			if ctx.Err() != nil {
				return ctx.Err()
			}

			order, ok := generator.Next()
			if !ok {
				break
			}

			row, detail, err := refreshRows(order, driverType)
			if err != nil {
				return err
			}

			orders, lines = append(orders, row), append(lines, detail...)
		}

		if len(orders) == 0 {
			return nil
		}

		if err := insertRefreshBatch(ctx, session, orders, lines, driverType, attempt); err != nil {
			return fmt.Errorf("RF1 set %d: %w", attempt.Set, err)
		}
	}
}

func insertRefreshBatch(
	ctx context.Context, session *bench.Session, orders, lines [][]any,
	driverType bench.DriverTypeName, attempt *refreshAttempt,
) error {
	if refreshAtomic(driverType) {
		if err := session.BeginTx(ctx, bench.BeginOpts{Isolation: bench.IsoSerializable, Name: "tpch_rf1"},
			func(tx *bench.Tx) error {
				if err := insertRefreshRowsForDriver(
					ctx, tx, "orders", refreshOrderColumns, orders, driverType,
				); err != nil {
					return err
				}

				return insertRefreshRowsForDriver(
					ctx, tx, "lineitem", refreshLineColumns, lines, driverType,
				)
			}); err != nil {
			return err
		}

		attempt.Orders += int64(len(orders))
		attempt.Lineitems += int64(len(lines))

		return nil
	}

	if err := insertRefreshRowsForDriver(
		ctx, session, "orders", refreshOrderColumns, orders, driverType,
	); err != nil {
		return err
	}

	attempt.Orders += int64(len(orders))

	if err := insertRefreshRowsForDriver(
		ctx, session, "lineitem", refreshLineColumns, lines, driverType,
	); err != nil {
		return err
	}

	attempt.Lineitems += int64(len(lines))

	return nil
}

func insertRefreshRowsForDriver(
	ctx context.Context, exec refreshExecutor, table string, columns []string,
	rows [][]any, driverType bench.DriverTypeName,
) error {
	if literalParamsDriver(driverType) {
		return insertIcebergRows(ctx, exec, table, columns, rows)
	}

	if driverType != bench.DriverYDB || len(columns) == 0 {
		return insertRefreshRows(ctx, exec, table, columns, rows)
	}

	chunk := max(1, ydbRefreshParamBudget/len(columns))

	for start := 0; start < len(rows); start += chunk {
		end := min(start+chunk, len(rows))
		if err := insertRefreshRows(ctx, exec, table, columns, rows[start:end]); err != nil {
			return err
		}
	}

	return nil
}

func insertIcebergRows(ctx context.Context, exec refreshExecutor, table string, columns []string, rows [][]any) error {
	groups := make([]string, len(rows))
	for i, row := range rows {
		cells := make([]string, len(row))
		for j, value := range row {
			switch v := value.(type) {
			case int64:
				cells[j] = strconv.FormatInt(v, 10)
			case float64:
				cells[j] = strconv.FormatFloat(v, 'f', 2, 64)
			case string:
				cells[j] = "'" + strings.ReplaceAll(v, "'", "''") + "'"
				if strings.HasSuffix(columns[j], "date") {
					cells[j] = "DATE " + cells[j]
				}
			default:
				return fmt.Errorf("%w: unexpected %T for %s", errRefreshData, value, columns[j])
			}
		}

		groups[i] = "(" + strings.Join(cells, ",") + ")"
	}

	return exec.Exec(ctx, "INSERT INTO "+table+" ("+strings.Join(columns, ",")+") VALUES "+strings.Join(groups, ","), nil)
}

func insertRefreshRows(ctx context.Context, exec refreshExecutor, table string, columns []string, rows [][]any) error {
	groups := make([]string, len(rows))

	args := make(map[string]any, len(rows)*len(columns))
	for i, row := range rows {
		parameters := make([]string, len(row))
		for j, value := range row {
			name := fmt.Sprintf("p%d_%d", i, j)
			parameters[j], args[name] = ":"+name, value
		}

		groups[i] = "(" + strings.Join(parameters, ", ") + ")"
	}

	return exec.Exec(ctx, "INSERT INTO "+table+" ("+strings.Join(columns, ",")+") VALUES "+strings.Join(groups, ","), args)
}

// GP has no order-key indexes. Scan each table once to validate the whole set
// and once to delete it. DBGEN reserves bits 3 and 4 for the sparse sequence:
// sets 1..999 delete sequence zero, not the RF1 keys interleaved in this range.
func deleteGreenplumRefresh(
	ctx context.Context, session *bench.Session, generator *tpchgen.RefreshGenerator, attempt *refreshAttempt,
) error {
	const (
		orders = "orders WHERE o_orderkey BETWEEN :first AND :last AND (o_orderkey & 24) = 0"
		lines  = "lineitem WHERE l_orderkey BETWEEN :first AND :last AND (l_orderkey & 24) = 0"
	)

	type counts struct{ Total, Matched int64 }

	count := generator.Count()
	args := map[string]any{"first": generator.DeleteKey(0), "last": generator.DeleteKey(count - 1)}

	var lineCount int64

	opts := bench.BeginOpts{Isolation: bench.IsoSerializable, Name: "tpch_rf2"}

	err := session.BeginTx(ctx, opts, func(tx *bench.Tx) error {
		old, err := tx.QueryValue[counts](ctx,
			"SELECT COUNT(*) AS total, COUNT(DISTINCT o_orderkey) AS matched FROM "+orders, args)
		if err != nil {
			return err
		}

		if old.Total != count || old.Matched != count {
			return fmt.Errorf("%w: expected %d old orders, got %d with %d distinct keys",
				errRefreshData, count, old.Total, old.Matched)
		}

		items, err := tx.QueryValue[counts](ctx,
			"SELECT COUNT(*) AS total, COUNT(DISTINCT l_orderkey) AS matched FROM "+lines, args)
		if err != nil {
			return err
		}

		if items.Matched != count {
			return fmt.Errorf("%w: missing old lineitems", errRefreshData)
		}

		lineCount = items.Total

		if err := tx.Exec(ctx, "DELETE FROM "+lines, args); err != nil {
			return err
		}

		return tx.Exec(ctx, "DELETE FROM "+orders, args)
	})
	if err != nil {
		return fmt.Errorf("RF2 set %d: %w", attempt.Set, err)
	}

	attempt.Orders, attempt.Lineitems = count, lineCount

	return nil
}

func deleteRefresh(
	ctx context.Context, session *bench.Session, generator *tpchgen.RefreshGenerator,
	attempt *refreshAttempt, driverType bench.DriverTypeName,
) error {
	for start := int64(0); start < generator.Count(); start += refreshBatchOrders {
		count := min(int64(refreshBatchOrders), generator.Count()-start)

		keys, args := make([]string, count), make(map[string]any, count)
		for i := range count {
			name := fmt.Sprintf("key%d", i)

			key := generator.DeleteKey(start + i)
			if literalParamsDriver(driverType) {
				keys[i] = strconv.FormatInt(key, 10)
			} else {
				keys[i], args[name] = ":"+name, key
			}
		}

		predicate := " IN (" + strings.Join(keys, ", ") + ")"

		var (
			lines int64
			err   error
		)

		if refreshAtomic(driverType) {
			err = session.BeginTx(ctx, bench.BeginOpts{Isolation: bench.IsoSerializable, Name: "tpch_rf2"},
				func(tx *bench.Tx) error {
					var deleteErr error

					lines, deleteErr = deleteRefreshBatch(ctx, tx, predicate, args, count)

					return deleteErr
				})
			if err != nil {
				return fmt.Errorf("RF2 set %d: %w", attempt.Set, err)
			}

			attempt.Orders += count
			attempt.Lineitems += lines

			continue
		}

		lines, err = deleteRefreshBatch(ctx, session, predicate, args, count)
		if lines > 0 {
			attempt.Lineitems += lines
		}

		if err == nil {
			attempt.Orders += count
		}

		if err != nil {
			return fmt.Errorf("RF2 set %d: %w", attempt.Set, err)
		}
	}

	return nil
}

func refreshCount(ctx context.Context, exec refreshExecutor, query string, args map[string]any) (int64, error) {
	row, err := exec.RawRow(ctx, query, args)
	if err != nil {
		return 0, err
	}

	if len(row) != 1 {
		return 0, errRefreshData
	}

	return strconv.ParseInt(fmt.Sprint(row[0]), 10, 64)
}

func deleteRefreshBatch(
	ctx context.Context, exec refreshExecutor, predicate string, args map[string]any, count int64,
) (int64, error) {
	orders, err := refreshCount(ctx, exec, "SELECT COUNT(*) FROM orders WHERE o_orderkey"+predicate, args)
	if err != nil {
		return 0, err
	}

	if orders != count {
		return 0, fmt.Errorf("%w: expected %d old orders, got %d", errRefreshData, count, orders)
	}

	matched, err := refreshCount(ctx, exec,
		"SELECT COUNT(DISTINCT l_orderkey) FROM lineitem WHERE l_orderkey"+predicate, args)
	if err != nil {
		return 0, err
	}

	if matched != count {
		return 0, fmt.Errorf("%w: missing old lineitems", errRefreshData)
	}

	lines, err := refreshCount(ctx, exec, "SELECT COUNT(*) FROM lineitem WHERE l_orderkey"+predicate, args)
	if err != nil {
		return 0, err
	}

	if err := exec.Exec(ctx, "DELETE FROM lineitem WHERE l_orderkey"+predicate, args); err != nil {
		return 0, err
	}

	return lines, exec.Exec(ctx, "DELETE FROM orders WHERE o_orderkey"+predicate, args)
}
