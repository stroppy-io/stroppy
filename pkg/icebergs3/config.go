package icebergs3

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"

	"github.com/apache/iceberg-go"
	"github.com/apache/iceberg-go/catalog/rest"
	iceio "github.com/apache/iceberg-go/io"
	"github.com/apache/iceberg-go/table"
)

// Config carries the catalog, warehouse and S3 settings shared by the
// Parquet loaders. Credentials for S3 itself come from the AWS default chain,
// never from workload parameters.
type Config struct {
	CatalogURI             string
	CatalogWarehouse       string
	CatalogCredential      string
	CatalogScope           string
	CatalogOAuth2ServerURI string
	TransportBase          http.RoundTripper
	Warehouse              string
	Namespace              string
	Endpoint               string
	Region                 string
}

var namespaceRE = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_-]*$`)

// Validate checks catalog, warehouse, namespace and S3 endpoint settings,
// including OAuth transport restrictions.
func (c *Config) Validate() error {
	if err := ValidateTargets(c.CatalogURI, c.Warehouse, c.Namespace, c.Endpoint); err != nil {
		return err
	}

	if c.CatalogOAuth2ServerURI != "" {
		if err := ValidateHTTPURL(c.CatalogOAuth2ServerURI, "catalog-oauth2-server-uri"); err != nil {
			return err
		}
	}

	return ValidateOAuthTransport(c.CatalogURI, c.CatalogOAuth2ServerURI, c.CatalogCredential)
}

func (c *Config) EndpointOrS3() string {
	if c.Endpoint == "" {
		return "s3://"
	}

	return c.Endpoint
}

func (c *Config) TableLocation(name string) string {
	return strings.TrimRight(c.Warehouse, "/") + "/" + c.Namespace + "/" + name
}

func (c *Config) DataLocation(name string) string {
	return c.TableLocation(name) + "/data"
}

// Properties carries non-secret S3 options for the Iceberg and S3 clients.
func (c *Config) Properties() iceberg.Properties {
	props := iceberg.Properties{}
	if c.Endpoint != "" {
		props[iceio.S3EndpointURL] = c.Endpoint
	}

	if c.Region != "" {
		props[iceio.S3Region] = c.Region
	}

	return props
}

func (c *Config) CatalogWarehouseName() string {
	if c.CatalogWarehouse != "" {
		return c.CatalogWarehouse
	}

	return c.Warehouse
}

// Connect opens a REST catalog configured with the catalog warehouse, OAuth
// credential/scope, and S3 options.
func (c *Config) Connect(ctx context.Context) (*rest.Catalog, error) {
	catalogProps := c.Properties()
	if c.CatalogScope != "" {
		catalogProps["scope"] = c.CatalogScope
	}

	opts := []rest.Option{
		rest.WithWarehouseLocation(c.CatalogWarehouseName()),
		rest.WithAdditionalProps(catalogProps),
	}

	if c.CatalogCredential != "" {
		base := c.TransportBase
		if base == nil {
			base = http.DefaultTransport
		}

		transport, err := newOAuthOriginTransportWithBase(base, c.CatalogURI, c.CatalogOAuth2ServerURI)
		if err != nil {
			return nil, err
		}

		opts = append(opts, rest.WithCredential(c.CatalogCredential), rest.WithCustomTransport(transport))
	}

	if c.CatalogScope != "" {
		opts = append(opts, rest.WithScope(c.CatalogScope))
	}

	if c.CatalogOAuth2ServerURI != "" {
		authURI, err := url.Parse(c.CatalogOAuth2ServerURI)
		if err != nil {
			return nil, err
		}

		opts = append(opts, rest.WithAuthURI(authURI))
	}

	return rest.NewCatalog(ctx, c.Namespace, c.CatalogURI, opts...)
}

func ValidateTargets(catalogURI, warehouse, namespace, endpoint string) error {
	if err := ValidateHTTPURL(catalogURI, "catalog-uri"); err != nil {
		return err
	}

	parsed, err := url.Parse(warehouse)
	if err != nil || (parsed.Scheme != "s3" && parsed.Scheme != "s3a") || parsed.Host == "" ||
		parsed.ForceQuery || parsed.RawQuery != "" || parsed.Fragment != "" ||
		parsed.User != nil || strings.ContainsAny(warehouse, "?#") {
		return fmt.Errorf("%w: warehouse must be s3:// or s3a://bucket/prefix", ErrConfiguration)
	}

	if namespace == "" || !namespaceRE.MatchString(namespace) {
		return fmt.Errorf("%w: namespace must be a simple identifier", ErrConfiguration)
	}

	if endpoint != "" {
		if err := ValidateHTTPURL(endpoint, "s3-endpoint"); err != nil {
			return err
		}
	}

	return nil
}

func ValidateHTTPURL(raw, name string) error {
	parsed, err := url.Parse(raw)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return fmt.Errorf("%w: %s must be an HTTP or HTTPS URL", ErrConfiguration, name)
	}

	return nil
}

func ValidateOAuthTransport(catalogURI, authURI, credential string) error {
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
		return fmt.Errorf("%w: %s must be an HTTP or HTTPS URL", ErrConfiguration, name)
	}

	if parsed.Scheme == "https" || IsLoopbackHost(parsed.Hostname()) {
		return nil
	}

	return fmt.Errorf("%w: %s must use https when catalog-credential is set "+
		"(plain http is allowed only for loopback hosts)", ErrConfiguration, name)
}

func IsLoopbackHost(host string) bool {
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
	if req.URL.Scheme != "https" && !IsLoopbackHost(req.URL.Hostname()) {
		return nil, fmt.Errorf("%w: refusing OAuth request to non-HTTPS host %s",
			ErrConfiguration, req.URL.Host)
	}

	origin, err := urlOrigin(req.URL.String())
	if err != nil {
		return nil, err
	}

	if !t.allows(req, origin) {
		return nil, fmt.Errorf("%w: refusing OAuth request to unexpected origin %s",
			ErrConfiguration, origin)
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
		return fmt.Errorf("%w: invalid OAuth redirect location %q: %w", ErrConfiguration, location, err)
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
			ErrConfiguration, sourceOrigin, targetOrigin)
	}

	return nil
}

func urlOrigin(raw string) (string, error) {
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return "", fmt.Errorf("%w: invalid OAuth URL %q", ErrConfiguration, raw)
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

// RedactURL removes credentials and request metadata before report storage.
func RedactURL(raw string) string {
	parsed, err := url.Parse(raw)
	if err != nil {
		return raw
	}

	parsed.User = nil
	parsed.RawQuery = ""
	parsed.Fragment = ""

	return parsed.String()
}

// ValidateTableLocation refuses to reuse or reset a catalog table whose
// location is not the deterministic path under this warehouse and namespace.
func (c *Config) ValidateTableLocation(name, location string) error {
	expected := strings.TrimRight(c.TableLocation(name), "/")
	actual := strings.TrimRight(location, "/")

	if actual != expected {
		return fmt.Errorf("%w: catalog table %s.%s is at %s, not %s; refusing to reuse or reset it",
			ErrConfiguration, c.Namespace, name, location, expected)
	}

	return nil
}

// Table is a catalog table entry paired with its parsed and Iceberg schemas.
type Table struct {
	Schema  Schema
	Iceberg *iceberg.Schema
	Tbl     *table.Table
}
