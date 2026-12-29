# TPC-DS workload

The registered `tpcds` workload loads all 24 TPC-DS tables and runs the
99-query suite (103 SQL statements because queries 14, 23, 24, and 39 have two
parts). Canonical dsdgen rows stream through the `workloads/tpcds/tpcdsgen`
batch adapter and `Bench.Insert`.

## Run it

```bash
./build/stroppy run tpcds -d pg \
  -D url=postgres://postgres:postgres@localhost:5432/stroppy \
  --scale-factor 0.01

# Greenplum, Greengage, WarehousePG and Cloudberry use the pg driver and their own schema.
./build/stroppy run tpcds -d pg --sql-dialect gp \
  -D url=postgres://gpadmin@localhost:5432/stroppy --scale-factor 1

./build/stroppy run tpcds -d mysql \
  -D 'url=root:pass@tcp(127.0.0.1:3306)/stroppy?charset=utf8mb4&parseTime=true' \
  --scale-factor 0.01 --load-workers 4

./build/stroppy run tpcds -d ydb \
  -D url=grpc://localhost:2136/local --scale-factor 0.01

# Picodata supports loading only; query execution is not yet supported.
./build/stroppy run tpcds -d pico \
  -D url=postgres://admin:T0psecret@localhost:1331/admin --scale-factor 0.01 \
  --no-steps workload
```

Typed workload parameters are listed by `stroppy run tpcds --help`:

- `--scale-factor` accepts any positive value.
- `--load-workers` sets the workers used to load each table.
- `--pg-unlogged` uses PostgreSQL unlogged tables during the load.
- `--ydb-store-mode` selects `column` (default) or `row` tables on YDB.
- `--streams` selects the number of generated query streams.
- `--query-stream` explicitly selects one generated stream; when omitted, the
  checked-in canonical query set is used.
- `--query-seed` seeds generated streams.
- `--schema-file` and `--sql-file` override the dialect schema and query files.
- `--sql-dialect` selects a built-in dialect: `pg`, `gp`, or `mariadb`; empty picks by driver.
  `pg` and `gp` need the pg driver. `gp` is for Greenplum-family MPP servers and
  cannot be combined with `--schema-file` or `--pg-unlogged`; `--sql-file` works
  with it and runs your queries on the gp schema. `mariadb` needs the mysql driver,
  uses the MySQL schema and `mariadb.sql`, and applies to generated streams too.
  Schema/query file overrides still take precedence.
- `--validate-force` compares reference answers outside SF=1 on supported baked
  query dialects; comparison remains diagnostic.

Reason cardinality follows specification 4.0.0 Table 3-2: 35 rows at SF=1,
65 at SF=1000, and 75 at SF=100000. The kit 4.0.0 C generator instead fixes
this table at 75 rows, which disagrees with its qualification answers. Reload
existing datasets after this correction: return-fact reason keys change too.
C-oracle comparisons for reason and return tables require the specification's
reason counts in `tools/scaling.dst` before compiling the reference generator.

Some static dimensions do not shrink with the scale factor.
`customer_demographics`, for example, always has about 1.9 million rows, so
small-scale loads are still substantial.

## Setup and execution

Setup runs these gatable steps in order:

1. `drop_schema`
2. `create_schema` (or `create_schema_column` for YDB column storage)
3. `set_unlogged` when requested on PostgreSQL
4. `load_data`, streaming all 24 tables through `driver.InsertRequest`
5. `create_indexes`
6. `set_logged` when unlogged loading was enabled
7. `analyze`
8. `validate_answers` for the baked query set on PostgreSQL, MySQL, TiDB, YugabyteDB, or YDB

On supported query dialects, each `workload` iteration resolves the selected
stream and executes every query in order. The default is the checked-in
canonical qualification set. On PostgreSQL, MySQL, TiDB, and YDB, `--query-stream`
generates a reproducible stream in process, while `--streams N` assigns
generated streams to virtual users for a throughput run. Each stream uses its
own reproducible parameter values and query order derived from `--query-seed`.

