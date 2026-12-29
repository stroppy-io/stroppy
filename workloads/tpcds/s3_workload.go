package tpcds

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/apache/iceberg-go"
	"github.com/apache/iceberg-go/catalog"
	"github.com/apache/iceberg-go/catalog/rest"
	"github.com/apache/iceberg-go/table"

	"github.com/stroppy-io/stroppy/v6/pkg/bench"
	"github.com/stroppy-io/stroppy/v6/pkg/driver/s3"
	"github.com/stroppy-io/stroppy/v6/pkg/gen"
	"github.com/stroppy-io/stroppy/v6/pkg/icebergs3"
	"github.com/stroppy-io/stroppy/v6/pkg/report"
	"github.com/stroppy-io/stroppy/v6/workloads/tpcds/tpcdsgen"
)

// S3 loads the 24 TPC-DS tables as Iceberg v2 tables on S3: rows come from the
// canonical generator, Parquet files stream through the shared S3 driver, and
// snapshots commit through an Iceberg REST catalog. Query execution is left to
// engine workloads that read the same catalog.
var (
	S3 = bench.Test{Name: "tpcds/s3", Define: defineS3, Source: publication("S3")}

	errS3Schema        = icebergs3.ErrSchema
	errS3Configuration = icebergs3.ErrConfiguration
)

// attemptCleanupTimeout bounds detached maintenance cleanup after cancellation.
const attemptCleanupTimeout = 30 * time.Second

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
	provisioned  bool
	fresh        bool
	identities   map[string]icebergs3.TableIdentity

	catalog *rest.Catalog
	tables  []icebergs3.Table
	report  s3LoadReport
}

type s3LoadReport struct {
	CatalogURI       string        `json:"catalog_uri"`
	CatalogWarehouse string        `json:"catalog_warehouse"`
	LoadSeconds      float64       `json:"load_seconds,omitempty"`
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
}

type s3TableStat struct {
	Name       string `json:"name"`
	Location   string `json:"location"`
	Rows       int64  `json:"rows"`
	Files      int    `json:"files"`
	Bytes      int64  `json:"bytes"`
	UUID       string `json:"uuid"`
	SnapshotID int64  `json:"snapshot_id"`
}

func init() { bench.Register(S3) }

func (w *s3Workload) catalogParameters(d *bench.Def, driver bench.DriverTypeName, enabled bool) error {
	var err error

	// A namespace flag must never appear to redirect unqualified maintenance SQL.
	// Ambient settings may belong to a separate loader invocation.
	param := func(name, fallback, description string, opts ...bench.ParamOption) string {
		value, info := d.Param.String(name, fallback, description, opts...)
		if !enabled && (info.Source == bench.ParamSourceCLI || info.Source == bench.ParamSourceConfig) {
			err = fmt.Errorf("%w: --%s requires --load-report", errLoadReport, name)
		}

		return value
	}

	var mask []bench.ParamOption
	if !enabled {
		mask = []bench.ParamOption{bench.Secret()}
	}

	w.catalogURI = param("catalog-uri", "http://localhost:8181",
		"Iceberg REST catalog URL.", bench.Secret())
	w.catalogWarehouse = param("catalog-warehouse", "",
		"Iceberg REST catalog warehouse identifier; empty uses the warehouse location.", bench.Secret())
	w.catalogCredential = param("catalog-credential", "",
		"Iceberg REST OAuth2 credential as client_id:client_secret.", bench.Secret())
	w.catalogScope = param("catalog-scope", "",
		"Iceberg REST OAuth2 scope; empty uses the iceberg-go default.")
	w.catalogOAuth2ServerURI = param("catalog-oauth2-server-uri", "",
		"Iceberg REST OAuth2 token endpoint override.", bench.Secret())

	warehouse := "s3://warehouse"
	if driver == bench.DriverImpala {
		warehouse = "s3a://warehouse"
	}

	w.warehouse = param("warehouse", warehouse, "S3 warehouse location; Impala defaults to s3a://warehouse.", mask...)
	w.namespace = param("namespace", "tpcds", "Iceberg namespace of the TPC-DS tables.")
	w.endpoint = param("s3-endpoint", "", "S3 endpoint override; empty uses AWS S3.", bench.Secret())
	w.region = param("s3-region", "", "S3 region; empty uses the AWS default region.")

	return err
}

