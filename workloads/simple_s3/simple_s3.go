package simple_s3

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"strings"
	"time"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/iceberg-go"
	"github.com/apache/iceberg-go/catalog"
	"github.com/apache/iceberg-go/catalog/rest"
	iceio "github.com/apache/iceberg-go/io"
	"github.com/apache/iceberg-go/table"
	"github.com/google/uuid"

	"github.com/stroppy-io/stroppy/v6/pkg/bench"
	"github.com/stroppy-io/stroppy/v6/pkg/driver/s3"
	"github.com/stroppy-io/stroppy/v6/pkg/gen"
)

var (
	Test             = bench.Test{Name: "simple-s3", Define: define, Source: publication("Test")}
	errConfiguration = errors.New("simple-s3: invalid configuration")
	errVerification  = errors.New("simple-s3: stored data does not match generated rows")
)

const (
	defaultRows         int64 = 1000
	sourceBatchRows           = 4096
	catalogCloseTimeout       = 30 * time.Second
	seed                      = 0xC0FFEE
	valueMax            int64 = 999
	valueColumn               = 2
)

type workload struct {
	catalogURI, warehouse, namespace, tableName, endpoint string
	rows                                                  int64
	workers                                               int
	verify                                                bool
	cat                                                   *rest.Catalog
	table                                                 *table.Table
}

func init() { bench.Register(Test) }

func define(d *bench.Def) (err error) {
	w := &workload{}

	// Close the workload-owned catalog even when step filters exclude the
	// close_catalog step; a filtered run still opens it for create/load/verify.
	defer func() {
		err = errors.Join(err, w.closeCatalog(context.Background(), nil))
	}()

	w.catalogURI, _ = d.Param.String("catalog-uri", "http://localhost:8181", "Iceberg REST catalog URL.")
	w.warehouse, _ = d.Param.String("warehouse", "s3://warehouse", "S3 warehouse location; the bucket must exist.")
	w.namespace, _ = d.Param.String("namespace", "stroppy", "Iceberg namespace.")
	w.tableName, _ = d.Param.String("table", "", "New table name; empty selects a unique name.")
	w.endpoint, _ = d.Param.String("s3-endpoint", "", "S3 endpoint override; empty uses AWS S3.")
	w.rows, _ = d.Param.Int64("rows", defaultRows, "Number of generated rows.", bench.Min(int64(1)))
	w.workers, _ = d.Param.Int("load-workers", 1, "Parallel Parquet writers.", bench.Min(1))

	w.verify, _ = d.Param.Bool("verify", true, "Read the committed snapshot and verify every generated row.")
	if err := w.validate(); err != nil {
		return err
	}

	endpoint := w.endpoint
	if endpoint == "" {
		endpoint = "s3://"
	}

	ref := d.Drivers.Declare("default", bench.DriverConfig{Kind: bench.DriverS3, URL: endpoint})
	if ref.Kind() != bench.DriverS3 {
		return fmt.Errorf("%w: requires the s3 driver", errConfiguration)
	}

	d.Execution.Step("create_table", w.create)
	d.Execution.Step("load_data", w.load)

	if w.verify {
		d.Execution.Step("verify", w.check)
	}

	d.Execution.Step("close_catalog", w.closeCatalog, bench.Always(catalogCloseTimeout))

	return d.Execution.Err()
}

func (w *workload) validate() error {
	location, err := url.Parse(w.warehouse)
	if err != nil || location.Scheme != "s3" || location.Host == "" || location.RawQuery != "" || location.Fragment != "" {
		return fmt.Errorf("%w: warehouse must be s3://bucket/prefix", errConfiguration)
	}

	if strings.ContainsAny(w.namespace+w.tableName, "/\\.") || w.namespace == "" {
		return fmt.Errorf("%w: namespace and table must be simple identifiers", errConfiguration)
	}

	return nil
}

func (w *workload) properties() iceberg.Properties {
	props := iceberg.Properties{}
	if w.endpoint != "" {
		props[iceio.S3EndpointURL] = w.endpoint
	}

	return props
}

func (w *workload) connect(ctx context.Context) error {
	if w.cat != nil {
		return nil
	}

	cat, err := rest.NewCatalog(ctx, "stroppy", w.catalogURI,
		rest.WithWarehouseLocation(w.warehouse), rest.WithAdditionalProps(w.properties()))
	if err != nil {
		return err
	}

	w.cat = cat

	return nil
}

