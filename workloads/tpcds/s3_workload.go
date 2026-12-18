package tpcds

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"regexp"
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

	errS3Schema        = errors.New("tpcds/s3: invalid schema asset")
	errS3Configuration = errors.New("tpcds/s3: invalid configuration")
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

	scaleFactor float64
	workers     int
	fileRows    int
	loadRetries int
	reset       bool

	catalog *rest.Catalog
	tables  []s3TableEntry
	report  s3LoadReport
}

type s3TableEntry struct {
	schema  s3TableSchema
	iceberg *iceberg.Schema
	tbl     *table.Table
}

// s3LoadReport is the dataset identity consumed by query benchmarks and
// comparison tooling. It describes what was written, not how fast.
type s3LoadReport struct {
	CatalogURI      string        `json:"catalog_uri"`
	Warehouse       string        `json:"warehouse"`
	Namespace       string        `json:"namespace"`
	ScaleFactor     float64       `json:"scale_factor"`
	Workers         int           `json:"load_workers"`
	Tables          []s3TableStat `json:"tables"`
	TotalRows       int64         `json:"total_rows"`
	TotalFiles      int           `json:"total_files"`
	TotalBytes      int64         `json:"total_bytes"`
	GenerateSeconds float64       `json:"generate_seconds"`
	WriteSeconds    float64       `json:"write_seconds"`
	SchemaSHA256    string        `json:"schema_sha256"`
}

type s3TableStat struct {
	Name       string `json:"name"`
	Location   string `json:"location"`
	Rows       int64  `json:"rows"`
	Files      int    `json:"files"`
	Bytes      int64  `json:"bytes"`
	SnapshotID int64  `json:"snapshot_id"`
}

func init() { bench.Register(S3) }

