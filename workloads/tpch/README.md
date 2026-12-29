# TPC-H workload

`tpch/tx` loads all eight TPC-H tables and executes q1–q22. PostgreSQL,
MySQL, Picodata, YDB, Trino and Impala each have a dialect SQL file. Data comes
from the canonical dbgen implementation through the `workloads/tpch/tpchgen`
batch adapter; `o_totalprice` is computed during generation.

## Run it

```bash
./build/stroppy run tpch/tx -d pg \
  -D url=postgres://postgres:postgres@localhost:5432/stroppy \
  --scale-factor 0.01

./build/stroppy run tpch/tx -d mysql \
  -D 'url=root:pass@tcp(127.0.0.1:3306)/stroppy' \
  --scale-factor 0.01

# Greenplum, Greengage, WarehousePG and Cloudberry use the pg driver and their own schema.
./build/stroppy run tpch/tx -d pg --sql-dialect gp \
  -D url=postgres://gpadmin@localhost:5432/stroppy --scale-factor 1
```

Typed workload parameters are listed by `stroppy run tpch/tx --help`:

- `--scale-factor` accepts any positive value; SF=1 enables reference-answer
  comparison on PostgreSQL.
- `--load-workers` sets the workers used to load each table.
- `--pg-unlogged` uses PostgreSQL unlogged tables during the load.
- `--ydb-store-mode` selects `column` (default) or `row` tables on YDB.
- `--sql-file` overrides the dialect SQL file.
- `--sql-dialect` selects a built-in dialect: `pg` or `gp`; empty picks by driver.
  `pg` and `gp` need the pg driver. `gp` is for Greenplum-family MPP servers
  (Greenplum 6 and 7, Greengage, WarehousePG, Cloudberry) and cannot be combined
  with `--sql-file` or `--pg-unlogged`.

## Greenplum family

`--sql-dialect gp` runs the pg queries on `schema.gp.sql`, which differs from the
pg schema in physical design only. `lineitem` and `orders` are hash-distributed on
the order key and `partsupp` on the part key, so those joins stay on one segment;
`customer`, `part` and `supplier` are hashed on their key; `nation` and `region`
are `DISTRIBUTED REPLICATED`. `partsupp`, `part` and `customer` are
append-optimized, column-oriented, zstd level 1. `lineitem` and `orders` are heap
tables, because RF2 deletes from them in serializable transactions, where
Greenplum-family engines reject DELETE on append-optimized tables; `supplier` is
also heap. `lineitem`, `orders` and `supplier` declare `appendoptimized=false`, so
server storage defaults cannot turn them append-optimized. There are no
constraints or indexes, as in the pivotalguru/TPC-H Greenplum kit, whose
distribution keys these follow. SF=1 answer comparison applies as on PostgreSQL.

RF2 validates and deletes the entire refresh set in one serializable transaction.
It filters the order-key range by DBGEN's sparse sequence to preserve new RF1
orders and avoid rescanning both tables for every 100 old orders. RF1 still
inserts in batches.

The server is checked before the first step: a Greenplum-family server without
`--sql-dialect gp`, or `gp` against plain PostgreSQL, stops the run before any
statement changes the database. A run with `--sql-file` skips this check, because
that file replaces the schema and the queries and its author owns what it runs.

## Object-store engines (Trino and Impala)

`tpch/s3` loads the eight TPC-H tables as Iceberg v2 tables on S3. It shares the
catalog and S3 flags of `tpcds/s3`: `--catalog-uri`, `--catalog-warehouse`,
`--catalog-credential`, `--catalog-scope`, `--catalog-oauth2-server-uri`,
`--warehouse`, `--namespace`, `--s3-endpoint`, `--s3-region`, `--scale-factor`,
`--load-workers`, `--file-rows`, `--row-group-rows`, `--load-retries`, and
`--reset`. S3 credentials come from the AWS default chain (`AWS_ACCESS_KEY_ID`,
`AWS_SECRET_ACCESS_KEY`, or a profile), not from workload flags. `--file-rows`
sets rows per Parquet file (default 65536), and `--row-group-rows` sets the
maximum rows per row group (default 1,000,000), capped by `--file-rows`;
buffered writing keeps one open row group per active file in memory.
`--load-retries` retries a table load from a fresh source after a transient S3
insert error when reset is enabled; append loads with `--reset=false` do not
retry. `--reset` defaults to true: for an existing matching dataset, reset drops
catalog registrations and purges captured files before loading replacements.
`--reset=false` reuses existing tables and may append duplicate data.