```bash
./build/stroppy run tpcds -d pg --scale-factor 1 \
  --query-stream 0 --query-seed 42
./build/stroppy run tpcds -d pg --scale-factor 1 --streams 4 \
  --executor constant-vus --vus 4 --duration 10m
```

Generated streams include all 99 query IDs (103 SQL statements,
including multipart queries). Any generator skip is a setup error listing the
unsupported queries, rather than a successful partial run. Load-only runs that
exclude the workload step do not require query generation.

YDB supports both the baked power-test query set and generated streams. Its
generated streams render YQL directly (YDB cross joins, YQL builtins,
date-string comparisons, and CTE column aliases). PostgreSQL, MySQL, TiDB,
YugabyteDB, and YDB compare the same SF=1 reference answers on the baked query
set. YDB submits complete YQL requests on pinned connections.
Differences and query errors remain visible as failed validation results; a
warning explains that data generation, SQL-port semantics, collation, or numeric
behavior may be responsible rather than a database defect. Cross-engine answer
comparison is diagnostic, not certification of the SQL port.

## Per-query measurements

Every attempted workload statement records `tpcds_query_<N>_duration` in
milliseconds, plus `_runs`, `_errors`, and `_elapsed_total` counters. Multipart
queries use `_a` and `_b` before the metric suffix, for example
`tpcds_query_14_a_duration`. Baked queries and generated streams use the same
names. SQL overrides retain their original query labels. Labels containing
characters other than ASCII letters, digits, and underscores, or exceeding
200 bytes, use the metric suffix `custom_<SHA-256 of the original label>`.
Labels already beginning with `custom_` are hashed too, so literal labels cannot
impersonate an encoded label. Setup and answer validation do not enter these
measurements.

Duration covers the complete `Bench.Exec` call, including cursor closure and
error detection. SQL failures, statement timeouts, and canceled in-flight
attempts retain their elapsed time; queries not started after cancellation do
not count. `_runs` counts all attempts, `_elapsed_total` sums all attempt times,
and `_errors` counts failed attempts. Histogram series carry
`outcome=success|error`, so successful timings remain separable for scoring.
The metric-level count, sum, and average combine both outcomes; use successful
series and reject incomplete/error-containing runs for a complete-suite score.
These are 103 statement measurements, not a computed 99-query TPC-DS score.

Histograms store a fixed number of bucket counts, not a bounded list of samples:
run length and observation count do not consume additional sample storage.
Buckets span sub-millisecond timings through hours and days, ending at the
largest Go duration. Counts and sums preserve long observations; percentiles
are approximate bucket upper bounds, not exact timings. Repeated iterations and
concurrent streams aggregate by query/outcome rather than retaining each pass.
Summary, JSON report, and OTLP expose the same measurements. Abrupt process
termination or unavailable telemetry transport cannot guarantee remote delivery.

## Qualification provenance

`dsqgen/qualification.json` contains the fixed substitutions from Appendix B of
the TPC-DS 4.0.0 specification, including its PDF SHA-256. Qualification is not
an RNG seed: the kit's `dsqgen -QUALIFY` selects ascending query order but does
not apply Appendix B values. Random query streams remain independently seeded.

`make gen-tpcds-qualification` renders `pg.sql`, `mysql.sql`, `mariadb.sql`, `trino.sql`, and `impala.sql` from that manifest
through the shared dialect transforms, retaining grouped-average rewrites and
numeric/date portability fixes. Contract tests require the embedded files to
match this output. Picodata and YDB retain their existing baked SQL ports with
the same fixed substitutions; YDB generated streams use the in-process YQL
generator instead, and `dsqgen -qualify` does not generate YDB qualification
files because `ydb.sql` is maintained separately.

Reference rows are imported from the kit's `answer_sets` with
`go run ./cmd/tpcds-answers -in PATH/answer_sets -out workloads/tpcds/answers_sf1.json`.
The importer removes terminal formatting, normalizes NULL markers and source
encoding, and preserves both result blocks for multipart queries. No expected
rows are generated from Stroppy execution.

`make integration-tpcds-sf1` loads a fresh PostgreSQL SF=1 database and requires
all 103 reference comparisons to pass, with no skips, errors, or differences.
The integration workflow runs this check before publishing its tested binary.
Use a disposable database: this target resets its schema.

