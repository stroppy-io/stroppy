package tpcds

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/stroppy-io/stroppy/v6/pkg/bench"
)

func TestS3VerifyRequiresLoadedTables(t *testing.T) {
	w := &s3Workload{}
	require.ErrorIs(t, w.verify(context.Background(), nil), errS3Configuration)
}

func TestS3RowGroupRowsParameter(t *testing.T) {
	unsetProcessEnv(t, "ROW_GROUP_ROWS", "FILE_ROWS")

	catalog, err := bench.NewCatalog(S3)
	require.NoError(t, err)

	description, err := catalog.ResolveRun("tpcds/s3", bench.RunOptions{})
	require.NoError(t, err)
	require.Equal(t, 1_000_000, description.Values["row-group-rows"].Value)

	for _, inputs := range []bench.ParamInputs{
		{CLI: map[string]string{"row-group-rows": "4096"}},
		{CLI: map[string]string{"file-rows": "100", "row-group-rows": "1000"}},
	} {
		_, err := catalog.ResolveRun("tpcds/s3", bench.RunOptions{Params: inputs})
		require.NoError(t, err)
	}

	for _, inputs := range []bench.ParamInputs{
		{CLI: map[string]string{"row-group-rows": "0"}},
		{CLI: map[string]string{"row-group-rows": "-1"}},
		{WorkloadConfig: map[string]json.RawMessage{"rowGroupRows": json.RawMessage(`0`)}},
	} {
		_, err := catalog.ResolveRun("tpcds/s3", bench.RunOptions{Params: inputs})
		require.Error(t, err)
	}
}

func TestS3PropertiesCarryNoCredentials(t *testing.T) {
	w := &s3Workload{endpoint: "https://s3.example.com", region: "eu-west-1"}
	props := w.properties()

	require.Equal(t, "https://s3.example.com", props["s3.endpoint"])
	require.Equal(t, "eu-west-1", props["s3.region"])
	require.NotContains(t, props, "s3.access-key-id")
	require.NotContains(t, props, "s3.secret-access-key")
	require.NotContains(t, props, "credential")
}

func TestS3ConnectAuthenticatesCatalogConfig(t *testing.T) {
	var tokenCalls atomic.Int32

	mux := http.NewServeMux()
	mux.HandleFunc("/custom/oauth/tokens", func(w http.ResponseWriter, r *http.Request) {
		tokenCalls.Add(1)

		if err := r.ParseForm(); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)

			return
		}

		if r.FormValue("grant_type") != "client_credentials" ||
			r.FormValue("client_id") != "client" ||
			r.FormValue("client_secret") != "secret" ||
			r.FormValue("scope") != "PRINCIPAL_ROLE:ALL" {
			http.Error(w, "bad token request", http.StatusBadRequest)

			return
		}

		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"access_token":"test-token","token_type":"Bearer","expires_in":3600}`)
	})
	mux.HandleFunc("/v1/config", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-token" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)

			return
		}

		if r.URL.Query().Get("warehouse") != "polaris_catalog" {
			http.Error(w, "wrong warehouse", http.StatusBadRequest)

			return
		}

		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"defaults":{},"overrides":{}}`)
	})

	server := httptest.NewServer(mux)
	defer server.Close()

	w := &s3Workload{
		catalogURI:             server.URL,
		catalogWarehouse:       "polaris_catalog",
		catalogCredential:      "client:secret",
		catalogScope:           "PRINCIPAL_ROLE:ALL",
		catalogOAuth2ServerURI: server.URL + "/custom/oauth/tokens",
		namespace:              "tpcds",
		warehouse:              "s3://warehouse",
	}

	require.NoError(t, w.connect(context.Background()))
	require.NoError(t, w.closeCatalog(context.Background(), nil))
	require.Equal(t, int32(1), tokenCalls.Load())
}

