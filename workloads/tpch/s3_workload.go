package tpch

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/decimal128"
	"github.com/apache/iceberg-go/catalog"
	"github.com/apache/iceberg-go/catalog/rest"
	"github.com/apache/iceberg-go/table"

	"github.com/stroppy-io/stroppy/v6/pkg/bench"
	"github.com/stroppy-io/stroppy/v6/pkg/driver/s3"
	"github.com/stroppy-io/stroppy/v6/pkg/gen"
	"github.com/stroppy-io/stroppy/v6/pkg/icebergs3"
	"github.com/stroppy-io/stroppy/v6/workloads/tpch/tpchgen"
)

// S3 loads the eight TPC-H tables as Iceberg v2 tables on S3: rows come from
// the canonical generator, Parquet files stream through the shared S3 driver,
// and snapshots commit through an Iceberg REST catalog. Query execution is left
// to engine workloads that read the same catalog.
var (
	S3 = bench.Test{Name: "tpch/s3", Define: defineS3, Source: publication("S3")}

	errS3Schema        = icebergs3.ErrSchema
	errS3Configuration = icebergs3.ErrConfiguration
	errS3Value         = errors.New("tpch/s3: generated value does not match column type")
)

type s3Workload struct {
	catalogURI             string
	catalogWarehouse       string
	catalogCredential      string
	catalogScope           string
	catalogOAuth2ServerURI string
	transportBase          http.RoundTripper
	warehouse              string
	namespace              string
	endpoint               string
	region                 string

	scaleFactor  float64
	workers      int
	fileRows     int
	rowGroupRows int
	loadRetries  int
	reset        bool
	fresh        bool
	provisioned  bool
	identities   map[string]icebergs3.TableIdentity

	catalog *rest.Catalog
	tables  []icebergs3.Table
	report  s3LoadReport
}

// s3LoadReport is the dataset identity consumed by query tooling. It describes
// what was written, not how fast.
type s3LoadReport struct {
	CatalogURI       string        `json:"catalog_uri"`
	CatalogWarehouse string        `json:"catalog_warehouse"`
	Warehouse        string        `json:"warehouse"`
	Namespace        string        `json:"namespace"`
	ScaleFactor      float64       `json:"scale_factor"`
	Workers          int           `json:"load_workers"`
	Tables           []s3TableStat `json:"tables"`
	TotalRows        int64         `json:"total_rows"`
	TotalFiles       int           `json:"total_files"`
	TotalBytes       int64         `json:"total_bytes"`
	GenerateSeconds  float64       `json:"generate_seconds"`
	WriteSeconds     float64       `json:"write_seconds"`
	SchemaSHA256     string        `json:"schema_sha256"`
	CompletedAt      *time.Time    `json:"load_completed_at,omitempty"`
}

type s3TableStat struct {
	Name             string `json:"name"`
	Location         string `json:"location"`
	Rows             int64  `json:"rows"`
	Files            int    `json:"files"`
	Bytes            int64  `json:"bytes"`
	UUID             string `json:"uuid"`
	SnapshotID       int64  `json:"snapshot_id"`
	metadataLocation string
	liveSnapshot     int64
}

func init() { bench.Register(S3) }

func defineS3(d *bench.Def) error {
	w := &s3Workload{}

	w.parameters(d, bench.DriverS3)
	w.scaleFactor, _ = d.Param.Float64("scale-factor", 1, "TPC-H scale factor.")
	w.workers, _ = d.Param.Int("load-workers", 4, "Parallel Parquet writers per table.", bench.Min(1))

	var resetInfo bench.ParamInfo

	w.reset, resetInfo = d.Param.Bool(
		"reset", true, "Drop and purge existing tables in the namespace before creating them.")

	// The load step opens tables when create_tables is filtered out. Reusing
	// that path must not reset the dataset implicitly, and appending a full
	// generated set to an existing table duplicates every row. Require an
	// explicit append intent instead of silently doing either.
	if d.Execution.Enabled("load_data") && !d.Execution.Enabled("create_tables") &&
		(!resetInfo.Explicit() || w.reset) {
		return fmt.Errorf("%w: load_data without create_tables requires --reset=false to append",
			errS3Configuration)
	}

	if !d.Execution.Enabled("create_tables") {
		w.reset = false
	}

	if err := w.validate(); err != nil {
		return err
	}

	w.declareReport(d)

	d.Drivers.Declare("default", bench.DriverConfig{Kind: bench.DriverS3, URL: w.endpointOrS3()})

	d.Execution.Step("create_tables", w.createTables)
	d.Execution.Step("load_data", w.load)
	d.Execution.Step("verify", w.verify)

	d.Execution.Step("close_catalog", w.closeCatalog, bench.Always(30*time.Second))

	return d.Execution.Err()
}