## Dialect status

- **PostgreSQL:** all 103 baked statements, generated streams, and answer
  comparison are supported.
- **Greenplum family (`--sql-dialect gp`):** Greenplum 6 and 7, Greengage 6 and 7,
  WarehousePG and Apache Cloudberry run the pg queries on `schema.gp.sql`, which
  differs from the pg schema in physical design only. The fact tables, `inventory`
  and `item` are hash-distributed on their `*_item_sk`, so item joins and
  sales-to-returns joins stay on one segment; `customer`, `customer_address` and
  `customer_demographics` are hash-distributed on their key; the other dimensions
  are `DISTRIBUTED REPLICATED`. Fact tables and the three large dimensions are
  append-optimized, column-oriented, zstd level 1. There are no constraints,
  indexes or partitions, as in the pivotalguru/TPC-DS Greenplum kit, whose
  distribution keys these follow (it hashes the sales and returns tables on
  item plus ticket or order number; one column keeps them co-located with `item`
  as well). The server is checked before the first step: a Greenplum-family server
  without `--sql-dialect gp`, or `gp` against plain PostgreSQL, stops the run
  before any statement changes the database. A run with `--schema-file` skips
  this check, because its author owns the schema; `--sql-file` alone does not.
  Generated streams work.
- **MySQL:** all 103 baked statements, generated streams and answer comparison
  are supported. Generated queries 51 and 97 emulate FULL OUTER JOIN with
  LEFT JOIN UNION ALL an anti-matched RIGHT JOIN.
- **MariaDB 11.8 (`-d mysql --sql-dialect mariadb`):** uses dedicated `mariadb.sql`
  and the MySQL schema. Rollup rows are sorted and limited in an outer query;
  explicit grouping levels replace MySQL-only `GROUPING()` while preserving real
  NULL keys and hierarchy ranks. Baked queries, generated streams, and diagnostic
  answer comparison use this dialect; the default MySQL dialect is unchanged.
  `make integration-tpcds-mariadb` checks all statements in baked, generated, and
  two-stream modes at SF=0.01, then compares rollup results with MySQL fixtures.
  Set `STROPPY_MARIADB_URL` and `STROPPY_MYSQL_URL` to disposable databases; this
  target resets both schemas. MariaDB defaults to localhost:3368, MySQL to localhost:3307.
- **TiDB:** uses the MySQL baked queries, generated streams, and shared answer comparison.
- **YugabyteDB:** uses PostgreSQL baked queries, generated streams, and shared answer comparison.
- **YDB:** all 103 baked statements and generated streams run on the YQL port,
  with shared answer comparison on the baked set. Column storage is the default;
  row storage is optional. Dates are ISO text because TPC-DS spans years outside
  YDB's date epoch. Read-only `--query-benchmark` runs generated YQL streams on
  YDB. Full `--benchmark=true` runs on both column and row tables.
- **Picodata:** loading is supported. Query execution is not supported yet;
  use `--no-steps workload` for load-only runs.

The SQL ports also account for each engine's date arithmetic, grouping,
correlated-subquery, join, and type restrictions. See the headers of the
checked-in dialect files for the exact rewrites.

## Benchmark coverage

Ordinary runs retain the load and query-only behavior above. Opt into the complete
execution sequence on PostgreSQL, Greenplum-family servers (`--sql-dialect gp`),
MySQL, MariaDB (`--sql-dialect mariadb`), or YDB:

```bash
./build/stroppy run tpcds -d pg -D url=postgres://... \
  --benchmark=true --scale-factor 1 --streams 4
```

On YDB use `-d ydb --benchmark=true --streams 4` with `--ydb-store-mode column`
(the default) or `--ydb-store-mode row`. Staging tables use unique names and
the same storage type as the target. Grant permission to create and drop them. Each maintenance statement
commits separately, so a failed function can leave partial changes. The report
marks `non_atomic_refresh: true`. Use a dedicated dataset without other writers;
row counts come from the matching keys or transformed rows before each write.
Only a completed YDB benchmark load with `create_schema` creates a refresh
marker. Any YDB load, even with a schema override, invalidates the marker
before the first write. Staging uses native BulkUpsert for type conversion.
Use the same `--ydb-store-mode` to resume. After a failure, reload or
reconcile the dataset before continuing.