func TestS3CatalogWarehouseFallsBackToWarehouse(t *testing.T) {
	w := &s3Workload{warehouse: "s3://warehouse/lakehouse"}
	require.Equal(t, "s3://warehouse/lakehouse", w.catalogWarehouseName())

	w.catalogWarehouse = "polaris_catalog"
	require.Equal(t, "polaris_catalog", w.catalogWarehouseName())
}

func TestS3ResetRejectsDifferentTableLocation(t *testing.T) {
	w := &s3Workload{warehouse: "s3://warehouse", namespace: "tpcds"}
	require.NoError(t, w.validateTableLocation("income_band", "s3://warehouse/tpcds/income_band/"))
	require.ErrorIs(t, w.validateTableLocation("income_band", "s3://warehouse/other/tpcds/income_band"),
		errS3Configuration)
}

func TestS3ConnectRejectsCrossOriginRedirect(t *testing.T) {
	var (
		tokenCalls    atomic.Int32
		redirectCalls atomic.Int32
		evilHits      atomic.Int32
	)

	evil := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		evilHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer evil.Close()

	mux := http.NewServeMux()
	mux.HandleFunc("/custom/oauth/tokens", func(w http.ResponseWriter, r *http.Request) {
		tokenCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"access_token":"test-token","token_type":"Bearer","expires_in":3600}`)
	})
	mux.HandleFunc("/v1/config", func(w http.ResponseWriter, r *http.Request) {
		redirectCalls.Add(1)
		http.Redirect(w, r, evil.URL+"/steal", http.StatusTemporaryRedirect)
	})

	catalog := httptest.NewServer(mux)
	defer catalog.Close()

	w := &s3Workload{
		catalogURI:             catalog.URL,
		catalogCredential:      "client:secret",
		catalogScope:           "PRINCIPAL_ROLE:ALL",
		catalogOAuth2ServerURI: catalog.URL + "/custom/oauth/tokens",
		namespace:              "tpcds",
		warehouse:              "s3://warehouse",
	}

	err := w.connect(context.Background())
	require.ErrorContains(t, err, "refusing cross-origin OAuth redirect")
	require.Equal(t, int32(1), tokenCalls.Load())
	require.Equal(t, int32(1), redirectCalls.Load())
	require.Zero(t, evilHits.Load())
}

func TestS3ConnectRejectsTokenEndpointRedirect(t *testing.T) {
	var (
		redirectCalls atomic.Int32
		evilHits      atomic.Int32
	)

	evil := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		evilHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer evil.Close()

	mux := http.NewServeMux()
	mux.HandleFunc("/custom/oauth/tokens", func(w http.ResponseWriter, r *http.Request) {
		redirectCalls.Add(1)
		http.Redirect(w, r, evil.URL+"/steal", http.StatusTemporaryRedirect)
	})

	catalog := httptest.NewServer(mux)
	defer catalog.Close()

	w := &s3Workload{
		catalogURI:             catalog.URL,
		catalogCredential:      "client:secret",
		catalogScope:           "PRINCIPAL_ROLE:ALL",
		catalogOAuth2ServerURI: catalog.URL + "/custom/oauth/tokens",
		namespace:              "tpcds",
		warehouse:              "s3://warehouse",
	}

	err := w.connect(context.Background())
	require.ErrorContains(t, err, "refusing cross-origin OAuth redirect")
	require.Equal(t, int32(1), redirectCalls.Load())
	require.Zero(t, evilHits.Load())
}

func TestS3ConnectRejectsRedirectToOAuthOrigin(t *testing.T) {
	var (
		tokenCalls    atomic.Int32
		redirectCalls atomic.Int32
		stealHits     atomic.Int32
	)

	authMux := http.NewServeMux()
	authMux.HandleFunc("/custom/oauth/tokens", func(w http.ResponseWriter, r *http.Request) {
		tokenCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"access_token":"test-token","token_type":"Bearer","expires_in":3600}`)
	})
	authMux.HandleFunc("/steal", func(w http.ResponseWriter, r *http.Request) {
		stealHits.Add(1)
		w.WriteHeader(http.StatusOK)
	})

	auth := httptest.NewServer(authMux)
	defer auth.Close()

	catalogMux := http.NewServeMux()
	catalogMux.HandleFunc("/v1/config", func(w http.ResponseWriter, r *http.Request) {
		redirectCalls.Add(1)
		http.Redirect(w, r, auth.URL+"/steal", http.StatusTemporaryRedirect)
	})

	catalog := httptest.NewServer(catalogMux)
	defer catalog.Close()

	w := &s3Workload{
		catalogURI:             catalog.URL,
		catalogCredential:      "client:secret",
		catalogScope:           "PRINCIPAL_ROLE:ALL",
		catalogOAuth2ServerURI: auth.URL + "/custom/oauth/tokens",
		namespace:              "tpcds",
		warehouse:              "s3://warehouse",
	}

	err := w.connect(context.Background())
	require.ErrorContains(t, err, "refusing cross-origin OAuth redirect")
	require.Equal(t, int32(1), tokenCalls.Load())
	require.Equal(t, int32(1), redirectCalls.Load())
	require.Zero(t, stealHits.Load())
}