func (w *s3Workload) validate() error {
	if math.IsNaN(w.scaleFactor) || math.IsInf(w.scaleFactor, 0) || w.scaleFactor <= 0 {
		return fmt.Errorf("%w: scale factor must be finite and positive, got %g", errS3Configuration, w.scaleFactor)
	}

	// c_custkey and o_custkey are Iceberg INT; DBGEN emits 150,000 customers per scale unit.
	if math.Floor(150_000*w.scaleFactor) > math.MaxInt32 {
		return fmt.Errorf("%w: scale factor %g exceeds the Iceberg customer key range", errS3Configuration, w.scaleFactor)
	}

	return w.config().Validate()
}

func (w *s3Workload) parameters(d *bench.Def, driver bench.DriverTypeName) {
	w.catalogURI, _ = d.Param.String("catalog-uri", "http://localhost:8181", "Iceberg REST catalog URL.")
	w.catalogWarehouse, _ = d.Param.String("catalog-warehouse", "",
		"Iceberg REST catalog warehouse identifier; empty uses the warehouse location.")
	w.catalogCredential, _ = d.Param.String("catalog-credential", "",
		"Iceberg REST OAuth2 credential as client_id:client_secret.", bench.Secret())
	w.catalogScope, _ = d.Param.String("catalog-scope", "",
		"Iceberg REST OAuth2 scope; empty uses the iceberg-go default.")
	w.catalogOAuth2ServerURI, _ = d.Param.String("catalog-oauth2-server-uri", "",
		"Iceberg REST OAuth2 token endpoint override.")

	var warehouseInfo bench.ParamInfo

	w.warehouse, warehouseInfo = d.Param.String("warehouse", "s3://warehouse",
		"S3 warehouse; Impala defaults to s3a://warehouse.")
	if driver == bench.DriverImpala && !warehouseInfo.Explicit() {
		w.warehouse = "s3a://warehouse"
	}

	w.namespace, _ = d.Param.String("namespace", "tpch",
		"Iceberg namespace to create and load tables into; built-in Impala registrations expect tpch.")
	w.endpoint, _ = d.Param.String("s3-endpoint", "", "S3 endpoint override; empty uses AWS S3.")
	w.region, _ = d.Param.String("s3-region", "", "S3 region; empty uses the AWS default region.")
	w.fileRows, _ = d.Param.Int("file-rows", 65536,
		"Rows per Parquet file; larger files reduce lakehouse scan overhead.", bench.Min(1))
	w.rowGroupRows, _ = d.Param.Int("row-group-rows", 1_000_000,
		"Maximum rows per Parquet row group; capped by --file-rows. One open row group stays in memory per active writer.",
		bench.Min(1))
	w.loadRetries, _ = d.Param.Int("load-retries", 2,
		"Retry a table load from a fresh source after a transient S3 insert error when reset is enabled.",
		bench.Min(0), bench.Max(100))
}

func (w *s3Workload) declareReport(d *bench.Def) {
	w.report = s3LoadReport{
		CatalogURI: icebergs3.RedactURL(w.catalogURI), Warehouse: icebergs3.RedactURL(w.warehouse),
		CatalogWarehouse: icebergs3.RedactURL(w.config().CatalogWarehouseName()),
		Namespace:        w.namespace, ScaleFactor: w.scaleFactor, Workers: w.workers,
	}

	d.Report.Contribute("tpch.s3_load", 1, w.loadContribution)
	d.Report.Render("tpch.s3_load", renderS3Load)
}

func (w *s3Workload) config() *icebergs3.Config {
	return &icebergs3.Config{
		CatalogURI: w.catalogURI, CatalogWarehouse: w.catalogWarehouse,
		CatalogCredential: w.catalogCredential, CatalogScope: w.catalogScope,
		CatalogOAuth2ServerURI: w.catalogOAuth2ServerURI, TransportBase: w.transportBase,
		Warehouse: w.warehouse, Namespace: w.namespace, Endpoint: w.endpoint, Region: w.region,
	}
}