```bash
AWS_ACCESS_KEY_ID=stroppy AWS_SECRET_ACCESS_KEY=stroppy-local-only \
./build/stroppy run tpch/s3 --catalog-uri http://localhost:8181 \
  --warehouse s3://warehouse --s3-endpoint http://localhost:19000 \
  --scale-factor 0.01

./build/stroppy run tpch/tx -d trino \
  -D url='http://trino@localhost:8080?catalog=iceberg&schema=tpch' \
  --scale-factor 0.01 --mode power-query-only --query-seed 19620718
```

For Impala, load with an `s3a://` warehouse and select the Hive database that
holds the external registrations (create it once if needed):

```bash
AWS_ACCESS_KEY_ID=stroppy AWS_SECRET_ACCESS_KEY=stroppy-local-only \
./build/stroppy run tpch/s3 --catalog-uri http://localhost:8181 \
  --warehouse s3a://warehouse --s3-endpoint http://localhost:19000 \
  --scale-factor 0.01

./build/stroppy run tpch/tx -d impala \
  -D url='impala://localhost:21050/tpch?auth=NOSASL' \
  --scale-factor 0.01 --mode power-query-only --query-seed 19620718
```

Trino needs the matching Iceberg REST catalog settings in its catalog properties
file (see the `tpcds/s3` documentation for OAuth2/Polaris examples). Impala
registers external Iceberg tables through the REST catalog configured as
`tpch_rest` in `hive-site.xml`; `schema.impala.sql` maps each table to
`tpch.<table>` in that catalog. Because the built-in schema hardcodes both the
catalog and namespace, load with `tpch/s3 --namespace tpch` (the default) for
built-in Impala queries; another namespace requires a `--sql-file` override whose
`create_schema` maps the tables to that namespace. Impala 4.5.3 maps only
`s3a://` paths to its S3
filesystem, so load with an `s3a://` warehouse when Impala reads the dataset.
The local fixture (`test/impala_conf/hive-site.xml`) defines both `tpcds_rest`
and `tpch_rest` against the same REST catalog. Existing deployments whose
`hive-site.xml` predates `tpch_rest` must either add that catalog (copy the
`tpcds_rest` properties with the new name) or pass a `--sql-file` override
containing all 22 query bodies and a schema that uses the catalog identifier
they configured (copy `impala.sql`, add the `create_schema` section from
`schema.impala.sql`, and change the catalog identifier; `schema.impala.sql`
alone is not a valid override). Before running queries with an override, verify
every existing table registration references the intended catalog and tables
(for example with `SHOW CREATE TABLE`), because the override replaces the
built-in schema validation. The shared stroppy-vm
fixture only defines `tpcds_rest`, so Impala verification there used a
`--sql-file` override mapping the built-in schema to `tpcds_rest`; the built-in
`tpch_rest` path was not exercised on that VM.

For legacy and query-only runs on `trino` or `impala`, `tpch/tx` expects
the tables to already exist. It does not run `drop_schema`, `load_data`, `create_indexes`, or `analyze`;
Impala runs `create_schema` and `refresh_schema` to register or refresh the
external Iceberg tables. On Impala in legacy mode, use
`--steps create_schema,refresh_schema,workload` to register tables, or
`--steps refresh_schema,workload` to refresh existing snapshot-aware
registrations. Trino tables live in the Iceberg catalog, so Trino declares no
schema step and needs no setup steps. Named query-only modes include setup
automatically; selecting their nodes by hand uses mode-prefixed names such as
`power-query-only/prepare_streams` and
`power-query-only/run_1/power_queries`. On Impala, also include the unprefixed
`create_schema,refresh_schema` steps when selecting nodes by hand so external
Iceberg tables are registered or refreshed.

Query-only engines support `--mode power-query-only` and
`--mode throughput-query-only`, plus legacy query runs and generated streams.
The named query-only modes require an explicit `--query-seed` because no load or
analyze step supplies one; legacy query runs without stream flags use pinned
§2.4 substitutions, while generated streams use the default or explicit seed.
Query parameters are rendered as literal SQL
for both engines (Impala rejects bound parameters). `qualification` still requires
PostgreSQL. For Iceberg refreshes use named modes, not legacy `--refresh-functions`.

### Iceberg refresh benchmarks