func defineS3(d *bench.Def) (err error) {
	w := &s3Workload{}

	// Close the workload-owned catalog even when step filters exclude the
	// close_catalog step; a filtered run still opens it for load or verify.
	defer func() {
		err = errors.Join(err, w.closeCatalog(context.Background(), nil))
	}()

	w.catalogURI, _ = d.Param.String("catalog-uri", "http://localhost:8181", "Iceberg REST catalog URL.")
	w.catalogWarehouse, _ = d.Param.String("catalog-warehouse", "",
		"Iceberg REST catalog warehouse identifier; empty uses the warehouse location.")
	w.catalogCredential, _ = d.Param.String("catalog-credential", "",
		"Iceberg REST OAuth2 credential as client_id:client_secret.", bench.Secret())
	w.catalogScope, _ = d.Param.String("catalog-scope", "",
		"Iceberg REST OAuth2 scope; empty uses the iceberg-go default.")
	w.catalogOAuth2ServerURI, _ = d.Param.String("catalog-oauth2-server-uri", "",
		"Iceberg REST OAuth2 token endpoint override.")
	w.warehouse, _ = d.Param.String("warehouse", "s3://warehouse", "S3 warehouse location; the bucket must exist.")
	w.namespace, _ = d.Param.String("namespace", "tpcds", "Iceberg namespace to create and load tables into.")
	w.endpoint, _ = d.Param.String("s3-endpoint", "", "S3 endpoint override; empty uses AWS S3.")
	w.region, _ = d.Param.String("s3-region", "", "S3 region; empty uses the AWS default region.")
	w.scaleFactor, _ = d.Param.Float64("scale-factor", 1, "TPC-DS scale factor.")
	w.workers, _ = d.Param.Int("load-workers", 4, "Parallel Parquet writers per table.", bench.Min(1))
	w.fileRows, _ = d.Param.Int("file-rows", 65536,
		"Rows per Parquet file; larger files reduce lakehouse scan overhead.", bench.Min(1))
	w.loadRetries, _ = d.Param.Int("load-retries", 2,
		"Retry a table load from a fresh source after a transient S3 error.", bench.Min(0), bench.Max(100))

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

	if err := validateS3LoadTargets(w.catalogURI, w.warehouse, w.namespace, w.endpoint); err != nil {
		return err
	}

	if w.catalogOAuth2ServerURI != "" {
		if err := validateHTTPURL(w.catalogOAuth2ServerURI, "catalog-oauth2-server-uri"); err != nil {
			return err
		}
	}

	if err := validateOAuthTransport(w.catalogURI, w.catalogOAuth2ServerURI, w.catalogCredential); err != nil {
		return err
	}

	if w.scaleFactor <= 0 {
		return fmt.Errorf("%w: scale factor must be positive, got %g", errS3Configuration, w.scaleFactor)
	}

	w.report = s3LoadReport{
		CatalogURI: redactURL(w.catalogURI), Warehouse: redactURL(w.warehouse), Namespace: w.namespace,
		ScaleFactor: w.scaleFactor, Workers: w.workers,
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

func (w *s3Workload) endpointOrS3() string {
	if w.endpoint == "" {
		return "s3://"
	}

	return w.endpoint
}

func (w *s3Workload) tableLocation(name string) string {
	return strings.TrimRight(w.warehouse, "/") + "/" + w.namespace + "/" + name
}

func (w *s3Workload) dataLocation(name string) string {
	return w.tableLocation(name) + "/data"
}

// attemptCleanupTimeout bounds the detached cleanup of an uncommitted upload,
// where the parent context is already canceled.
const attemptCleanupTimeout = 30 * time.Second

// purgeAttempt removes only this attempt's uploaded files. The data directory
// can hold committed files from earlier runs, so a failed
// insert or append must not delete them.
func purgeAttempt(ctx context.Context, props iceberg.Properties, paths []string) error {
	if len(paths) == 0 {
		return nil
	}

	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), attemptCleanupTimeout)
	defer cancel()

	storage, err := iceio.LoadFS(cleanupCtx, props, paths[0])
	if err != nil {
		return err
	}

	if closer, ok := storage.(io.Closer); ok {
		defer closer.Close()
	}

	var cleanupErr error

	for _, path := range paths {
		if err := storage.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			cleanupErr = errors.Join(cleanupErr, fmt.Errorf("remove %s: %w", path, err))
		}
	}

	return cleanupErr
}

// prefixEmpty reports whether the location holds no objects. A reset may reuse
// an empty prefix without catalog ownership, but must not delete files another
// catalog sharing the warehouse may own.
func prefixEmpty(ctx context.Context, props iceberg.Properties, location string) (bool, error) {
	storage, err := iceio.LoadFS(ctx, props, location)
	if err != nil {
		return false, err
	}

	if closer, ok := storage.(io.Closer); ok {
		defer closer.Close()
	}

	listable, ok := storage.(iceio.ListableIO)
	if !ok {
		return false, fmt.Errorf("%w: storage cannot list %s", errS3Configuration, location)
	}

	empty := true

	err = listable.WalkDir(location, func(_ string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			if errors.Is(walkErr, fs.ErrNotExist) {
				return fs.SkipAll
			}

			return walkErr
		}

		if !entry.IsDir() {
			empty = false

			return fs.SkipAll
		}

		return nil
	})
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return false, err
	}

	return empty, nil
}