func (w *s3Workload) endpointOrS3() string { return w.config().EndpointOrS3() }

func (w *s3Workload) dataLocation(name string) string { return w.config().DataLocation(name) }

func (w *s3Workload) connect(ctx context.Context) error {
	if w.catalog != nil {
		return nil
	}

	cat, err := w.config().Connect(ctx)
	if err != nil {
		return err
	}

	w.catalog = cat

	return nil
}

func (w *s3Workload) loadContribution(_ bench.ReportContext) (bench.ReportContribution, error) {
	value := w.report
	value.Tables = append([]s3TableStat(nil), w.report.Tables...)
	value.TotalRows, value.TotalFiles, value.TotalBytes = 0, 0, 0

	for _, table := range value.Tables {
		value.TotalRows += table.Rows
		value.TotalFiles += table.Files
		value.TotalBytes += table.Bytes
	}

	return bench.ReportContribution{Data: value}, nil
}

func renderS3Load(writer io.Writer, data json.RawMessage) error {
	var value s3LoadReport
	if err := json.Unmarshal(data, &value); err != nil {
		return err
	}

	_, err := fmt.Fprintf(writer, "TPC-H S3 load @%g: %d tables, %d files, %d bytes, schema %s\n",
		value.ScaleFactor, len(value.Tables), value.TotalFiles, value.TotalBytes, shortHash(value.SchemaSHA256))

	return err
}

func shortHash(hash string) string {
	if len(hash) > 12 {
		return hash[:12]
	}

	return hash
}

func (w *s3Workload) createTables(ctx context.Context, b *bench.Bench) (err error) {
	defer func() {
		err = errors.Join(err, w.closeCatalog(context.Background(), b))
	}()

	if err := w.ensureTables(ctx, w.reset); err != nil {
		return err
	}

	b.Log.Info("TPC-H Iceberg tables created", "namespace", w.namespace, "tables", len(w.tables))

	return nil
}

func (w *s3Workload) ensureTables(ctx context.Context, reset bool) error {
	tables, err := w.prepareCatalog(ctx)
	if err != nil {
		return err
	}

	cfg := w.config()
	if reset {
		if err := cfg.ResetTables(ctx, w.catalog, tables); err != nil {
			return err
		}
	} else if w.fresh {
		if err := checkFreshTables(ctx, w.namespace, w.catalog.LoadTable); err != nil {
			return err
		}
	}

	w.tables = make([]icebergs3.Table, 0, len(tables))

	for _, schema := range tables {
		var (
			entry icebergs3.Table
			err   error
		)
		if reset || w.fresh {
			entry, err = cfg.CreateTable(ctx, w.catalog, schema)
		} else {
			entry, err = cfg.ProvisionTable(ctx, w.catalog, schema, false)
		}

		if err != nil {
			return err
		}

		w.tables = append(w.tables, entry)
	}

	w.rememberTableIdentities()
	w.provisioned = true

	return nil
}

// Refuse a partially populated namespace before creating even the first table.
func checkFreshTables(ctx context.Context, namespace string,
	load func(context.Context, table.Identifier) (*table.Table, error),
) error {
	for _, name := range tpchTables {
		_, err := load(ctx, table.Identifier{namespace, name})
		if err == nil {
			return fmt.Errorf("%w: %s.%s exists; use --load-report or explicitly reset", errS3Configuration, namespace, name)
		}

		if !errors.Is(err, catalog.ErrNoSuchTable) {
			return err
		}
	}

	return nil
}

func (w *s3Workload) rememberTableIdentities() {
	identities := make(map[string]icebergs3.TableIdentity, len(w.tables))
	for i := range w.tables {
		entry := &w.tables[i]
		identities[entry.Schema.Name] = icebergs3.IdentityOf(entry.Tbl)
	}

	w.identities = identities
}