`--benchmark=true` uses one power stream, then `Sq` concurrent streams,
maintenance test 1, another `Sq` streams, and maintenance test 2, without reloading
or changing the selected database. `--streams` defaults to 4 in this mode and must
be even and at least 4. Each query stream runs all 99 query IDs (103 statements)
once on its own retained session, in Appendix D order. The normal executor,
iteration, and VU settings must remain at their single-iteration defaults.
Custom schema/query files, explicit `--query-stream`, and unlogged loading are
rejected before setup. Query substitutions use the existing reproducible
`--query-seed` generator, not certified reference-dsqgen substitutions.

The native dsdgen implementation generates refresh flat files before database
loading. Generation is not timed as maintenance; reading/loading staging files,
SQL transformations, deletes, and commits are timed. Each maintenance test applies
`Sq/2` distinct numbered sets serially. All four delete functions precede the seven
load functions. On PostgreSQL and MySQL families, each function has its own transaction. `tpcds.benchmark` in the
JSON report records each attempted function's set, committed rows, elapsed seconds,
and failure status, plus per-phase/per-stream query measurements.

The generator follows kit 4.0.0 source-schema values, with specification-correct
reason cardinalities. It corrects the kit's reused order IDs: refresh ticket/order
ranges start after initial data and all earlier refresh sets, preserving
sales/returns relationships and avoiding duplicate warehouse keys. Catalog
refresh orders draw a call-center ID with a current loaded revision instead of
the kit's zero key. Oracle tests normalize these corrected IDs before comparing
every remaining byte.

Full returns can leave a query 75 previous-year group with zero net quantity;
this alone does not indicate mismatched refresh keys. PostgreSQL (including the
Greenplum-family dialect), MySQL, and MariaDB guard that divisor with `NULLIF`,
excluding undefined ratios while retaining comparisons with nonzero divisors.
This applies to generated streams and baked qualification queries.

**Maintenance permanently changes the dataset.** A database-side
`stroppy_tpcds_refresh` marker rejects replay, wrong scale, and continuation after
an incomplete or ambiguous set. Fresh loads start at set 1. Continue existing data
only with explicit `--refresh-set` from the preceding successful report and both
`drop_schema` and `create_schema` disabled; inconsistent selections fail before setup:

```bash
./build/stroppy run tpcds -d pg -D url=postgres://... \
  --benchmark=true --scale-factor 1 --streams 4 --refresh-set 5 \
  --steps generate_maintenance,prepare_maintenance,maintenance_1,maintenance_2
```

`next_set` is omitted after a failed run. Earlier successful functions can remain
committed; reload or reconcile rather than replaying a failed set. A fresh benchmark
load resets the marker. Do not drop the marker while retaining maintained data.

The report includes `sq`, `scale_factor`, `t_ld`, `t_pt`, `t_tt`, and `t_dm` in
**decimal hours**, with `qphds_at_sf` calculated as:

```text
Q = Sq * 99
T_PT = T_Power * Sq
T_TT = T_Throughput1 + T_Throughput2
T_DM = T_Maintenance1 + T_Maintenance2
T_LD = 0.01 * Sq * T_Load
QphDS@SF = floor(SF * Q / (T_PT * T_TT * T_DM * T_LD)^(1/4))
```

`sequence_valid` is true only for a complete successful fresh-load sequence.
Filtering phases, continuing an existing dataset, query errors/timeouts,
maintenance failures, and cancellation withhold the score. A score is an execution
measurement, **not a certified TPC result**: `tpc_compliant` remains false. Fractional
scales are development measurements; pricing, audit, accessibility testing, and
reference-generator substitution compliance are not established. Cloud consumers
must require `sequence_valid` and a present score, and retain the scale factor when
comparing results.

## Run shapes and two-pass runs

