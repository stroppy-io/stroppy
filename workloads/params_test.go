package workloads_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stroppy-io/stroppy/v6/pkg/bench"
	_ "github.com/stroppy-io/stroppy/v6/workloads/all"
)

func TestBuiltInWorkloadParameterSchemas(t *testing.T) {
	t.Parallel()

	loadRetries := boundedIntParam("load-retries", 2, "LOAD_RETRIES", "loadRetries", 0)
	loadRetries.Constraints = append(loadRetries.Constraints, bench.Constraint{Kind: "max", Value: 100})

	tests := []struct {
		name string
		want []bench.ParamSchema
	}{
		{"execute_sql", []bench.ParamSchema{
			param("sql-body", bench.ParamTypeString, "", "SQL_BODY", "sqlBody"),
			param("sql-file", bench.ParamTypeString, "", "SQL_FILE", "sqlFile"),
		}},
		{"simple", []bench.ParamSchema{}},
		{"tpcb/tx", []bench.ParamSchema{
			param("load-workers", bench.ParamTypeInt, 1, "LOAD_WORKERS", "loadWorkers"),
			param("retry-attempts", bench.ParamTypeInt, 3, "RETRY_ATTEMPTS", "retryAttempts"),
			param("scale-factor", bench.ParamTypeInt, 1, "SCALE_FACTOR", "scaleFactor"),
			param("sql-file", bench.ParamTypeString, "", "SQL_FILE", "sqlFile"),
			param("tx-isolation", bench.ParamTypeString, "", "TX_ISOLATION", "txIsolation"),
		}},
		{"tpcc/procs", tpccParamSchema()},
		{"tpcc/tx", tpccParamSchema()},
		{"tpcds", []bench.ParamSchema{
			param("benchmark", bench.ParamTypeBool, false, "BENCHMARK", "benchmark"),
			tpcdsCacheStateParam(),
			param("catalog-credential", bench.ParamTypeString, "<redacted>", "CATALOG_CREDENTIAL", "catalogCredential"),
			param("catalog-oauth2-server-uri", bench.ParamTypeString, "<redacted>",
				"CATALOG_OAUTH2_SERVER_URI", "catalogOauth2ServerUri"),
			param("catalog-scope", bench.ParamTypeString, "", "CATALOG_SCOPE", "catalogScope"),
			param("catalog-uri", bench.ParamTypeString, "<redacted>", "CATALOG_URI", "catalogUri"),
			param("catalog-warehouse", bench.ParamTypeString, "<redacted>", "CATALOG_WAREHOUSE", "catalogWarehouse"),
			param("dataset-id", bench.ParamTypeString, "", "DATASET_ID", "datasetId"),
			param("load-report", bench.ParamTypeString, "", "LOAD_REPORT", "loadReport"),
			param("load-workers", bench.ParamTypeInt, 0, "LOAD_WORKERS", "loadWorkers"),
			tpcdsModeParam(),
			param("namespace", bench.ParamTypeString, "tpcds", "NAMESPACE", "namespace"),
			param("pg-unlogged", bench.ParamTypeBool, false, "PG_UNLOGGED", "pgUnlogged"),
			param("query-benchmark", bench.ParamTypeBool, false, "QUERY_BENCHMARK", "queryBenchmark"),
			boundedIntParam("query-repetitions", 1, "QUERY_REPETITIONS", "queryRepetitions", 1),
			param("query-seed", bench.ParamTypeInt64, int64(19620718), "QUERY_SEED", "querySeed"),
			param("query-stream", bench.ParamTypeInt, 0, "QUERY_STREAM", "queryStream"),
			param("query-warmup", bench.ParamTypeBool, false, "QUERY_WARMUP", "queryWarmup"),
			tpcDSRefreshSetParam(),
			param("s3-endpoint", bench.ParamTypeString, "<redacted>", "S3_ENDPOINT", "s3Endpoint"),
			param("s3-metrics-url", bench.ParamTypeString, "", "S3_METRICS_URL", "s3MetricsUrl"),
			param("s3-region", bench.ParamTypeString, "", "S3_REGION", "s3Region"),
			param("scale-factor", bench.ParamTypeFloat64, float64(1), "SCALE_FACTOR", "scaleFactor"),
			param("schema-file", bench.ParamTypeString, "", "SCHEMA_FILE", "schemaFile"),
			mppDialectParam("mariadb"),
			param("sql-file", bench.ParamTypeString, "", "SQL_FILE", "sqlFile"),
			boundedIntParam("streams", 1, "STREAMS", "streams", 1),
			param("validate-force", bench.ParamTypeBool, false, "VALIDATE_FORCE", "validateForce"),
			param("warehouse", bench.ParamTypeString, "s3://warehouse", "WAREHOUSE", "warehouse"),
			param("ydb-store-mode", bench.ParamTypeString, "column", "YDB_STORE_MODE", "ydbStoreMode"),
		}},
		{"tpch/tx", []bench.ParamSchema{
			param("catalog-credential", bench.ParamTypeString, "<redacted>", "CATALOG_CREDENTIAL", "catalogCredential"),
			param("catalog-oauth2-server-uri", bench.ParamTypeString, "",
				"CATALOG_OAUTH2_SERVER_URI", "catalogOauth2ServerUri"),
			param("catalog-scope", bench.ParamTypeString, "", "CATALOG_SCOPE", "catalogScope"),
			param("catalog-uri", bench.ParamTypeString, "http://localhost:8181", "CATALOG_URI", "catalogUri"),
			param("catalog-warehouse", bench.ParamTypeString, "", "CATALOG_WAREHOUSE", "catalogWarehouse"),
			boundedIntParam("file-rows", 65536, "FILE_ROWS", "fileRows", 1),
			param("iceberg-reset", bench.ParamTypeBool, false, "ICEBERG_RESET", "icebergReset"),
			param("impala-catalog", bench.ParamTypeString, "tpch_rest", "IMPALA_CATALOG", "impalaCatalog"),
			boundedIntParam("load-chunk-units", 10000, "LOAD_CHUNK_UNITS", "loadChunkUnits", 1),
			param("load-id", bench.ParamTypeString, "", "LOAD_ID", "loadId"),
			param("load-recovery", bench.ParamTypeBool, true, "LOAD_RECOVERY", "loadRecovery"),
			param("load-report", bench.ParamTypeString, "", "LOAD_REPORT", "loadReport"),
			loadRetries,
			boundedIntParam("load-retry-attempts", 3, "LOAD_RETRY_ATTEMPTS", "loadRetryAttempts", 1),
			param("load-workers", bench.ParamTypeInt, 0, "LOAD_WORKERS", "loadWorkers"),
			tpchModeParam(),
			param("namespace", bench.ParamTypeString, "tpch", "NAMESPACE", "namespace"),
			param("pg-unlogged", bench.ParamTypeBool, false, "PG_UNLOGGED", "pgUnlogged"),
			picodataLimitParam("pico-motion-row-max", "PICO_MOTION_ROW_MAX", "picoMotionRowMax"),
			picodataLimitParam("pico-vdbe-opcode-max", "PICO_VDBE_OPCODE_MAX", "picoVdbeOpcodeMax"),
			tpchSeedParam(),
			boundedIntParam("query-stream", 0, "QUERY_STREAM", "queryStream", 0),
			param("refresh-functions", bench.ParamTypeBool, false, "REFRESH_FUNCTIONS", "refreshFunctions"),
			tpchRefreshSetParam(),
			tpchReportRowsParam(),
			param("resume-load", bench.ParamTypeBool, false, "RESUME_LOAD", "resumeLoad"),
			boundedIntParam("row-group-rows", 1_000_000, "ROW_GROUP_ROWS", "rowGroupRows", 1),
			param("s3-endpoint", bench.ParamTypeString, "", "S3_ENDPOINT", "s3Endpoint"),
			param("s3-region", bench.ParamTypeString, "", "S3_REGION", "s3Region"),
			param("scale-factor", bench.ParamTypeFloat64, float64(1), "SCALE_FACTOR", "scaleFactor"),
			param("skip-load-verification", bench.ParamTypeBool, false, "SKIP_LOAD_VERIFICATION", "skipLoadVerification"),
			mppDialectParam(),
			param("sql-file", bench.ParamTypeString, "", "SQL_FILE", "sqlFile"),
			boundedIntParam("streams", 1, "STREAMS", "streams", 1),
			param("warehouse", bench.ParamTypeString, "s3://warehouse", "WAREHOUSE", "warehouse"),
			param("ydb-store-mode", bench.ParamTypeString, "column", "YDB_STORE_MODE", "ydbStoreMode"),
		}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			description, err := bench.Describe(tt.name)
			if err != nil {
				t.Fatal(err)
			}

			got := workloadParams(description.Params)
			if !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("parameter schema mismatch\n got: %#v\nwant: %#v", got, tt.want)
			}
		})
	}
}