// purgeDataPrefix removes Parquet files left by an earlier load. Regenerated
// data must never mix with stale files because Impala scans this directory.
func purgeDataPrefix(ctx context.Context, props iceberg.Properties, location string) error {
	storage, err := iceio.LoadFS(ctx, props, location)
	if err != nil {
		return err
	}

	if closer, ok := storage.(io.Closer); ok {
		defer closer.Close()
	}

	if remover, ok := storage.(iceio.RemoveAllIO); ok {
		if err := remover.RemoveAll(location); err != nil {
			return fmt.Errorf("remove %s: %w", location, err)
		}

		return nil
	}

	listable, ok := storage.(iceio.ListableIO)
	if !ok {
		return fmt.Errorf("%w: storage cannot list %s", errS3Configuration, location)
	}

	var paths []string

	err = listable.WalkDir(location, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			if errors.Is(walkErr, fs.ErrNotExist) {
				return fs.SkipDir
			}

			return walkErr
		}

		if !entry.IsDir() {
			paths = append(paths, path)
		}

		return nil
	})
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("walk %s: %w", location, err)
	}

	if len(paths) == 0 {
		return nil
	}

	bulk, ok := storage.(iceio.BulkRemovableIO)
	if !ok {
		return fmt.Errorf("%w: storage cannot delete files in %s", errS3Configuration, location)
	}

	if _, err := bulk.DeleteFiles(ctx, paths); err != nil {
		return fmt.Errorf("delete %s: %w", location, err)
	}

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