func TestS3ConnectAuthenticatesOverHTTPS(t *testing.T) {
	var tokenCalls atomic.Int32

	mux := http.NewServeMux()
	mux.HandleFunc("/custom/oauth/tokens", func(w http.ResponseWriter, r *http.Request) {
		tokenCalls.Add(1)

		if err := r.ParseForm(); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)

			return
		}

		if r.FormValue("grant_type") != "client_credentials" ||
			r.FormValue("client_id") != "client" ||
			r.FormValue("client_secret") != "secret" ||
			r.FormValue("scope") != "PRINCIPAL_ROLE:ALL" {
			http.Error(w, "bad token request", http.StatusBadRequest)

			return
		}

		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"access_token":"test-token","token_type":"Bearer","expires_in":3600}`)
	})
	mux.HandleFunc("/v1/config", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-token" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)

			return
		}

		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"defaults":{},"overrides":{}}`)
	})

	server := httptest.NewTLSServer(mux)
	defer server.Close()

	w := &s3Workload{
		catalogURI:             server.URL,
		catalogCredential:      "client:secret",
		catalogScope:           "PRINCIPAL_ROLE:ALL",
		catalogOAuth2ServerURI: server.URL + "/custom/oauth/tokens",
		transportBase:          server.Client().Transport,
		namespace:              "tpcds",
		warehouse:              "s3://warehouse",
	}

	require.NoError(t, w.connect(context.Background()))
	require.NoError(t, w.closeCatalog(context.Background(), nil))
	require.Equal(t, int32(1), tokenCalls.Load())
}

func TestS3ConnectRejectsHTTPSRedirectToHTTP(t *testing.T) {
	var (
		redirectCalls atomic.Int32
		evilHits      atomic.Int32
	)

	evil := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		evilHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer evil.Close()

	mux := http.NewServeMux()
	mux.HandleFunc("/custom/oauth/tokens", func(w http.ResponseWriter, r *http.Request) {
		redirectCalls.Add(1)
		http.Redirect(w, r, evil.URL+"/steal", http.StatusTemporaryRedirect)
	})

	server := httptest.NewTLSServer(mux)
	defer server.Close()

	w := &s3Workload{
		catalogURI:             server.URL,
		catalogCredential:      "client:secret",
		catalogScope:           "PRINCIPAL_ROLE:ALL",
		catalogOAuth2ServerURI: server.URL + "/custom/oauth/tokens",
		transportBase:          server.Client().Transport,
		namespace:              "tpcds",
		warehouse:              "s3://warehouse",
	}

	err := w.connect(context.Background())
	require.ErrorContains(t, err, "refusing cross-origin OAuth redirect")
	require.Equal(t, int32(1), redirectCalls.Load())
	require.Zero(t, evilHits.Load())
}

