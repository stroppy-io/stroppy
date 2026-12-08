package tpch

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"

	"github.com/stroppy-io/stroppy/v6/pkg/bench"
	"github.com/stroppy-io/stroppy/v6/pkg/gen"
	"github.com/stroppy-io/stroppy/v6/workloads/tpch/tpchgen"
)

func (w *workload) recoverLoad(ctx context.Context, b *bench.Bench) error {
	tables := make([]bench.LoadTable, 0, len(tpchTables))
	for _, table := range tpchTables {
		tables = append(tables, bench.LoadTable{
			Name:   table,
			Source: func(int64) (gen.BatchSource, error) { return tpchgen.NewBatchSource(table, w.scaleFactor) },
		})
	}

	hash := sha256.Sum256([]byte(fmt.Sprint(w.schema.Section("create_schema"))))

	load, err := b.RecoverLoad(ctx, w.loadOptions, &bench.LoadSpec{
		Workload: "tpch", Generator: "tpch-dbgen-v1",
		Inputs: struct {
			Scale  float64 `json:"scale"`
			Schema string  `json:"schema"`
		}{w.scaleFactor, hex.EncodeToString(hash[:])},
		RangeStart: 0, RangeEnd: 0, Tables: tables,
		Finalization: map[string][]string{
			"create_indexes": w.schema.Section("create_indexes"),
			"analyze":        w.schema.Section("analyze"),
		},
	})
	if err != nil {
		return err
	}

	w.recovery = load

	return load.Run(ctx, w.loadWorkers)
}