var namespaceRE = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_-]*$`)

func validateS3LoadTargets(catalogURI, warehouse, namespace, endpoint string) error {
	if err := validateHTTPURL(catalogURI, "catalog-uri"); err != nil {
		return err
	}

	parsed, err := url.Parse(warehouse)
	if err != nil || (parsed.Scheme != "s3" && parsed.Scheme != "s3a") || parsed.Host == "" ||
		parsed.ForceQuery || parsed.RawQuery != "" || parsed.Fragment != "" ||
		parsed.User != nil || strings.ContainsAny(warehouse, "?#") {
		return fmt.Errorf("%w: warehouse must be s3:// or s3a://bucket/prefix", errS3Configuration)
	}

	if namespace == "" || !namespaceRE.MatchString(namespace) {
		return fmt.Errorf("%w: namespace must be a simple identifier", errS3Configuration)
	}

	if endpoint != "" {
		if err := validateHTTPURL(endpoint, "s3-endpoint"); err != nil {
			return err
		}
	}

	return nil
}

func validateHTTPURL(raw, name string) error {
	parsed, err := url.Parse(raw)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return fmt.Errorf("%w: %s must be an HTTP or HTTPS URL", errS3Configuration, name)
	}

	return nil
}

func validateOAuthTransport(catalogURI, authURI, credential string) error {
	if credential == "" {
		return nil
	}

	if err := requireSecureOAuthURL(catalogURI, "catalog-uri"); err != nil {
		return err
	}

	if authURI != "" {
		if err := requireSecureOAuthURL(authURI, "catalog-oauth2-server-uri"); err != nil {
			return err
		}
	}

	return nil
}

func requireSecureOAuthURL(raw, name string) error {
	parsed, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("%w: %s must be an HTTP or HTTPS URL", errS3Configuration, name)
	}

	if parsed.Scheme == "https" || isLoopbackHost(parsed.Hostname()) {
		return nil
	}

	return fmt.Errorf("%w: %s must use https when catalog-credential is set "+
		"(plain http is allowed only for loopback hosts)", errS3Configuration, name)
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}

	ip := net.ParseIP(host)

	return ip != nil && ip.IsLoopback()
}

// oauthOriginTransport keeps bearer tokens and configured header.* defaults
// from following redirects or discovered endpoints to another origin.
type oauthOriginTransport struct {
	base          http.RoundTripper
	catalogOrigin string
	authOrigin    string
	authPath      string
}

func newOAuthOriginTransportWithBase(
	base http.RoundTripper, catalogURI, authURI string,
) (http.RoundTripper, error) {
	catalogOrigin, err := urlOrigin(catalogURI)
	if err != nil {
		return nil, err
	}

	authOrigin, authPath := catalogOrigin, ""

	if authURI != "" {
		parsed, err := url.Parse(authURI)
		if err != nil {
			return nil, err
		}

		authOrigin, err = urlOrigin(authURI)
		if err != nil {
			return nil, err
		}

		authPath = parsed.Path
	}

	return &oauthOriginTransport{
		base: base, catalogOrigin: catalogOrigin, authOrigin: authOrigin, authPath: authPath,
	}, nil
}

func (t *oauthOriginTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Scheme != "https" && !isLoopbackHost(req.URL.Hostname()) {
		return nil, fmt.Errorf("%w: refusing OAuth request to non-HTTPS host %s",
			errS3Configuration, req.URL.Host)
	}

	origin, err := urlOrigin(req.URL.String())
	if err != nil {
		return nil, err
	}

	if !t.allows(req, origin) {
		return nil, fmt.Errorf("%w: refusing OAuth request to unexpected origin %s",
			errS3Configuration, origin)
	}

	resp, err := t.base.RoundTrip(req)
	if err != nil {
		return nil, err
	}

	if err := rejectCrossOriginRedirect(req, resp); err != nil {
		resp.Body.Close()

		return nil, err
	}

	return resp, nil
}

func (t *oauthOriginTransport) allows(req *http.Request, origin string) bool {
	if t.authOrigin == t.catalogOrigin {
		return origin == t.catalogOrigin
	}

	if isOAuthTokenRequest(req) {
		return origin == t.authOrigin && sameOAuthPath(req.URL.Path, t.authPath)
	}

	return origin == t.catalogOrigin
}

func isOAuthTokenRequest(req *http.Request) bool {
	if req.Method != http.MethodPost {
		return false
	}

	return strings.HasPrefix(strings.ToLower(req.Header.Get("Content-Type")), "application/x-www-form-urlencoded")
}

func sameOAuthPath(path, expected string) bool {
	return strings.TrimSuffix(path, "/") == strings.TrimSuffix(expected, "/")
}

func rejectCrossOriginRedirect(req *http.Request, resp *http.Response) error {
	if resp.StatusCode < http.StatusMultipleChoices || resp.StatusCode >= http.StatusBadRequest {
		return nil
	}

	location := resp.Header.Get("Location")
	if location == "" {
		return nil
	}

	target, err := req.URL.Parse(location)
	if err != nil {
		return fmt.Errorf("%w: invalid OAuth redirect location %q: %w", errS3Configuration, location, err)
	}

	targetOrigin, err := urlOrigin(target.String())
	if err != nil {
		return err
	}

	sourceOrigin, err := urlOrigin(req.URL.String())
	if err != nil {
		return err
	}

	if targetOrigin != sourceOrigin {
		return fmt.Errorf("%w: refusing cross-origin OAuth redirect from %s to %s",
			errS3Configuration, sourceOrigin, targetOrigin)
	}

	return nil
}

func urlOrigin(raw string) (string, error) {
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return "", fmt.Errorf("%w: invalid OAuth URL %q", errS3Configuration, raw)
	}

	scheme := strings.ToLower(parsed.Scheme)
	host := strings.ToLower(parsed.Hostname())

	port := parsed.Port()
	if port == "" {
		switch scheme {
		case "https":
			port = "443"
		case "http":
			port = "80"
		}
	}

	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}

	return scheme + "://" + host + ":" + port, nil
}

// redactURL removes credentials and request metadata before report storage.
func redactURL(raw string) string {
	parsed, err := url.Parse(raw)
	if err != nil {
		return raw
	}

	parsed.User = nil
	parsed.RawQuery = ""
	parsed.Fragment = ""

	return parsed.String()
}

// properties carries non-secret S3 options; S3 credentials come from the
// default AWS credential chain (environment or profile), never from workload
// parameters.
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

func (w *s3Workload) catalogWarehouseName() string {
	if w.catalogWarehouse != "" {
		return w.catalogWarehouse
	}

	return w.warehouse
}

func (w *s3Workload) connect(ctx context.Context) error {
	if w.catalog != nil {
		return nil
	}

	catalogProps := w.properties()
	if w.catalogScope != "" {
		catalogProps["scope"] = w.catalogScope
	}

	opts := []rest.Option{
		rest.WithWarehouseLocation(w.catalogWarehouseName()),
		rest.WithAdditionalProps(catalogProps),
	}

	if w.catalogCredential != "" {
		base := w.transportBase
		if base == nil {
			base = http.DefaultTransport
		}

		transport, err := newOAuthOriginTransportWithBase(base, w.catalogURI, w.catalogOAuth2ServerURI)
		if err != nil {
			return err
		}

		opts = append(opts, rest.WithCredential(w.catalogCredential), rest.WithCustomTransport(transport))
	}

	if w.catalogScope != "" {
		opts = append(opts, rest.WithScope(w.catalogScope))
	}

	if w.catalogOAuth2ServerURI != "" {
		authURI, err := url.Parse(w.catalogOAuth2ServerURI)
		if err != nil {
			return err
		}

		opts = append(opts, rest.WithAuthURI(authURI))
	}

	cat, err := rest.NewCatalog(ctx, w.namespace, w.catalogURI, opts...)
	if err != nil {
		return err
	}

	w.catalog = cat

	return nil
}

func (w *s3Workload) createTables(ctx context.Context, b *bench.Bench) error {
	tables, err := w.prepareCatalog(ctx)
	if err != nil {
		return err
	}

	w.tables = make([]s3TableEntry, 0, len(tables))

	for _, schema := range tables {
		entry, err := w.provisionTable(ctx, schema)
		if err != nil {
			return err
		}

		w.tables = append(w.tables, entry)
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

func (w *s3Workload) prepareCatalog(ctx context.Context) ([]s3TableSchema, error) {
	if err := w.connect(ctx); err != nil {
		return nil, err
	}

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

	if err := w.catalog.CreateNamespace(ctx, table.Identifier{w.namespace}, nil); err != nil &&
		!errors.Is(err, catalog.ErrNamespaceAlreadyExists) {
		return nil, err
	}

	return tables, nil
}

func (w *s3Workload) provisionTable(ctx context.Context, schema s3TableSchema) (s3TableEntry, error) {
	identifier := table.Identifier{w.namespace, schema.name}

	if w.reset {
		if err := w.resetTable(ctx, identifier, schema.name); err != nil {
			return s3TableEntry{}, err
		}
	}

	icebergSchema, err := table.ArrowSchemaToIcebergWithFreshIDs(schema.arrowSchema(), false)
	if err != nil {
		return s3TableEntry{}, fmt.Errorf("convert %s schema: %w", schema.name, err)
	}

	tbl, err := w.catalog.CreateTable(ctx, identifier, icebergSchema,
		catalog.WithLocation(w.tableLocation(schema.name)),
		catalog.WithProperties(iceberg.Properties{"format-version": "2"}))
	if err != nil && !w.reset && errors.Is(err, catalog.ErrTableAlreadyExists) {
		// Without reset, reuse tables an earlier run or tpcds/s3 created
		// instead of failing because create_tables was not selected.
		tbl, err = w.reuseTable(ctx, identifier, schema.name)
	}

	if err != nil {
		return s3TableEntry{}, fmt.Errorf("create %s: %w", schema.name, err)
	}

	return s3TableEntry{schema: schema, iceberg: icebergSchema, tbl: tbl}, nil
}

func (w *s3Workload) reuseTable(
	ctx context.Context, identifier table.Identifier, name string,
) (*table.Table, error) {
	tbl, err := w.catalog.LoadTable(ctx, identifier)
	if err != nil {
		return nil, err
	}

	if err := w.validateTableLocation(name, tbl.Location()); err != nil {
		return nil, err
	}

	return tbl, nil
}

// resetTable drops the catalog table and purges only a prefix the catalog
// owned. Without a catalog table, a non-empty prefix may belong to another
// catalog sharing the warehouse, so a reset refuses to delete it.
func (w *s3Workload) resetTable(ctx context.Context, identifier table.Identifier, name string) error {
	location := w.dataLocation(name)

	tbl, err := w.catalog.LoadTable(ctx, identifier)
	if err != nil && !errors.Is(err, catalog.ErrNoSuchTable) {
		return fmt.Errorf("load %s: %w", name, err)
	}

	if err == nil {
		if err := w.validateTableLocation(name, tbl.Location()); err != nil {
			return err
		}

		dropped, err := w.dropResetTable(ctx, identifier, name, location)
		if err != nil {
			return err
		}

		if dropped {
			return nil
		}
	}

	empty, err := prefixEmpty(ctx, w.properties(), location)
	if err != nil {
		return fmt.Errorf("inspect %s data: %w", name, err)
	}

	if !empty {
		return fmt.Errorf("%w: %s data exists but the catalog has no table %s.%s owning it; "+
			"after a partial reset, remove %s with an S3 client before retrying",
			errS3Configuration, name, w.namespace, name, location)
	}

	return nil
}

func (w *s3Workload) dropResetTable(
	ctx context.Context, identifier table.Identifier, name, location string,
) (bool, error) {
	err := w.catalog.DropTable(ctx, identifier)
	if err != nil {
		if errors.Is(err, catalog.ErrNoSuchTable) {
			return false, nil
		}

		return false, fmt.Errorf("drop %s: %w", name, err)
	}

	// Impala reads the table as a Hive external directory, so uncommitted
	// or previous-run Parquet files must not survive a reset.
	if purgeErr := purgeDataPrefix(ctx, w.properties(), location); purgeErr != nil {
		// The catalog table is already dropped, so a later run cannot prove
		// ownership of the remaining data. The operator must remove it
		// explicitly before retrying.
		return false, fmt.Errorf("reset %s data: %w (catalog table %s.%s was dropped; remove %s manually before retrying)",
			name, purgeErr, w.namespace, name, location)
	}

	return true, nil
}

func (w *s3Workload) validateTableLocation(name, location string) error {
	expected := strings.TrimRight(w.tableLocation(name), "/")
	actual := strings.TrimRight(location, "/")

	if actual != expected {
		return fmt.Errorf("%w: catalog table %s.%s is at %s, not %s; refusing to reuse or reset it",
			errS3Configuration, w.namespace, name, location, expected)
	}

	return nil
}

func (w *s3Workload) load(ctx context.Context, b *bench.Bench) error {
	if len(w.tables) == 0 {
		if err := w.createTables(ctx, b); err != nil {
			return err
		}
	}

	for i := range w.tables {
		if err := w.loadTable(ctx, b, &w.tables[i]); err != nil {
			return err
		}
	}

	return nil
}

type loadStage string

const (
	loadStageInsert  loadStage = "insert"
	loadStageAppend  loadStage = "append"
	loadStageCatalog loadStage = "commit"
)

// tableLoadError marks the phase that failed so retries never purge objects a
// catalog commit may already reference.
type tableLoadError struct {
	stage loadStage
	err   error
}

func (e *tableLoadError) Error() string { return e.err.Error() }
func (e *tableLoadError) Unwrap() error { return e.err }

func (w *s3Workload) loadTable(ctx context.Context, b *bench.Bench, entry *s3TableEntry) error {
	location := w.dataLocation(entry.schema.name)
	attempts := w.loadRetries + 1

	for attempt := range attempts {
		if attempt > 0 {
			if err := w.prepareRetry(ctx, b, entry, location, attempt); err != nil {
				return err
			}
		}

		paths, err := w.tryLoadTable(ctx, b, entry, location)
		if err == nil {
			return nil
		}

		stageErr := &tableLoadError{}
		if !errors.As(err, &stageErr) {
			return err
		}

		if stageErr.stage == loadStageCatalog {
			// The commit may have succeeded; its files must not be purged.
			return err
		}

		if purgeErr := purgeAttempt(ctx, w.properties(), paths); purgeErr != nil {
			return errors.Join(err, purgeErr)
		}

		if w.reset && stageErr.stage == loadStageInsert && attempt+1 < attempts && s3.IsTransient(stageErr.err) {
			continue
		}

		return err
	}

	return nil
}

func (w *s3Workload) prepareRetry(
	ctx context.Context, b *bench.Bench, entry *s3TableEntry, location string, attempt int,
) error {
	if !w.reset {
		return fmt.Errorf("%w: retrying %s would require purging existing data",
			errS3Configuration, entry.schema.name)
	}

	if err := purgeDataPrefix(ctx, w.properties(), location); err != nil {
		return fmt.Errorf("cleanup %s: %w", entry.schema.name, err)
	}

	if err := sleepContext(ctx, retryDelay(attempt)); err != nil {
		return err
	}

	b.Log.Warn("retrying TPC-DS table load after transient S3 error",
		"table", entry.schema.name, "attempt", attempt+1)

	return nil
}

func (w *s3Workload) tryLoadTable(
	ctx context.Context, b *bench.Bench, entry *s3TableEntry, location string,
) (paths []string, err error) {
	schema := entry.schema.arrowSchema()

	source, err := tpcdsgen.NewBatchSource(entry.schema.name, w.scaleFactor)
	if err != nil {
		return nil, err
	}

	result, err := s3.InsertTyped(ctx, w.properties(), location, schema, source,
		s3.InsertOptions{
			Workers: w.workers, FileRows: w.fileRows, Convert: s3.TextRowConverter(schema),
		})
	if err != nil {
		if result != nil {
			paths = result.Paths
		}

		return paths, &tableLoadError{stage: loadStageInsert, err: fmt.Errorf("load %s: %w", entry.schema.name, err)}
	}

	txn := entry.tbl.NewTransaction()
	if err := txn.AddFiles(ctx, result.Paths, nil, false); err != nil {
		return result.Paths, &tableLoadError{
			stage: loadStageAppend, err: fmt.Errorf("add %s files: %w", entry.schema.name, err),
		}
	}

	entry.tbl, err = txn.Commit(ctx)
	if err != nil {
		return result.Paths, &tableLoadError{
			stage: loadStageCatalog, err: fmt.Errorf("commit %s: %w", entry.schema.name, err),
		}
	}

	w.report.Tables = append(w.report.Tables, s3TableStat{
		Name: entry.schema.name, Location: location,
		Rows: result.Rows, Files: len(result.Paths),
		Bytes: result.Bytes, SnapshotID: entry.tbl.CurrentSnapshot().SnapshotID,
	})
	w.report.GenerateSeconds += result.GenerateSeconds
	w.report.WriteSeconds += result.WriteSeconds

	b.Log.Info("TPC-DS table committed", "table", w.namespace+"."+entry.schema.name,
		"snapshot", entry.tbl.CurrentSnapshot().SnapshotID, "files", len(result.Paths),
		"rows", result.Rows, "bytes", result.Bytes)

	return nil, nil
}

func retryDelay(attempt int) time.Duration {
	delay := 250 * time.Millisecond << min(attempt, 3)
	if delay > 2*time.Second {
		return 2 * time.Second
	}

	return delay
}

func sleepContext(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (w *s3Workload) verify(ctx context.Context, b *bench.Bench) error {
	if len(w.tables) == 0 {
		return fmt.Errorf("%w: no tables loaded; include create_tables and load_data", errS3Configuration)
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
			return fmt.Errorf("%w: table %s is empty", errS3Configuration, entry.schema.name)
		}

		b.Log.Info("TPC-DS table verified", "table", w.namespace+"."+entry.schema.name, "rows", rows)
	}

	return nil
}

func (w *s3Workload) closeCatalog(context.Context, *bench.Bench) error {
	if w.catalog == nil {
		return nil
	}

	err := w.catalog.Close()
	w.catalog = nil

	return err
}
