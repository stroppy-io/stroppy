package tpcds

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/apache/iceberg-go"
	"github.com/apache/iceberg-go/catalog"
	"github.com/apache/iceberg-go/catalog/rest"
	iceio "github.com/apache/iceberg-go/io"
	"github.com/apache/iceberg-go/table"

	"github.com/stroppy-io/stroppy/v6/pkg/bench"
	"github.com/stroppy-io/stroppy/v6/pkg/driver/s3"
	"github.com/stroppy-io/stroppy/v6/workloads/tpcds/tpcdsgen"
)

// S3 loads the 24 TPC-DS tables as Iceberg v2 tables on S3: rows come from the
// canonical generator, Parquet files stream through the shared S3 driver, and
// snapshots commit through an Iceberg REST catalog. Query execution is left to
// engine workloads that read the same catalog.
var (
	S3 = bench.Test{Name: "tpcds/s3", Define: defineS3, Source: publication("S3")}

	s3ErrSchema        = errors.New("tpcds/s3: invalid schema asset")
	s3ErrConfiguration = errors.New("tpcds/s3: invalid configuration")
)

type s3Workload struct {
	catalogURI string
	warehouse  string
	namespace  string
	endpoint   string
	region     string

	scaleFactor float64
	workers     int
	reset       bool

	catalog *rest.Catalog
	tables  []s3TableEntry
}

type s3TableEntry struct {
	schema  s3TableSchema
	iceberg *iceberg.Schema
	tbl     *table.Table
}

func init() { bench.Register(S3) }

func defineS3(d *bench.Def) error {
	w := &s3Workload{}
	w.catalogURI, _ = d.Param.String("catalog-uri", "http://localhost:8181", "Iceberg REST catalog URL.")
	w.warehouse, _ = d.Param.String("warehouse", "s3://warehouse", "S3 warehouse location; the bucket must exist.")
	w.namespace, _ = d.Param.String("namespace", "tpcds", "Iceberg namespace to create and load tables into.")
	w.endpoint, _ = d.Param.String("s3-endpoint", "", "S3 endpoint override; empty uses AWS S3.")
	w.region, _ = d.Param.String("s3-region", "", "S3 region; empty uses the AWS default region.")
	w.scaleFactor, _ = d.Param.Float64("scale-factor", 1, "TPC-DS scale factor.")
	w.workers, _ = d.Param.Int("load-workers", 4, "Parallel Parquet writers per table.", bench.Min(1))
	w.reset, _ = d.Param.Bool("reset", true, "Drop existing tables in the namespace before creating them.")

	if w.scaleFactor <= 0 {
		return fmt.Errorf("%w: scale factor must be positive, got %g", s3ErrConfiguration, w.scaleFactor)
	}

	d.Drivers.Declare("default", bench.DriverConfig{Kind: bench.DriverS3, URL: w.endpointOrS3()})
	d.Execution.Step("create_tables", w.createTables)
	d.Execution.Step("load_data", w.load)
	d.Execution.Step("verify", w.verify)
	d.Execution.Step("close_catalog", w.closeCatalog, bench.Always(30*time.Second))

	return d.Execution.Err()
}

func (w *s3Workload) endpointOrS3() string {
	if w.endpoint == "" {
		return "s3://"
	}

	return w.endpoint
}

// properties carries non-secret S3 options; credentials come from the default
// AWS credential chain (environment or profile), never from workload parameters.
func (w *s3Workload) properties() iceberg.Properties {
	props := iceberg.Properties{}
	if w.endpoint != "" {
		props[iceio.S3EndpointURL] = w.endpoint
	}

	if w.region != "" {
		props[iceio.S3Region] = w.region
	}

	return props
}

func (w *s3Workload) connect(ctx context.Context) error {
	if w.catalog != nil {
		return nil
	}

	cat, err := rest.NewCatalog(ctx, w.namespace, w.catalogURI,
		rest.WithWarehouseLocation(w.warehouse), rest.WithAdditionalProps(map[string]string(w.properties())))
	if err != nil {
		return err
	}

	w.catalog = cat

	return nil
}