func (w *s3Workload) reopenTables(ctx context.Context) error {
	if len(w.identities) == 0 {
		return fmt.Errorf("%w: no provisioned tables to reopen", errS3Configuration)
	}

	if err := w.connect(ctx); err != nil {
		return err
	}

	tables, err := w.loadSchema()
	if err != nil {
		return err
	}

	cfg := w.config()
	w.tables = make([]icebergs3.Table, 0, len(tables))

	for _, schema := range tables {
		expected, ok := w.identities[schema.Name]
		if !ok {
			return fmt.Errorf("%w: no provisioned identity for %s", errS3Configuration, schema.Name)
		}

		entry, err := cfg.ReopenTable(ctx, w.catalog, schema, expected)
		if err != nil {
			return err
		}

		w.tables = append(w.tables, entry)
	}

	return nil
}

func (w *s3Workload) prepareCatalog(ctx context.Context) ([]icebergs3.Schema, error) {
	if err := w.connect(ctx); err != nil {
		return nil, err
	}

	tables, err := w.loadSchema()
	if err != nil {
		return nil, err
	}

	if err := w.catalog.CreateNamespace(ctx, table.Identifier{w.namespace}, nil); err != nil &&
		!errors.Is(err, catalog.ErrNamespaceAlreadyExists) {
		return nil, err
	}

	return tables, nil
}

func (w *s3Workload) loadSchema() ([]icebergs3.Schema, error) {
	schemaBytes, err := files.ReadFile("pg.sql")
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errS3Schema, err)
	}

	tables, err := icebergs3.ParseSchema(schemaBytes)
	if err != nil {
		return nil, err
	}

	if len(tables) != len(tpchTables) {
		return nil, fmt.Errorf("%w: expected %d tables, parsed %d", errS3Schema, len(tpchTables), len(tables))
	}

	for i, table := range tables {
		if table.Name != tpchTables[i] {
			return nil, fmt.Errorf("%w: table %d is %s, want %s", errS3Schema, i, table.Name, tpchTables[i])
		}
	}

	w.report.SchemaSHA256 = tpchSchemaHash(schemaBytes)

	return tables, nil
}

func tpchSchemaHash(schemaBytes []byte) string {
	ddl := strings.Join(bench.ParseSQL(string(schemaBytes)).Section("create_schema"), "\n")
	sum := sha256.Sum256([]byte(ddl))

	return hex.EncodeToString(sum[:])
}

func (w *s3Workload) load(ctx context.Context, b *bench.Bench) (err error) {
	defer func() {
		err = errors.Join(err, w.closeCatalog(context.Background(), b))
	}()

	if w.provisioned {
		if err := w.reopenTables(ctx); err != nil {
			return err
		}
	} else if err := w.ensureTables(ctx, false); err != nil {
		return err
	}

	for i := range w.tables {
		if err := w.loadTable(ctx, b, &w.tables[i]); err != nil {
			return err
		}
	}

	w.recordLoadCompletion()
	w.rememberTableIdentities()
	w.provisioned = true

	return nil
}

// A non-purging load is fresh only when every table started without a snapshot.
func (w *s3Workload) recordLoadCompletion() {
	for _, name := range tpchTables {
		before, ok := w.identities[name]
		if !ok || before.SnapshotID != 0 {
			return
		}
	}

	now := time.Now().UTC()
	w.report.CompletedAt = &now
}

func (w *s3Workload) loadTable(ctx context.Context, b *bench.Bench, entry *icebergs3.Table) error {
	cfg := w.config()

	result, err := cfg.LoadTable(ctx, entry, icebergs3.LoadOptions{
		Workers: w.workers, FileRows: w.fileRows, RowGroupRows: w.rowGroupRows,
		Retries: w.loadRetries, Reset: w.reset,
		Source: func() (gen.BatchSource, error) {
			return tpchgen.NewBatchSource(entry.Schema.Name, w.scaleFactor)
		},
		Convert: tpchS3RowConverter,
		OnRetry: func(attempt int, table string) {
			b.Log.Warn("retrying TPC-H table load after transient S3 error",
				"table", table, "attempt", attempt+1)
		},
	})
	if err != nil {
		return err
	}

	location := w.dataLocation(entry.Schema.Name)
	w.report.Tables = append(w.report.Tables, s3TableStat{
		Name: entry.Schema.Name, Location: location,
		Rows: result.Rows, Files: len(result.Paths),
		Bytes: result.Bytes, UUID: icebergs3.IdentityOf(entry.Tbl).UUID, SnapshotID: entry.Tbl.CurrentSnapshot().SnapshotID,
	})
	w.report.GenerateSeconds += result.GenerateSeconds
	w.report.WriteSeconds += result.WriteSeconds

	b.Log.Info("TPC-H table committed", "table", w.namespace+"."+entry.Schema.Name,
		"snapshot", entry.Tbl.CurrentSnapshot().SnapshotID, "files", len(result.Paths),
		"rows", result.Rows, "bytes", result.Bytes)

	return nil
}