// TestBuiltInWorkloadsDoNotReadPublicEnvDirectly pins the H823 invariant that a
// built-in workload never reaches for process env directly: every knob is typed
// and resolved through the scene/param machinery. bench.Env is gone, so any
// leftover bench.Env/EnvInt/EnvFloat call is a regression.
func TestBuiltInWorkloadsDoNotReadPublicEnvDirectly(t *testing.T) {
	t.Parallel()

	fset := token.NewFileSet()

	err := filepath.WalkDir(".", func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}

		if entry.IsDir() || strings.HasSuffix(path, "_test.go") || filepath.Ext(path) != ".go" {
			return nil
		}

		file, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			return err
		}

		ast.Inspect(file, func(node ast.Node) bool {
			call, ok := node.(*ast.CallExpr)
			if !ok {
				return true
			}

			selector, ok := call.Fun.(*ast.SelectorExpr)
			if !ok || len(call.Args) == 0 || !isEnvRead(selector.Sel.Name) {
				return true
			}

			pkg, ok := selector.X.(*ast.Ident)
			if !ok || pkg.Name != "bench" {
				return true
			}

			literal, ok := call.Args[0].(*ast.BasicLit)
			if !ok {
				return true
			}

			name, err := strconv.Unquote(literal.Value)
			if err == nil {
				t.Errorf("%s reads public workload knob %s through bench.%s", path, name, selector.Sel.Name)
			}

			return true
		})

		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func isEnvRead(name string) bool {
	return name == "Env" || name == "EnvInt" || name == "EnvFloat"
}