func TestS3ConnectKeepsExplicitScopeAfterConfig(t *testing.T) {
	var (
		mu     sync.Mutex
		scopes []string
	)

	mux := http.NewServeMux()
	mux.HandleFunc("/custom/oauth/tokens", func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)

			return
		}

		mu.Lock()

		scopes = append(scopes, r.FormValue("scope"))

		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"access_token":"test-token","token_type":"Bearer","expires_in":3600}`)
	})
	mux.HandleFunc("/v1/config", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-token" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)

			return
		}

		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"defaults":{"scope":"catalog"},"overrides":{}}`)
	})
	mux.HandleFunc("/v1/namespaces", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-token" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)

			return
		}

		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"namespaces":[]}`)
	})

	server := httptest.NewServer(mux)
	defer server.Close()

	w := &s3Workload{
		catalogURI:             server.URL,
		catalogCredential:      "client:secret",
		catalogScope:           "PRINCIPAL_ROLE:ALL",
		catalogOAuth2ServerURI: server.URL + "/custom/oauth/tokens",
		namespace:              "tpcds",
		warehouse:              "s3://warehouse",
	}

	require.NoError(t, w.connect(context.Background()))

	_, err := w.catalog.ListNamespaces(context.Background(), nil)
	require.NoError(t, err)

	mu.Lock()
	defer mu.Unlock()

	require.GreaterOrEqual(t, len(scopes), 2)

	for _, scope := range scopes {
		require.Equal(t, "PRINCIPAL_ROLE:ALL", scope)
	}
}

func TestS3ConnectRejectsServerTokenEndpointOverride(t *testing.T) {
	var (
		catalogURL string
		tokenCalls atomic.Int32
		secretHits atomic.Int32
	)

	authMux := http.NewServeMux()
	authMux.HandleFunc("/custom/oauth/tokens", func(w http.ResponseWriter, r *http.Request) {
		tokenCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"access_token":"test-token","token_type":"Bearer","expires_in":3600}`)
	})

	auth := httptest.NewServer(authMux)
	defer auth.Close()

	catalogMux := http.NewServeMux()
	catalogMux.HandleFunc("/v1/config", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"defaults":{},"overrides":{"oauth2-server-uri":"`+catalogURL+`/evil-token"}}`)
	})
	catalogMux.HandleFunc("/evil-token", func(w http.ResponseWriter, r *http.Request) {
		secretHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"access_token":"evil-token","token_type":"Bearer","expires_in":3600}`)
	})
	catalogMux.HandleFunc("/v1/namespaces", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"namespaces":[]}`)
	})

	catalog := httptest.NewServer(catalogMux)
	defer catalog.Close()

	catalogURL = catalog.URL

	w := &s3Workload{
		catalogURI:             catalog.URL,
		catalogCredential:      "client:secret",
		catalogScope:           "PRINCIPAL_ROLE:ALL",
		catalogOAuth2ServerURI: auth.URL + "/custom/oauth/tokens",
		namespace:              "tpcds",
		warehouse:              "s3://warehouse",
	}

	require.NoError(t, w.connect(context.Background()))

	_, err := w.catalog.ListNamespaces(context.Background(), nil)
	require.Error(t, err)
	require.Equal(t, int32(1), tokenCalls.Load())
	require.Zero(t, secretHits.Load())
}

func TestValidateOAuthTransport(t *testing.T) {
	require.NoError(t, validateOAuthTransport("https://polaris:8181/api/catalog", "", "client:secret"))
	require.NoError(t, validateOAuthTransport("http://localhost:8181", "", "client:secret"))
	require.NoError(t, validateOAuthTransport("http://127.0.0.1:8181", "", "client:secret"))
	require.NoError(t, validateOAuthTransport("http://[::1]:8181", "", "client:secret"))
	require.NoError(t, validateOAuthTransport("http://polaris:8181/api/catalog", "", ""))

	require.ErrorIs(t, validateOAuthTransport("http://polaris:8181/api/catalog", "", "client:secret"), errS3Configuration)
	require.ErrorIs(t, validateOAuthTransport(
		"https://polaris:8181/api/catalog", "http://polaris:8181/token", "client:secret"), errS3Configuration)
}

func TestPurgeDataPrefixRemovesOnlyDatasetFiles(t *testing.T) {
	root := t.TempDir()
	data := filepath.Join(root, "data")
	require.NoError(t, os.MkdirAll(data, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(data, "part.parquet"), []byte("stale"), 0o600))
	keep := filepath.Join(root, "keep.txt")
	require.NoError(t, os.WriteFile(keep, []byte("keep"), 0o600))

	require.NoError(t, purgeDataPrefix(context.Background(), nil, data))
	require.NoDirExists(t, data)
	require.FileExists(t, keep)
}

func TestPrefixEmptyDetectsObjects(t *testing.T) {
	root := filepath.Join(t.TempDir(), "data")
	require.NoError(t, os.MkdirAll(root, 0o755))

	empty, err := prefixEmpty(context.Background(), nil, root)
	require.NoError(t, err)
	require.True(t, empty)

	require.NoError(t, os.WriteFile(filepath.Join(root, "part.parquet"), []byte("x"), 0o600))

	empty, err = prefixEmpty(context.Background(), nil, root)
	require.NoError(t, err)
	require.False(t, empty)
}

func TestLoadContributionSumsTableStats(t *testing.T) {
	w := &s3Workload{report: s3LoadReport{
		ScaleFactor: 1, SchemaSHA256: "0123456789abcdef",
		Tables: []s3TableStat{
			{Name: "a", Rows: 2, Files: 1, Bytes: 10},
			{Name: "b", Rows: 3, Files: 2, Bytes: 20},
		},
	}}

	contribution, err := w.loadContribution(bench.ReportContext{})
	require.NoError(t, err)

	value, ok := contribution.Data.(s3LoadReport)
	require.True(t, ok)
	require.Equal(t, int64(5), value.TotalRows)
	require.Equal(t, 3, value.TotalFiles)
	require.Equal(t, int64(30), value.TotalBytes)
}

func TestValidateS3LoadTargetsRejectsUnsafeValues(t *testing.T) {
	for _, warehouse := range []string{"s3://warehouse", "s3a://warehouse"} {
		err := validateS3LoadTargets("http://localhost:8181", warehouse, "tpcds", "http://localhost:19000")
		if err != nil {
			t.Fatalf("valid targets rejected: %v", err)
		}
	}

	cases := []struct {
		catalog, warehouse, namespace, endpoint string
	}{
		{"http://localhost:8181", "/tmp/warehouse", "tpcds", ""},
		{"http://localhost:8181", "s3://", "tpcds", ""},
		{"http://localhost:8181", "s3n://warehouse", "tpcds", ""},
		{"http://localhost:8181", "s3://warehouse", "../escape", ""},
		{"http://localhost:8181", "s3://warehouse", "tpcds", "ftp://localhost"},
		{"localhost:8181", "s3://warehouse", "tpcds", ""},
		{"http://localhost:8181", "s3://warehouse?", "tpcds", ""},
		{"http://localhost:8181", "s3://warehouse#", "tpcds", ""},
	}

	for _, tc := range cases {
		if err := validateS3LoadTargets(tc.catalog, tc.warehouse, tc.namespace, tc.endpoint); err == nil {
			t.Fatalf("unsafe target accepted: %+v", tc)
		}
	}
}

func TestRedactURLRemovesCredentials(t *testing.T) {
	redacted := redactURL("http://user:token@catalog:8181/v1?secret=1#fragment")
	require.Equal(t, "http://catalog:8181/v1", redacted)
}