func (w *s3Workload) createTables(ctx context.Context, b *bench.Bench) error {
	if err := w.connect(ctx); err != nil {
		return err
	}

	tables, err := readS3Schema()
	if err != nil {
		return err
	}

	if err := w.catalog.CreateNamespace(ctx, table.Identifier{w.namespace}, nil); err != nil &&
		!errors.Is(err, catalog.ErrNamespaceAlreadyExists) {
		return err
	}

	w.tables = make([]s3TableEntry, 0, len(tables))

	for _, schema := range tables {
		identifier := table.Identifier{w.namespace, schema.name}

		if w.reset {
			if err := w.catalog.DropTable(ctx, identifier); err != nil &&
				!errors.Is(err, catalog.ErrNoSuchTable) {
				return fmt.Errorf("drop %s: %w", schema.name, err)
			}
		}

		icebergSchema, err := table.ArrowSchemaToIcebergWithFreshIDs(schema.arrowSchema(), false)
		if err != nil {
			return fmt.Errorf("convert %s schema: %w", schema.name, err)
		}

		tbl, err := w.catalog.CreateTable(ctx, identifier, icebergSchema,
			catalog.WithLocation(strings.TrimRight(w.warehouse, "/")+"/"+w.namespace+"/"+schema.name),
			catalog.WithProperties(iceberg.Properties{"format-version": "2"}))
		if err != nil {
			return fmt.Errorf("create %s: %w", schema.name, err)
		}

		w.tables = append(w.tables, s3TableEntry{schema: schema, iceberg: icebergSchema, tbl: tbl})
	}

	b.Log.Info("TPC-DS Iceberg tables created", "namespace", w.namespace, "tables", len(w.tables))

	return nil
}

func (w *s3Workload) load(ctx context.Context, b *bench.Bench) error {
	if len(w.tables) == 0 {
		if err := w.createTables(ctx, b); err != nil {
			return err
		}
	}

	for i := range w.tables {
		entry := &w.tables[i]

		source, err := tpcdsgen.NewBatchSource(entry.schema.name, w.scaleFactor)
		if err != nil {
			return err
		}

		schema := entry.schema.arrowSchema()
		location := strings.TrimRight(entry.tbl.Location(), "/") + "/data"

		paths, rows, err := s3.InsertTyped(ctx, w.properties(), location, schema,
			source, w.workers, s3.TextRowConverter(schema))
		if err != nil {
			return fmt.Errorf("load %s: %w", entry.schema.name, err)
		}

		txn := entry.tbl.NewTransaction()
		if err := txn.AddFiles(ctx, paths, nil, false); err != nil {
			return fmt.Errorf("add %s files: %w", entry.schema.name, err)
		}

		entry.tbl, err = txn.Commit(ctx)
		if err != nil {
			return fmt.Errorf("commit %s: %w", entry.schema.name, err)
		}

		b.Log.Info("TPC-DS table committed", "table", w.namespace+"."+entry.schema.name,
			"snapshot", entry.tbl.CurrentSnapshot().SnapshotID, "files", len(paths), "rows", rows)
	}

	return nil
}

func (w *s3Workload) verify(ctx context.Context, b *bench.Bench) error {
	if len(w.tables) == 0 {
		return fmt.Errorf("%w: no tables loaded; include create_tables and load_data", s3ErrConfiguration)
	}

	for i := range w.tables {
		entry := &w.tables[i]

		if err := entry.tbl.Refresh(ctx); err != nil {
			return fmt.Errorf("refresh %s: %w", entry.schema.name, err)
		}

		scan := entry.tbl.Scan(table.WithMaxConcurrency(1))
		_, records, err := scan.ToArrowRecords(ctx)
		if err != nil {
			scan.Close()

			return fmt.Errorf("scan %s: %w", entry.schema.name, err)
		}

		var rows int64
		for record, readErr := range records {
			if readErr != nil {
				scan.Close()

				return fmt.Errorf("read %s: %w", entry.schema.name, readErr)
			}

			rows += record.NumRows()
			record.Release()
		}

		scan.Close()

		if rows == 0 {
			return fmt.Errorf("%w: table %s is empty", s3ErrConfiguration, entry.schema.name)
		}

		b.Log.Info("TPC-DS table verified", "table", w.namespace+"."+entry.schema.name, "rows", rows)
	}

	return nil
}

func (w *s3Workload) closeCatalog(context.Context, *bench.Bench) error {
	if w.catalog != nil {
		return w.catalog.Close()
	}

	return nil
}