```bash
./build/stroppy run tpcds --executor shared-iterations --iterations 1
./build/stroppy run tpcds --executor constant-vus --vus 4 --duration 10m

# Load first, then measure the existing data.
./build/stroppy run tpcds --scale-factor 1 --no-steps workload
./build/stroppy run tpcds --executor constant-vus --vus 4 --duration 10m \
  --steps workload
```

A normal run with no step filter performs setup and measurement together.
Environment variables and `-e` remain compatibility inputs; direct flags and
typed config are preferred.

The standalone query-stream generator remains available through
`make gen-tpcds-streams`.

## Object-store engines

When the default driver is `trino` or `impala`, the workload uses
`trino.sql`/`impala.sql` and expects tables to already exist. An ordinary query
run does not drop them; remove tables through the catalog or a `tpcds/s3` reset.
Load them first with the `tpcds/s3` workload, which writes typed Parquet through
the S3 driver and commits Iceberg snapshots:

S3 credentials are read from the AWS default chain (`AWS_ACCESS_KEY_ID`,
`AWS_SECRET_ACCESS_KEY`, or a profile), not from workload flags:

```bash
AWS_ACCESS_KEY_ID=stroppy AWS_SECRET_ACCESS_KEY=stroppy-local-only \
./build/stroppy run tpcds/s3 --catalog-uri http://localhost:8181 \
  --warehouse s3://warehouse --s3-endpoint http://localhost:19000 \
  --scale-factor 0.01

./build/stroppy run tpcds -d trino \
  -D url='http://trino@localhost:8080?catalog=iceberg&schema=tpcds' \
  --scale-factor 0.01 --steps workload
```

`--catalog-warehouse` selects the REST catalog warehouse identifier while
`--warehouse` remains the table data location. When `--catalog-warehouse` is
empty, the catalog receives `--warehouse`. `--catalog-credential`
(`client_id:client_secret`), `--catalog-scope`, and
`--catalog-oauth2-server-uri` enable OAuth2 client credentials; like other
typed inputs they also read `CATALOG_CREDENTIAL`, `CATALOG_SCOPE`, and
`CATALOG_OAUTH2_SERVER_URI` from the environment or the matching config keys.
The credential is masked as `<redacted>` in reports and resolved probe output.
With OAuth enabled, the catalog and token URLs must use HTTPS; plain HTTP is
accepted only for loopback hosts (`localhost`, `127.0.0.1`, `::1`) in local
tests. An Apache Polaris catalog, whose warehouse parameter is the catalog
name, uses:

```bash
AWS_ACCESS_KEY_ID=stroppy AWS_SECRET_ACCESS_KEY=stroppy-local-only \
./build/stroppy run tpcds/s3 \
  --catalog-uri https://polaris:8181/api/catalog \
  --catalog-warehouse quickstart_catalog \
  --catalog-credential 'root:secret' \
  --catalog-scope 'PRINCIPAL_ROLE:ALL' \
  --warehouse s3://warehouse/lakehouse \
  --s3-endpoint http://localhost:19000 --scale-factor 0.01
```

Trino needs the matching REST catalog settings in its catalog properties file:
`iceberg.rest-catalog.uri` set to the catalog API base
(`https://polaris:8181/api/catalog`), `iceberg.rest-catalog.security=OAUTH2`,
`iceberg.rest-catalog.warehouse`, `iceberg.rest-catalog.oauth2.credential`,
`iceberg.rest-catalog.oauth2.scope` (`PRINCIPAL_ROLE:ALL` for Polaris), and
`iceberg.rest-catalog.oauth2.server-uri` when the token endpoint is not
derived from the catalog URI. Impala uses the same catalog identifier and
client credentials through `iceberg.catalog.tpcds_rest.warehouse`,
`.credential`, and `.scope` in `hive-site.xml`; point
`iceberg.catalog.tpcds_rest.uri` at the catalog API base as well. Impala 4.5.3
bundles Iceberg 1.3.1, which derives the token endpoint from the catalog URI
and has no `oauth2-server-uri` property.

Impala 4.5.3 maps only `s3a://` paths to its S3 filesystem type; Iceberg
metadata written with `s3://` file paths fails planning with a
`NullPointerException` in `HdfsScanNode`. Load with an `s3a://` warehouse when
Impala reads the dataset:

