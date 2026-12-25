package tpcc

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"

	"github.com/stroppy-io/stroppy/v6/pkg/bench"
	"github.com/stroppy-io/stroppy/v6/pkg/gen"
)

func (w *workload) recoverLoad(ctx context.Context, b *bench.Bench) error {
	requests := []struct {
		name, column string
		make         func(int64) *insertRequest
	}{
		{"warehouse", "w_id", func(int64) *insertRequest {
			return warehouseRequest(w.warehouses, w.warehouseStart, 1)
		}},
		{"district", "d_w_id", func(int64) *insertRequest {
			return districtRequest(w.warehouses, w.warehouseStart, 1)
		}},
		{"customer", "c_w_id", func(days int64) *insertRequest {
			return customerRequest(w.warehouses, w.warehouseStart, days, 1)
		}},
		{"item", "", func(int64) *insertRequest { return itemRequest(1) }},
		{"stock", "s_w_id", func(int64) *insertRequest {
			return stockRequest(w.warehouses, w.warehouseStart, 1)
		}},
		{"orders", "o_w_id", func(days int64) *insertRequest {
			return ordersRequest(w.warehouses, w.warehouseStart, days, 1)
		}},
		{"order_line", "ol_w_id", func(days int64) *insertRequest {
			return orderLineRequest(w.warehouses, w.warehouseStart, days, 1)
		}},
		{"new_order", "no_w_id", func(int64) *insertRequest {
			return newOrderRequest(w.warehouses, w.warehouseStart, 1)
		}},
	}

	tables := make([]bench.LoadTable, 0, len(requests)+1)
	for _, request := range requests {
		table := bench.LoadTable{
			Name: request.name, Shared: request.name == "item", Skip: request.name == "item" && !w.loadItems,
			Source: func(days int64) (gen.BatchSource, error) { return request.make(days).Source, nil },
		}
		if request.column != "" {
			table.Predicate = fmt.Sprintf("%s BETWEEN %d AND %d", request.column, w.warehouseStart, w.wIDMax)
		}

		tables = append(tables, table)
	}

	tables = append(tables, bench.LoadTable{
		Name: "history", Predicate: fmt.Sprintf("h_w_id BETWEEN %d AND %d", w.warehouseStart, w.wIDMax),
	})
	hash := sha256.Sum256([]byte(fmt.Sprint(w.sql.Section("create_schema"))))

	load, err := b.RecoverLoad(ctx, w.loadOptions, &bench.LoadSpec{
		Workload: "tpcc", Generator: "tpcc-indexed-v1",
		Inputs: struct {
			Schema    string `json:"schema"`
			LoadItems bool   `json:"load_items"`
		}{hex.EncodeToString(hash[:]), w.loadItems},
		RangeStart: w.warehouseStart, RangeEnd: w.wIDMax, Tables: tables,
		Finalization: map[string][]string{
			"create_indexes":      w.sql.Section("create_indexes"),
			"create_foreign_keys": w.sql.Section("create_foreign_keys"),
			"analyze":             w.sql.Section("analyze"),
		},
	})
	if err != nil {
		return err
	}

	w.recovery = load

	return load.Run(ctx, w.loadWorkers)
}

func (w *workload) activateLoad(ctx context.Context, b *bench.Bench) error {
	w.recoveryActive.Do(func() {
		if w.loadOptions.ID == "" {
			w.recoveryErr = b.ActivateLoads(ctx, "tpcc", w.warehouseStart, w.wIDMax, w.loadOptions)

			return
		}

		if w.recovery == nil {
			w.recoveryErr = fmt.Errorf("%w: load_data and finalization must precede transaction traffic", bench.ErrLoadRecovery)

			return
		}

		w.recoveryErr = w.recovery.Active(ctx)
	})

	return w.recoveryErr
}