func (w *workload) create(ctx context.Context, b *bench.Bench) error {
	if err := w.connect(ctx); err != nil {
		return err
	}

	err := w.cat.CreateNamespace(ctx, table.Identifier{w.namespace}, nil)
	if err != nil && !errors.Is(err, catalog.ErrNamespaceAlreadyExists) {
		return err
	}

	if w.tableName == "" {
		w.tableName = "simple_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	}

	schema, err := table.ArrowSchemaToIcebergWithFreshIDs(s3.ArrowSchema(rowsSource(w.rows).Schema()), false)
	if err != nil {
		return err
	}

	w.table, err = w.cat.CreateTable(ctx, table.Identifier{w.namespace, w.tableName}, schema,
		catalog.WithLocation(strings.TrimRight(w.warehouse, "/")+"/"+w.namespace+"/"+w.tableName),
		catalog.WithProperties(iceberg.Properties{"format-version": "2"}))
	if err != nil {
		return err
	}

	b.Log.Info("Iceberg table created", "table", w.namespace+"."+w.tableName, "location", w.table.Location())

	return nil
}

func (w *workload) closeCatalog(context.Context, *bench.Bench) error {
	if w.cat == nil {
		return nil
	}

	err := w.cat.Close()
	w.cat = nil

	return err
}

func (w *workload) open(ctx context.Context) error {
	if w.table != nil {
		return nil
	}

	if w.tableName == "" {
		return fmt.Errorf("%w: --table is required when create_table is excluded", errConfiguration)
	}

	if err := w.connect(ctx); err != nil {
		return err
	}

	var err error

	w.table, err = w.cat.LoadTable(ctx, table.Identifier{w.namespace, w.tableName})

	return err
}

func (w *workload) load(ctx context.Context, b *bench.Bench) error {
	if err := w.open(ctx); err != nil {
		return err
	}
	// Each load gets an isolated prefix so a failed earlier upload cannot enter its snapshot.
	location := strings.TrimRight(w.table.Location(), "/") + "/data/" + uuid.NewString()
	if _, err := b.Insert(ctx, location, rowsSource(w.rows),
		bench.InsertMethod(bench.InsertNative), bench.LoadWorkers(w.workers)); err != nil {
		return err
	}

	storage, err := iceio.LoadFS(ctx, w.properties(), location)
	if err != nil {
		return err
	}

	if closer, ok := storage.(io.Closer); ok {
		defer closer.Close()
	}

	list, ok := storage.(iceio.ListableIO)
	if !ok {
		return errConfiguration
	}

	var paths []string

	err = list.WalkDir(location, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}

		if !entry.IsDir() && strings.HasSuffix(path, ".parquet") {
			paths = append(paths, path)
		}

		return nil
	})
	if err != nil {
		return err
	}

	if len(paths) == 0 {
		return fmt.Errorf("%w: no uploaded Parquet files", errVerification)
	}

	txn := w.table.NewTransaction()
	if err := txn.AddFiles(ctx, paths, nil, false); err != nil {
		return err
	}

	w.table, err = txn.Commit(ctx)
	if err != nil {
		return err
	}

	b.Log.Info("Iceberg snapshot committed", "table", w.namespace+"."+w.tableName,
		"snapshot", w.table.CurrentSnapshot().SnapshotID, "files", len(paths), "rows", w.rows)

	return nil
}

func (w *workload) check(ctx context.Context, b *bench.Bench) error {
	if err := w.open(ctx); err != nil {
		return err
	}

	if err := w.table.Refresh(ctx); err != nil {
		return err
	}

	scan := w.table.Scan(table.WithMaxConcurrency(1))
	defer scan.Close()

	_, records, err := scan.ToArrowRecords(ctx)
	if err != nil {
		return err
	}

	var count int64

	seen := make(map[int64]struct{}, w.rows)

	for record, readErr := range records {
		if readErr != nil {
			return readErr
		}

		err = verifyRecord(record, w.rows, seen)
		count += record.NumRows()
		record.Release()

		if err != nil {
			return err
		}
	}

	if count != w.rows {
		return fmt.Errorf("%w: expected %d rows, got %d", errVerification, w.rows, count)
	}

	b.Log.Info("Iceberg rows verified", "table", w.namespace+"."+w.tableName, "rows", count)

	return nil
}

func verifyRecord(record arrow.RecordBatch, rows int64, seen map[int64]struct{}) error {
	ids, idsOK := record.Column(0).(*array.Int64)
	labels, labelsOK := record.Column(1).(*array.String)

	values, valuesOK := record.Column(valueColumn).(*array.Int64)
	if !idsOK || !labelsOK || !valuesOK {
		return errVerification
	}

	field := valueField()

	for row := range int(record.NumRows()) {
		id := ids.Value(row)
		if ids.IsNull(row) || labels.IsNull(row) || values.IsNull(row) || id < 1 || id > rows ||
			labels.Value(row) != fmt.Sprintf("row-%d", id) || values.Value(row) != field.Int64(uint64(id-1), 0, valueMax) {
			return errVerification
		}

		if _, duplicate := seen[id]; duplicate {
			return fmt.Errorf("%w: duplicate id %d", errVerification, id)
		}

		seen[id] = struct{}{}
	}

	return nil
}

func valueField() gen.Field { return gen.New(seed).Domain("simple-s3/rows@1").Field("value") }

func rowsSource(count int64) *gen.IndexedSource {
	type row struct {
		ID    int64  `db:"id"`
		Label string `db:"label"`
		Value int64  `db:"value"`
	}

	field := valueField()

	return gen.FromRows(count, func(entity uint64) (row, error) {
		id := int64(entity) + 1 //nolint:gosec // entity is bounded by the positive int64 row count.

		return row{ID: id, Label: fmt.Sprintf("row-%d", id), Value: field.Int64(entity, 0, valueMax)}, nil
	}, gen.BatchRows(sourceBatchRows))
}