```bash
AWS_ACCESS_KEY_ID=stroppy AWS_SECRET_ACCESS_KEY=stroppy-local-only \
./build/stroppy run tpcds/s3 --catalog-uri http://localhost:8181 \
  --warehouse s3a://warehouse --s3-endpoint http://localhost:19000 \
  --scale-factor 0.01
```

Polaris and Trino accept `s3a://` table paths. Lakekeeper v0.15.3 rejects them
by default; enable `allow_alternative_protocols` on the S3 storage profile
before loading `s3a://` tables. The local fixture catalog accepts both schemes.

Impala registers external Iceberg tables backed by the `tpcds_rest` catalog
configured in `hive-site.xml`. The built-in schema maps each table to
`tpcds.<table>` in that catalog. Both engines read committed snapshots, never
raw data directories, so orphan files from failed or ambiguous uploads remain
invisible. Files use attempt subdirectories; no flat-directory scan is needed.
Use `--steps create_schema,refresh_schema,workload` to register tables, or
`--steps refresh_schema,workload` to refresh existing snapshot-aware registrations.
Existing external Parquet registrations must be dropped and recreated explicitly;
`CREATE IF NOT EXISTS` does not change their storage type.
See `test/compose.s3-engines.yml` for a local RustFS/Trino/Impala stack.
Run `test/impala_conf/prepare.sh` first: it extracts the `hadoop-aws` and AWS
SDK v2 jars the Hive metastore image does not ship.

`--file-rows` controls rows per Parquet file (default 65536);
`--row-group-rows` sets the maximum rows per Parquet row group (default
1,000,000), capped by `--file-rows`. Buffered writing keeps one open row group
per active file in memory, so memory grows with `--load-workers` and
`--row-group-rows`. `--load-retries` retries a table from a fresh source after a
transient S3 insert error when reset is enabled; append loads with `--reset=false`
do not retry. `--reset`
defaults to true: for an existing matching dataset, reset drops catalog
registrations and purges captured files before loading replacements;
`--reset=false` reuses existing tables and may append duplicate data. A reset
captures the table's data prefix and validates the catalog, warehouse, namespace,
and endpoint first, then moves the catalog table aside before dropping it and
purging only the captured files. If the catalog has no table there, a non-empty
prefix is refused so a shared warehouse is never purged. A reset interrupted
after moving the table leaves a unique `__stroppy_reset_<table>_<token>`
registration; retry with the current binary so recovery lists the namespace and
reconciles that temporary name before downgrading or removing S3 data. Do not
run resets or recovery for the same table concurrently: a second reset can
restore the temporary registration to the public name or reset the replacement
created by the first, so concurrent operations can fail without purging captured
files or remove a replacement registration; stop it and retry. Reset requires
REST catalog table listing and rename operations in addition to load and drop;
catalogs or credentials that cannot list or rename tables now fail before moving
the table. Reset refuses an existing table whose schema does not match the
workload, preflights all target tables, moves every existing target aside before
dropping any, and verifies temporary registrations are listed; a rename refusal
aborts without purging earlier tables. Use a dedicated namespace per workload.
If a reset drops the catalog table but its purge then fails, remove the remaining
prefix with an S3 client before retrying: the next run cannot prove that the
prefix belongs to it. If rollback cannot restore a table after an inconclusive
drop probe, check whether its temporary or public registration survived: use
rename/retry recovery when the temporary registration exists, and re-register the
metadata from the error only when it is absent and the public table has not been
restored. Selecting `load_data`
without `create_tables` requires an explicit `--reset=false` to append to the
existing tables; otherwise the run is refused rather than silently duplicating
the generated set. A failed insert or append clears just that attempt's upload;
an ambiguous catalog commit leaves its files intact.

The fixture fronts RustFS with `s3proxy`, a transparent reverse proxy that
records request counts, bytes, status codes, and latency. The S3 API is at
`http://localhost:19000`; the proxy stats are at
`http://localhost:19001/stats` (`POST /reset` clears them). Stroppy, the Iceberg
catalog, Trino, and Impala all use the proxy.