func picodataLimitParam(name, env, config string) bench.ParamSchema {
	limit := param(name, bench.ParamTypeUint64, uint64(0), env, config)
	limit.Constraints = []bench.Constraint{{Kind: "max", Value: uint64(1<<63 - 1)}}

	return limit
}

func tpcdsCacheStateParam() bench.ParamSchema {
	cache := param("cache-state", bench.ParamTypeString, "unspecified", "CACHE_STATE", "cacheState")
	cache.Constraints = []bench.Constraint{{Kind: "one-of", Value: []string{"cold", "warm", "unspecified"}}}

	return cache
}

func tpcDSRefreshSetParam() bench.ParamSchema {
	value := param("refresh-set", bench.ParamTypeInt64, int64(1), "REFRESH_SET", "refreshSet")
	value.Constraints = []bench.Constraint{{Kind: "min", Value: int64(1)}}

	return value
}

func tpchRefreshSetParam() bench.ParamSchema {
	value := param("refresh-set", bench.ParamTypeInt64, int64(1), "REFRESH_SET", "refreshSet")
	value.Constraints = []bench.Constraint{{Kind: "min", Value: int64(1)}, {Kind: "max", Value: int64(999)}}

	return value
}

func tpcdsModeParam() bench.ParamSchema {
	value := param("mode", bench.ParamTypeString, "legacy", "MODE", "mode")
	value.Constraints = []bench.Constraint{{Kind: "one-of", Value: []string{"legacy", "queries", "benchmark"}}}

	return value
}

func tpchModeParam() bench.ParamSchema {
	value := param("mode", bench.ParamTypeString, "legacy", "MODE", "mode")
	value.Constraints = []bench.Constraint{{Kind: "one-of", Value: []string{
		"legacy", "full", "power", "power-query-only", "throughput", "throughput-query-only", "qualification",
	}}}

	return value
}

func tpchReportRowsParam() bench.ParamSchema {
	rows := param("report-rows", bench.ParamTypeString, "sample", "REPORT_ROWS", "reportRows")
	rows.Constraints = []bench.Constraint{{Kind: "one-of", Value: []string{"sample", "full"}}}

	return rows
}

func tpchSeedParam() bench.ParamSchema {
	seed := param("query-seed", bench.ParamTypeInt64, int64(19620718), "QUERY_SEED", "querySeed")
	seed.Constraints = []bench.Constraint{{Kind: "min", Value: int64(1)}, {Kind: "max", Value: int64(2147483646)}}

	return seed
}

func boundedIntParam(name string, fallback int, env, config string, minimum int) bench.ParamSchema {
	value := param(name, bench.ParamTypeInt, fallback, env, config)
	value.Constraints = []bench.Constraint{{Kind: "min", Value: minimum}}

	return value
}