`power`, `throughput`, and `full` load a fresh dataset and run RF1 and RF2.
The commands below assume S3 credentials in the environment and separate,
dedicated namespaces. Only `full` runs the two complete schedules for QphH@Size.
Iceberg customer keys are 32-bit, so the largest standard scale is SF=10,000.
Refresh modes require every setup and phase step, including both RF1 and RF2.

```bash
./build/stroppy run tpch/tx -d trino \
  -D url='http://trino@localhost:8080?catalog=iceberg&schema=tpch_trino' \
  --mode full --namespace tpch_trino --s3-endpoint http://localhost:19000

./build/stroppy run tpch/tx -d impala \
  -D url='impala://localhost:21050/default?auth=NOSASL' \
  --mode full --namespace tpch_impala --s3-endpoint http://localhost:19000
```

Combined loading uses the `tpch/s3` settings above, but **refuses existing
tables by default**. Pass `--iceberg-reset=true` only to replace and purge the dataset.
Trino writes directly to the loaded Iceberg v2 tables. Its connection schema
must equal `--namespace`. Trino refresh sessions disable HTTP retries to
prevent replay after an ambiguous write. Impala defaults to `s3a://warehouse` and uses
`--impala-catalog tpch_rest`. It creates a private database with managed copies,
runs both queries and refreshes there, then removes the copies. Allow database
and table creation and removal. Managed sessions set `SYNC_DDL=1` for catalog
visibility across coordinators. If a database or table creation reply is lost, check
the database and location named in the error after the operation settles.
Refresh modes require the built-in SQL.

Before replacing existing data, Stroppy checks every target through the SQL
engine. Trino must see the REST catalog's current metadata files. Impala must
resolve the same table locations and current snapshot IDs through its
configured alias. If an existing Impala source has no snapshot, or an earlier
reset left temporary registrations, recover with `tpch/s3` first.

To load separately, save a successful fresh `tpch/s3` JSON report and supply
it with the same catalog, warehouse, namespace and scale. For example:

```bash
./build/stroppy run tpch/s3 --namespace tpch_separate --s3-endpoint http://localhost:19000 \
  --report-file load.json
./build/stroppy run tpch/tx -d trino \
  -D url='http://trino@localhost:8080?catalog=iceberg&schema=tpch_separate' \
  --namespace tpch_separate --s3-endpoint http://localhost:19000 --mode full --load-report load.json
```

By default Stroppy checks the table schemas, UUIDs, current snapshots and row
counts against the load. `--skip-load-verification=true` explicitly trusts the
report instead of checking snapshot freshness and row counts. Catalog URL,
`--catalog-warehouse`, warehouse location, namespace, schema and scale must
still match. Identity checks need only read access to REST. The live table
UUIDs must match the report. Impala must resolve the REST locations and
current snapshots before copying them. Trino must see the same current
metadata files as REST. These checks cannot distinguish two catalogs
that register the same UUIDs and metadata files. In that case, confirm the
Trino connection selects the intended catalog before running refreshes.

Both paths require the fresh load timestamp and table identities.
A load with `--reset=false` qualifies if all eight tables started without
snapshots; append loads and older reports without these fields cannot
establish the seed. `tpch.benchmark.load_verification`
records `combined`, `verified_report`, or `skipped` after successful setup.

Leave other writers idle. `non_atomic_refresh: true` means queries can see
partial changes between commits. A failed refresh withholds the score. Reload
or reconcile before another run. Iceberg modes always start at set 1 and never
report `next_set`. Do not replay a report against a refreshed Trino dataset.

### Iceberg reset recovery

`tpch/s3` reset uses the shared TPC-DS table-reset
procedure; if a reset is interrupted after moving a table to its unique
`__stroppy_reset_<table>_<token>` registration, retry with the current binary so
recovery reconciles it before downgrading or removing S3 data. Do not run resets
or recovery for the same table concurrently: a second reset can restore the
temporary registration to the public name or reset the replacement created by the
first, so concurrent operations can fail without purging captured files or remove
a replacement registration. Reset requires REST catalog table listing and rename
operations in addition to load and drop; catalogs or credentials that cannot list
or rename tables fail before moving the table. Reset refuses an existing table
whose schema does not match the workload, preflights all target tables, moves
every existing target aside before dropping any, and verifies temporary
registrations are listed; a rename refusal aborts without purging earlier
tables. If rollback cannot restore a table after an inconclusive drop probe,
check whether its temporary or public registration survived: use rename/retry
recovery when the temporary registration exists, and re-register the metadata
from the error only when it is absent and the public table has not been restored.
Use a dedicated namespace per workload.