A second, comparable local backend is SeaweedFS 3.93:
`test/compose.s3-seaweed.yml` uses `weed server` with signed S3 credentials
generated from `STROPPY_S3_ACCESS_KEY` and `STROPPY_S3_SECRET_KEY`, the same
proxy, and the same Trino catalog. It uses the same host ports, so run the two
stacks sequentially. Its catalog disables
the AWS SDK checksum trailers with `AWS_REQUEST_CHECKSUM_CALCULATION=when_required`;
SeaweedFS rejects the trailer-framed metadata uploads otherwise.

## Full benchmark on object-store engines

`--benchmark=true` runs the v4.0 sequence over tables preloaded by `tpcds/s3`:
power, throughput 1, maintenance 1, throughput 2, maintenance 2. Query engines
have no transactions, so each engine statement commits on its own and the
maintenance marker is refreshed after each set. Without `--load-report` the initial
load is unmeasured, so `sequence_valid` remains false and QphDS@SF is withheld.
For query-only comparisons with MPP, use `--query-benchmark` on both sides.

### Score a fresh load

Save the JSON report from a complete `tpcds/s3` load as a regular file (up to
32 MiB). Use a new namespace:
`--reset=false` avoids purging tables but **appends** if they already exist.

```bash
./build/stroppy run tpcds/s3 --namespace ds_fresh --scale-factor 1 \
  --s3-endpoint http://localhost:19000 --reset=false --report-file load.json
./build/stroppy run tpcds -d trino \
  -D url='http://trino@localhost:8080?catalog=iceberg&schema=ds_fresh' \
  --namespace ds_fresh --s3-endpoint http://localhost:19000 --scale-factor 1 \
  --benchmark=true --streams 4 --refresh-set 1 --load-report load.json
```

Use the same catalog, warehouse, namespace and scale for both commands. Pass
non-default catalog and storage settings again; the report supplies no credentials
or connection settings. On `tpcds`, catalog and S3 load settings require
`--load-report`; they do not redirect an unscored run. Stroppy checks the schema,
all 24 table UUIDs and current snapshots against REST, and the engine's view of
the data. Scored runs use embedded SQL, ignoring same-named local files in the
working directory and `~/.stroppy`. Use the original,
unmodified report. Older reports without fresh-load timing, appends, changed
snapshots, partial schedules and later refresh sets are rejected. Keep other
writers off the tables throughout the benchmark.

`T_Load` includes `tpcds/s3` wall time for `create_tables` and `load_data`
(`load_seconds`, carried into the benchmark as `s3_load_seconds`), plus
`prepare_maintenance` and either Trino `analyze` or Impala `provision_iceberg`.
It excludes the separate verification steps and idle time between commands.
Do not run `ANALYZE` separately: Stroppy runs it on all Trino tables before power.
Trino maintenance changes the source, so the same report cannot be replayed.

For Impala, load a separate fresh namespace with `--warehouse s3a://warehouse`.
Use `-d impala` and select a dedicated **empty** database in the URL, for example
`-D url='impala://localhost:21050/ds_run_1?auth=NOSASL'`. Create it first at a
new storage location. The `tpcds_rest` alias must point at the loader's catalog.
Maintenance uses `--s3-region` and `--s3-endpoint` for staging and cleanup;
`STROPPY_S3_ENDPOINT` is the fallback when no endpoint flag is set.
Stroppy refuses `default` or a nonempty database, registers the source tables,
and copies the verified snapshots into managed Iceberg v2 tables. The registrations
and copies remain in that database, including any partial setup after a failure.
Use a new empty database for another scored run. For maintenance continuation,
omit `--load-report` and use the existing copies and `next_set` as described below.

### Phase timings without a load report

Trino runs maintenance directly on the Iceberg v2 tables in the REST catalog.
Staging tables get unique names inside the `tpcds` namespace and are dropped
after each maintenance function; the insert targets use the catalog schema unchanged:

```bash
./build/stroppy run tpcds -d trino \
  -D url='http://trino@localhost:8080?catalog=iceberg&schema=tpcds' \
  --benchmark=true --streams 4 --scale-factor 1 --refresh-set 1
```