func defineS3(d *bench.Def) error {
	w := &s3Workload{}
	if err := w.catalogParameters(d, bench.DriverS3, true); err != nil {
		return err
	}

	w.scaleFactor, _ = d.Param.Float64("scale-factor", 1, "TPC-DS scale factor.")
	w.workers, _ = d.Param.Int("load-workers", 4, "Parallel Parquet writers per table.", bench.Min(1))
	w.fileRows, _ = d.Param.Int("file-rows", 65536,
		"Rows per Parquet file; larger files reduce lakehouse scan overhead.", bench.Min(1))
	w.rowGroupRows, _ = d.Param.Int("row-group-rows", 1_000_000,
		"Maximum rows per Parquet row group; capped by --file-rows. One open row group stays in memory per active writer.",
		bench.Min(1))
	w.loadRetries, _ = d.Param.Int("load-retries", 2,
		"Retry a table load from a fresh source after a transient S3 insert error when reset is enabled.",
		bench.Min(0), bench.Max(100))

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

	if err := w.config().Validate(); err != nil {
		return err
	}

	if w.scaleFactor <= 0 {
		return fmt.Errorf("%w: scale factor must be positive, got %g", errS3Configuration, w.scaleFactor)
	}

	w.report = s3LoadReport{
		CatalogURI: icebergs3.RedactURL(w.catalogURI), Warehouse: icebergs3.RedactURL(w.warehouse),
		CatalogWarehouse: icebergs3.RedactURL(w.catalogWarehouseName()),
		Namespace:        w.namespace, ScaleFactor: w.scaleFactor, Workers: w.workers,
	}

	d.Report.Contribute("tpcds.s3_load", 1, w.loadContribution)
	d.Report.Render("tpcds.s3_load", renderS3Load)

	d.Drivers.Declare("default", bench.DriverConfig{Kind: bench.DriverS3, URL: w.endpointOrS3()})

	d.Execution.Step("create_tables", w.createTables)
	d.Execution.Step("load_data", w.load)
	d.Execution.Step("verify", w.verify)

	d.Execution.Step("close_catalog", w.closeCatalog, bench.Always(30*time.Second))

	return d.Execution.Err()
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

func (w *s3Workload) properties() iceberg.Properties { return w.config().Properties() }

func (w *s3Workload) catalogWarehouseName() string { return w.config().CatalogWarehouseName() }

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

func (w *s3Workload) loadContribution(snapshot bench.ReportContext) (bench.ReportContribution, error) {
	value := w.report
	if w.fresh && snapshot.Status == report.StatusCompleted && len(value.Tables) == len(tpcdsTables) {
		value.LoadSeconds = initialLoadSeconds(snapshot.Steps)
	}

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

	_, err := fmt.Fprintf(writer, "TPC-DS S3 load @%g: %d tables, %d files, %d bytes, schema %s\n",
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

	if w.reset {
		err := w.catalog.DropTable(ctx, table.Identifier{w.namespace, "stroppy_tpcds_refresh"})
		if err != nil && !errors.Is(err, catalog.ErrNoSuchTable) {
			return fmt.Errorf("reset maintenance marker: %w", err)
		}
	}

	b.Log.Info("TPC-DS Iceberg tables created", "namespace", w.namespace, "tables", len(w.tables))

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
	}

	w.tables = make([]icebergs3.Table, 0, len(tables))

	for _, schema := range tables {
		var (
			entry icebergs3.Table
			err   error
		)
		if reset {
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

func (w *s3Workload) prepareCatalog(ctx context.Context) ([]s3TableSchema, error) {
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

func (w *s3Workload) loadSchema() ([]s3TableSchema, error) {
	tables, err := readS3Schema()
	if err != nil {
		return nil, err
	}

	schemaBytes, err := files.ReadFile("schema.pg.sql")
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errS3Schema, err)
	}

	sum := sha256.Sum256(schemaBytes)
	w.report.SchemaSHA256 = hex.EncodeToString(sum[:])

	return tables, nil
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

	// A non-purging load can still be fresh, but appending to any table
	// disqualifies the whole dataset from initial-load timing.
	w.fresh = true
	for i := range w.tables {
		if w.tables[i].Tbl.CurrentSnapshot() != nil {
			w.fresh = false
		}

		if err := w.loadTable(ctx, b, &w.tables[i]); err != nil {
			return err
		}
	}

	w.rememberTableIdentities()
	w.provisioned = true

	return nil
}

func (w *s3Workload) loadTable(ctx context.Context, b *bench.Bench, entry *icebergs3.Table) error {
	cfg := w.config()

	result, err := cfg.LoadTable(ctx, entry, icebergs3.LoadOptions{
		Workers: w.workers, FileRows: w.fileRows, RowGroupRows: w.rowGroupRows,
		Retries: w.loadRetries, Reset: w.reset,
		Source:  func() (gen.BatchSource, error) { return tpcdsgen.NewBatchSource(entry.Schema.Name, w.scaleFactor) },
		Convert: s3.TextRowConverter,
		OnRetry: func(attempt int, table string) {
			b.Log.Warn("retrying TPC-DS table load after transient S3 error",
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

	b.Log.Info("TPC-DS table committed", "table", w.namespace+"."+entry.Schema.Name,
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

		if w.fresh && rows != w.report.Tables[i].Rows {
			return fmt.Errorf("%w: %s row count differs from load", errS3Configuration, entry.Schema.Name)
		}

		b.Log.Info("TPC-DS table verified", "table", w.namespace+"."+entry.Schema.Name, "rows", rows)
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

func (w *s3Workload) validateTableLocation(name, location string) error {
	return w.config().ValidateTableLocation(name, location)
}

func validateS3LoadTargets(catalogURI, warehouse, namespace, endpoint string) error {
	return icebergs3.ValidateTargets(catalogURI, warehouse, namespace, endpoint)
}

func validateOAuthTransport(catalogURI, authURI, credential string) error {
	return icebergs3.ValidateOAuthTransport(catalogURI, authURI, credential)
}

func redactURL(raw string) string { return icebergs3.RedactURL(raw) }

func purgeDataPrefix(ctx context.Context, props iceberg.Properties, location string) error {
	return icebergs3.PurgeDataPrefix(ctx, props, location)
}

func prefixEmpty(ctx context.Context, props iceberg.Properties, location string) (bool, error) {
	return icebergs3.PrefixEmpty(ctx, props, location)
}