// mppDialectParam is the sql-dialect knob of the workloads that ship a Greenplum-family schema.
func mppDialectParam(extra ...string) bench.ParamSchema {
	dialect := param("sql-dialect", bench.ParamTypeString, "", "SQL_DIALECT", "sqlDialect")
	dialect.Constraints = []bench.Constraint{{Kind: "one-of", Value: append([]string{"", "pg", "gp"}, extra...)}}

	return dialect
}

func tpccParamSchema() []bench.ParamSchema {
	warmup := param("warmup", bench.ParamTypeDuration, "0s", "WARMUP", "warmup")
	warmup.Constraints = []bench.Constraint{{Kind: "min", Value: time.Duration(0)}}
	dialect := param("sql-dialect", bench.ParamTypeString, "", "SQL_DIALECT", "sqlDialect")
	dialect.Constraints = []bench.Constraint{{Kind: "one-of", Value: []string{
		"", "pg", "mysql", "pico", "ydb", "ydb_no_indexes", "tidb", "crdb", "crdb24",
	}}}

	terminalModel := param("terminal-model", bench.ParamTypeString, "stress", "TERMINAL_MODEL", "terminalModel")
	terminalModel.Constraints = []bench.Constraint{{Kind: "one-of", Value: []string{"stress", "strict"}}}

	return []bench.ParamSchema{
		param("delivery-results", bench.ParamTypeString, "tpcc-delivery.jsonl", "DELIVERY_RESULTS", "deliveryResults"),
		boundedIntParam("load-chunk-units", 10000, "LOAD_CHUNK_UNITS", "loadChunkUnits", 1),
		param("load-id", bench.ParamTypeString, "", "LOAD_ID", "loadId"),
		derivedParam(
			"load-items",
			bench.ParamTypeBool,
			"LOAD_ITEMS",
			"loadItems",
			"true when warehouse-start is 1",
		),
		param("load-recovery", bench.ParamTypeBool, true, "LOAD_RECOVERY", "loadRecovery"),
		boundedIntParam("load-retry-attempts", 3, "LOAD_RETRY_ATTEMPTS", "loadRetryAttempts", 1),
		param("load-workers", bench.ParamTypeInt, 1, "LOAD_WORKERS", "loadWorkers"),
		param("pacing", bench.ParamTypeBool, false, "PACING", "pacing"),
		param("pg-unlogged", bench.ParamTypeBool, false, "PG_UNLOGGED", "pgUnlogged"),
		param("resume-load", bench.ParamTypeBool, false, "RESUME_LOAD", "resumeLoad"),
		param("retry-attempts", bench.ParamTypeInt, 3, "RETRY_ATTEMPTS", "retryAttempts"),
		param("scale-factor", bench.ParamTypeInt, 1, "SCALE_FACTOR", "scaleFactor", "warehouses"),
		param("spread-warehouses", bench.ParamTypeBool, false, "SPREAD_WAREHOUSES", "spreadWarehouses"),
		dialect,
		param("sql-file", bench.ParamTypeString, "", "SQL_FILE", "sqlFile"),
		terminalModel,
		param("tx-isolation", bench.ParamTypeString, "", "TX_ISOLATION", "txIsolation"),
		param("warehouse-start", bench.ParamTypeInt, 1, "WAREHOUSE_START", "warehouseStart"),
		warmup,
	}
}

func param(
	name string,
	typ bench.ParamType,
	defaultValue any,
	env, config string,
	aliases ...string,
) bench.ParamSchema {
	return bench.ParamSchema{
		Name: name, Flag: "--" + name, Scope: bench.ParamScopeWorkload,
		Type: typ, Default: defaultValue, Env: env,
		Aliases: aliases, Config: config,
	}
}

func derivedParam(
	name string,
	typ bench.ParamType,
	env, config, defaultDescription string,
) bench.ParamSchema {
	schema := param(name, typ, nil, env, config)
	schema.DefaultDescription = defaultDescription

	return schema
}

func workloadParams(params []bench.ParamSchema) []bench.ParamSchema {
	workload := make([]bench.ParamSchema, 0, len(params))
	for _, schema := range params {
		if schema.Scope != bench.ParamScopeWorkload {
			continue
		}

		schema.Description = ""
		workload = append(workload, schema)
	}

	return workload
}