Impala uses separate managed Iceberg v2 targets in the `tpcds_iceberg` Hive database
so maintenance does not modify the REST-catalog source dataset. The workload copies
committed source snapshots with `provision_iceberg`; maintenance runs on those
copies. Managed targets use `DECIMAL(38,2)`, and decimal expressions are explicitly
cast before insertion; source registrations retain the REST-catalog schema.

Impala maintenance stages each refresh set as pipe-delimited external text
tables over the object store, then inserts into the managed target. This avoids
the Impala 4.5 INSERT VALUES memory leak that blacklists the backend on SF10.
The upload uses the AWS credential environment; on the local fixture also set
`STROPPY_S3_ENDPOINT=http://localhost:19000` (the S3 proxy).
`STROPPY_S3_STAGING_ROOT` selects the bucket prefix; it defaults to
`s3://warehouse/stroppy-tpcds-staging`.

The session URL must select `tpcds_iceberg`, because the SQL assets use
unqualified table names. The driver connects before the provisioning step, so
create the database once first (on a fresh stack):

```bash
./build/stroppy run execute_sql -d impala \
  -D url='impala://localhost:21050/default?auth=NOSASL' \
  --sql-body "--= p
CREATE DATABASE IF NOT EXISTS tpcds_iceberg LOCATION 's3a://warehouse/impala'" \
  --executor shared-iterations --iterations 1

./build/stroppy run tpcds -d impala \
  -D url='impala://localhost:21050/tpcds_iceberg?auth=NOSASL' \
  --benchmark=true --streams 4 --scale-factor 1 --refresh-set 1
```

`create_schema` and `refresh_schema` run before provisioning. The driver waits for
terminal HS2 statement status; uncertain writes are never automatically replayed.
The workload retries catalog refreshes. The `provision_iceberg` step drops the
marker and rebuilds the managed tables, so a fresh Impala benchmark requires set 1.
A Trino marker is reset only when `tpcds/s3` resets its dataset. Selecting set 1 on
existing maintained tables does not clear replay protection.

To continue an already maintained dataset, skip provisioning and pass the report's
`next_set` as `--refresh-set`; select only the maintenance steps. Refresh claims
use an owner token and conditional update. A failed or ambiguous set leaves the
marker blocked. Reports retain confirmed committed rows and flag unknown commit
outcomes. Staging cleanup uses a bounded detached context and removes only this
run's exact objects after its external tables are dropped.

## Read-only query benchmark

`--query-benchmark` measures query latency and rate against preloaded tables
without dropping, creating, or loading anything. It registers `validate_answers`
(SF=1 only), `query_warmup` when `--query-warmup` is set, `query_power` on
stream 0, and `query_throughput` on streams 1..N. `--streams` defaults to 4 in
this mode; `--query-repetitions` repeats each stream, and `--cache-state cold|warm`
records the engine cache state in the report. `--dataset-id` links the numbers to
a manifest produced by `tpcds/s3`. The report contains per-query median/p95/max
latency and phase statement rates, not a TPC-DS score.

```bash
./build/stroppy run tpcds -d trino \
  -D url='http://trino@localhost:8080?catalog=iceberg&schema=tpcds' \
  --query-benchmark=true --streams 4 --query-repetitions 2 --cache-state warm \
  --dataset-id sf1 --s3-metrics-url http://localhost:19001/stats \
  --report-file /tmp/trino-query.json

# Skip the SF=1 answer validation when only timings are wanted.
./build/stroppy run tpcds -d impala \
  -D url='impala://localhost:21050?auth=NOSASL' \
  --query-benchmark=true --query-warmup=true --steps query_warmup,query_power,query_throughput \
  --streams 4 --cache-state warm --report-file /tmp/impala-query.json
```

Compare saved reports without touching any database:

```bash
go run ./test/verify/tpcds_perf \
  -report pg=/tmp/pg-query.json -report trino=/tmp/trino-query.json \
  -report impala=/tmp/impala-query.json
```

Add `-per-query` for median/p95 latency per statement and `-format markdown`
for a table suitable for reports. The same reports carry the S3 proxy counters
when the fixture proxy is used.