func (w *s3Workload) verify(ctx context.Context, b *bench.Bench) (err error) {
	if !w.provisioned || len(w.identities) == 0 {
		return fmt.Errorf("%w: no tables loaded; include create_tables and load_data", errS3Configuration)
	}

	defer func() {
		err = errors.Join(err, w.closeCatalog(context.Background(), b))
	}()

	if err := w.reopenTables(ctx); err != nil {
		return err
	}

	cfg := w.config()

	for i := range w.tables {
		entry := &w.tables[i]

		rows, err := cfg.VerifyTable(ctx, entry)
		if err != nil {
			return err
		}

		if w.fresh {
			if rows != w.report.Tables[i].Rows {
				return fmt.Errorf("%w: %s row count differs from load", errS3Configuration, entry.Schema.Name)
			}

			w.report.Tables[i].metadataLocation = entry.Tbl.MetadataLocation()
		}

		b.Log.Info("TPC-H table verified", "table", w.namespace+"."+entry.Schema.Name, "rows", rows)
	}

	return nil
}

func (w *s3Workload) closeCatalog(context.Context, *bench.Bench) error {
	if w.catalog == nil {
		return nil
	}

	err := w.catalog.Close()
	w.catalog = nil
	w.tables = nil

	return err
}

// tpchS3RowConverter adapts tpchgen's typed rows to the Arrow schema parsed
// from pg.sql: int64 keys widen/narrow to the declared integer, money and
// quantities become decimal(12,2), and generated date strings become Date32.
func tpchS3RowConverter(schema *arrow.Schema) s3.RowConverter {
	return func(row []any) error {
		if len(row) != schema.NumFields() {
			return fmt.Errorf("%w: row has %d cells, schema has %d",
				errS3Value, len(row), schema.NumFields())
		}

		for i, value := range row {
			if value == nil {
				continue
			}

			field := schema.Field(i)

			converted, err := convertTPCHValue(field.Type, value)
			if err != nil {
				return fmt.Errorf("%w: column %s: %w", errS3Value, field.Name, err)
			}

			row[i] = converted
		}

		return nil
	}
}

func convertTPCHValue(typ arrow.DataType, value any) (any, error) {
	switch field := typ.(type) {
	case *arrow.Int32Type:
		v, ok := value.(int64)
		if !ok || v < math.MinInt32 || v > math.MaxInt32 {
			return nil, fmt.Errorf("%w: cannot convert %T %v to int32", errS3Value, value, value)
		}

		return int32(v), nil
	case *arrow.Int64Type:
		v, ok := value.(int64)
		if !ok {
			return nil, fmt.Errorf("%w: cannot convert %T %v to int64", errS3Value, value, value)
		}

		return v, nil
	case *arrow.StringType:
		v, ok := value.(string)
		if !ok {
			return nil, fmt.Errorf("%w: cannot convert %T %v to string", errS3Value, value, value)
		}

		return v, nil
	case *arrow.Date32Type:
		text, ok := value.(string)
		if !ok {
			return nil, fmt.Errorf("%w: cannot convert %T %v to date", errS3Value, value, value)
		}

		parsed, err := time.Parse("2006-01-02", strings.TrimSpace(text))
		if err != nil {
			return nil, err
		}

		return arrow.Date32FromTime(parsed), nil
	case *arrow.Decimal128Type:
		var text string

		switch v := value.(type) {
		case int64:
			text = strconv.FormatInt(v, 10)
		case float64:
			text = strconv.FormatFloat(v, 'f', int(field.Scale), 64)
		case string:
			text = strings.TrimSpace(v)
		default:
			return nil, fmt.Errorf("%w: cannot convert %T %v to decimal", errS3Value, value, value)
		}

		return decimal128.FromString(text, field.Precision, field.Scale)
	default:
		return nil, fmt.Errorf("%w: unsupported Arrow type %s", errS3Value, typ)
	}
}