## Setup and execution

For load-capable drivers, setup runs these gatable steps in order:

1. `drop_schema`
2. `create_schema` (or `create_schema_column` for YDB column storage)
3. `set_unlogged` when requested on PostgreSQL
4. `load_data`, which streams `region`, `nation`, `part`, `supplier`,
   `partsupp`, `customer`, `orders`, and `lineitem` through
   `Bench.Insert` and `driver.InsertRequest`
5. `create_indexes`
6. `set_logged` when unlogged loading was enabled
7. `analyze`
8. `validate_answers`, a diagnostic SF=1 comparison on PostgreSQL

Each `workload` iteration executes q1–q22 in order with the TPC-H §2.4
parameter values, drains each result set, and records per-query duration,
run, and error metrics. Picodata, YDB, Trino and Impala date bounds are
precomputed in Go; Trino and Impala queries render those bounds and other
parameters as literal SQL.

## Picodata query limits

Picodata's opcode and intermediate-row caps can stop analytical queries before
completion. These are server execution failures, not unused-argument warnings.
Use workload-local limits without changing cluster-wide settings:

```bash
./build/stroppy run tpch/tx -d pico \
  -D url=postgres://admin:password@localhost:1331/admin \
  --scale-factor 0.01 \
  --pico-motion-row-max 10000000 --pico-vdbe-opcode-max 10000000000
```

Both flags default to 0, which leaves the server's setting unchanged. Positive
values become SQL `OPTION` clauses on each measured query in legacy, named
performance, and generated stream modes, including SQL file overrides. Existing
clauses are merged: explicit flags replace matching limits and preserve other
options. They do not affect setup, refresh writes, or other clients. Other drivers
reject nonzero values. The example limits cover the SF=0.01 smoke test, not every
scale or cluster: choose finite limits appropriate for available memory and query
cost. `--query-timeout` bounds statement time independently.

## Query streams

`--streams S` executes streams 1 through S concurrently, each running all 22 queries
exactly once on its own retained database session. `--query-stream K` selects one
stream instead; explicit stream 0 uses the Appendix A power ordering. All 41
prescribed orderings wrap by stream ID, without wrapping the stream's seed.
If a query-only stream loses its session, that query remains failed and is not
retried; later queries use a replacement session. Failure to open the replacement
stops the stream without counting the remaining queries as failed. Refresh-enabled
phases still stop on any query error.

```bash
./build/stroppy run tpch/tx -d pg --scale-factor 0.01 --streams 4
./build/stroppy run tpch/tx -d pg --scale-factor 0.01 \
  --query-stream 0 --query-seed 19620718
```

The base seed defaults to 19620718; stream s uses base+s. Parameters follow QGEN's
per-query RNG and the specification's performance substitution domains. Stream ID,
effective seed, query order, and parameters are included in the `tpch.streams`
report. A pinned QGEN 2.17.3 oracle regression covers all 22 parameter sets.
Generated streams support PostgreSQL (including `--sql-dialect gp`), CockroachDB,
YugabyteDB, MySQL, TiDB, YDB, Picodata, Trino, and Impala. Noop lacks
retained-session support and rejects generated streams before setup; its
existing qualification path is unchanged.

Explicit `--streams`, `--query-stream`, or `--query-seed` selects generated mode.
Its run defaults are S VUs and S total iterations; conflicting values or
`--executor constant-vus` are rejected. Each worker owns exactly one stream rather
than drawing from a shared iteration budget. The driver pool must support at least
S dedicated sessions. A standalone `--query-stream` uses one worker.

Reports and summaries expose raw queries/hour over the interval from the first
query submission to the final result, excluding connection initialization. The rate
is omitted for incomplete or failed streams. Existing per-query metrics retain their
names. Without `--refresh-functions=true`, the result is explicitly **query-only**,
not TPC-H Throughput@Size or QphH@Size. Full power/throughput sequencing, official
seed selection, repeated-run data evolution, and canonical scoring remain outside
this mode.

Without stream options, numeric q1–q22 order and qualification substitutions remain
unchanged. `validate_answers` applies only to that qualification mode; generated
streams do not compare randomized results with the qualification answer set.

## Named execution modes

`--mode legacy` is the default and preserves the stream and refresh flags below.
The explicit graph modes are:

- `qualification`: load and compare the unmodified SF=1 PostgreSQL data with the reference answers.
- `power`: RF1, power-order query stream 0, then RF2; both refreshes retain one connection.
- `power-query-only`: diagnostic stream 0 without refreshes.
- `throughput`: S query sessions and one refresh session executing S serial RF1/RF2 pairs, joined together.
- `throughput-query-only`: diagnostic query streams without refreshes.
- `full`: fresh load followed by two power/throughput runs on the evolving database.

For Trino and Impala see [Iceberg refresh benchmarks](#iceberg-refresh-benchmarks).

```bash
# Complete two-run schedule; SF=1 defaults to two throughput streams.
./build/stroppy run tpch/tx -d pg --mode full --scale-factor 1 --load-workers 4

# Diagnostic power phase on existing unmodified data.
./build/stroppy run tpch/tx -d pg --mode power --scale-factor 0.01 \
  --query-seed 19620718 --refresh-set 1 --steps power
```

Named modes reject conflicting `--refresh-functions` and `--query-stream` inputs.
Their worker counts and one-pass policies belong to the graph; run-policy overrides
cannot change the schedule. Outside Iceberg refresh modes, existing-data subsets
require explicit `--query-seed` and, when writing refreshes, `--refresh-set`.
Use `tpch.benchmark.next_set` only after a complete phase; failed or ambiguous
writes require reload or reconciliation.
Full mode rejects filters that remove required setup or phase work before any action.
Qualification is separate from performance modes and must run before refresh mutation.

YDB and Picodata support the performance modes with retained query sessions. YDB
runs RF1/RF2 writes in serializable transactions and chunks RF1 inserts to stay
within YDB's query-text limit. Picodata accepts `BEGIN`/`COMMIT`
over pgproto but does not undo writes on `ROLLBACK` (verified on 26.2.1 and master
27.1.0), so Picodata executes RF1/RF2 statements non-atomically without a
transaction. A failed Picodata refresh can leave partial rows, and queries running
concurrently with refresh can observe intermediate state; reload or reconcile after
a failure. Reports mark this tradeoff with `non_atomic_refresh: true` for named
modes and `non_atomic: true` for `tpch.refresh`; the formula score remains
diagnostic. Picodata retained sessions use a lazy pool to the configured endpoint;
the SDK does not expose discovered-instance connections, so sessions do not use
discovered-instance balancing and their pool budget is separate from the main pool.

Full mode derives seed0 from load completion (`mmddhhmmss`), uses seed0+s per stream,
and repeats the same seeds in both runs. Minimum stream counts follow the specification:
SF 1/10/30/100/300/1000/3000/10000/30000/100000 need 2/3/4/5/6/7/8/9/10/11 streams.
At least S+1 pool connections are required. Refresh sets advance through power and
throughput, then continue into the second run; execution supports sets 1..999.

The `tpch.benchmark` report preserves stream ID/seed, rounded query and refresh
intervals, committed refresh counts, phase windows, validity reasons, and a sample
of query output. Each query carries its full `row_count` but retains at most 10
returned rows by default; `rows_truncated` marks a larger result set. Use
`--report-rows full` to retain every returned row; the report then grows with the
data. Qualification compares answers in memory and does not retain query rows in
its report. Authored SQL results can contain authored data; review reports before
sharing them. Power uses the geometric mean of 22 query and two refresh intervals,
throughput uses `S*22*3600*SF/Ts`, and the composite is their geometric mean.
Ts rounds up to 0.01 seconds; QI/RI round to the nearest 0.01 seconds with a 0.01-second
minimum. Scores round to 0.1; the lower unrounded composite selects the reported run.
Scores are withheld for incomplete, failed, skipped, simulated, nonstandard-scale,
authored-SQL, unlogged, and subset executions. These are unaudited execution/formula
results, not certified TPC-H disclosures or price/performance results.

`probe tpch/tx --resolved -d pg --mode full` exposes the resolved graph and mode availability. Saved
reports contain the `stroppy.execution_graphs` contribution with joined node outcomes.

## Optional refresh functions

`--refresh-functions=true` enables DBGEN RF1 inserts and RF2 deletes. Flag off
preserves every existing execution path. RF mode selects generated query streams
and accepts the same one-pass stream policy, not a fixed-duration executor.

- One query stream (default, or `--query-stream 0`): one RF1 completes, stream 0
  runs all 22 queries, then RF2 completes. Other explicit single stream IDs are rejected.
- `--streams S` with S greater than 1: S query workers run concurrently with one
  extra refresh worker executing S serial RF1/RF2 pairs. Each pair completes before
  the next begins. The extra worker is not another query stream.

The pool must have at least S+1 connections, including two for power mode. All
workers are joined before the workload completes; refresh writes cannot outlive
the report. SQL errors, cancellation, or an ambiguous commit stop the phase. On
transactional drivers, each transaction inserts an order batch and its lineitems
together, or deletes matching lineitems and old orders together. Picodata runs
the same statements non-atomically (see the named modes note above). No automatic
write retries are performed.

`--refresh-set` selects the first executable update set (1..999); every pair in a
throughput phase must fit this range. A fresh load requires set 1. Later sparse-key
cycles are not supported by execution: C DBGEN's set 1000 delete keys do not match
the database produced by the preceding pairs. The generator retains the reference
output, but execution rejects that boundary before writes.
When reusing data without `load_data`, the set must be explicit: use the successful
prior `tpch.refresh` report's `next_set`, or 1 only for unmodified data. Failed,
incomplete, or exhausted phases omit `next_set`; some batches may already be
committed, so reload or inspect/reconcile the database rather than blindly replaying
a set. This flag does not automatically persist or discover dataset history.

```bash
# Fresh data, RF1, one power-order query stream, RF2.
./build/stroppy run tpch/tx -d pg --scale-factor 0.01 --refresh-functions=true

# Continue that database: 2 query streams plus 2 serial refresh pairs, sets 2 and 3.
./build/stroppy run tpch/tx -d pg --scale-factor 0.01 --refresh-functions=true \
  --streams 2 --refresh-set 2 --steps workload
```

RF mode supports retained-session drivers used by generated streams: PostgreSQL
(including the GP dialect), CockroachDB, YugabyteDB, MySQL, TiDB, and YDB run
refresh writes in transactions. Picodata uses retained sessions but executes RF1/RF2
non-atomically because its server does not roll back writes; see the named modes
note above. Noop, Trino, and Impala are rejected. `--pg-unlogged` applies only to
PostgreSQL; RF mode rejects it on PostgreSQL, GP dialect selection rejects it,
durable load recovery rejects it, and other drivers ignore it. SQL overrides must
preserve the canonical writable `orders`/`lineitem` schema and all 22 query bodies.
Run qualification validation separately on an unmodified database, not after RFs.

At integral specification scales, RF1 inserts 1500 times SF orders with their
DBGEN lineitems; RF2 removes the prescribed old keys, not the newly inserted rows.
Fractional scales use DBGEN's rounded update cardinality (10 orders at SF=0.01)
and are diagnostic. Sets and sparse keys match the C DBGEN update stream.

`tpch.refresh` reports attempted functions, committed row counts, elapsed time,
completion, safe next set, and `non_atomic` when writes cannot be rolled back.
`tpch_rf1_*` / `tpch_rf2_*` expose duration in
milliseconds plus runs/errors/elapsed-total counters. Query/refresh reporting
spans the earliest activity through the latest query result or refresh commit,
including waits and refresh-side generation/formatting; it is not a certified Ts.
Raw queries/hour is omitted for failed or incomplete phases. This legacy RF mode
claims no Power@Size, Throughput@Size, or QphH@Size. Use the named `full` mode above
for the complete two-run schedule and eligibility-gated formula report.

## Run shapes and two-pass runs

Use typed run flags directly:

```bash
# One qualification-parameter query pass.
./build/stroppy run tpch/tx --executor shared-iterations --iterations 1

# Fixed-duration stress run with qualification parameters.
./build/stroppy run tpch/tx --executor constant-vus --vus 8 --duration 10m

# Load first, then measure the existing data.
./build/stroppy run tpch/tx --scale-factor 1 --no-steps workload
./build/stroppy run tpch/tx --executor constant-vus --vus 8 --duration 10m \
  --steps workload
```

A normal run with no step filter performs setup and measurement together.
Environment variables and `-e` remain compatibility inputs; direct flags and
typed config are preferred.

## Reference data and tests

`distributions.json` contains dbgen distributions and `answers_sf1.json`
contains the SF=1 reference results. Regenerate them from upstream inputs with:

```bash
make gen-tpch-json
```

The baseline integration test loads SF=0.01 on PostgreSQL and runs all 22
queries:

```bash
make tmpfs-up
make build
go test -tags=integration -count=1 -run TestTpchWorkloadEndToEnd ./test/integration
make tmpfs-down
```
