# Changelog

User-facing changes in plain English, for the docs site changelog page.
This is **not** the git log — write one-liners a stroppy *user* understands,
not commit-speak. Format follows [Keep a Changelog](https://keepachangelog.com).

Newest on top. Everything under `## [Unreleased]` is not yet released.
Group lines under `Added` / `Changed` / `Fixed` / `Removed`. Append a PR link
`([#NN](https://github.com/stroppy-io/stroppy/pull/NN))` when the change had one.

## [Unreleased]

### Fixed

- Generated TPC-DS queries now run on YDB 26.3 row and column tables without failing on aggregate ordering, grouping or common table expressions. ([#348](https://github.com/stroppy-io/stroppy/pull/348))

## [6.9.0] - 2026-12-29

### Added

- TPC-DS on Trino and Impala now reports QphDS for complete benchmarks when `--load-report` verifies a fresh `tpcds/s3` load. ([#343](https://github.com/stroppy-io/stroppy/pull/343))
- Workload authors can use `d.Param.Discovering()` to show conditional flags in help without accepting them when the feature is off. ([#343](https://github.com/stroppy-io/stroppy/pull/343))
- TPC-H on Trino and Impala now runs non-atomic refreshes and reports QphH for complete `full` runs. Load Iceberg tables in the same command or verify a separate `tpch/s3` load with `--load-report`. ([#338](https://github.com/stroppy-io/stroppy/pull/338))
- `tpcds -d ydb --benchmark=true` now runs both maintenance tests on column and row tables and reports QphDS after a complete fresh run. Refreshes are non-atomic. ([#337](https://github.com/stroppy-io/stroppy/pull/337))

### Fixed

- TPC-H on Greenplum-family databases no longer scans `orders` and `lineitem` for every 100 orders deleted by RF2. ([#341](https://github.com/stroppy-io/stroppy/pull/341))
- `tpcc/procs` on CockroachDB no longer fails with `XXUUU` when a new order draws stock from another warehouse. ([#334](https://github.com/stroppy-io/stroppy/pull/334))
- TPC-DS catalog refresh orders now reference loaded call centers, so refreshed sales retain their call-center and tax data. ([#336](https://github.com/stroppy-io/stroppy/pull/336))

## [6.8.0] - 2026-12-25

### Added

- `tpch/s3` loads all eight TPC-H tables as Iceberg v2 tables on S3 with the same catalog and S3 flags as `tpcds/s3`. ([#326](https://github.com/stroppy-io/stroppy/pull/326))
- `tpcds/s3` and `tpch/s3` accept `--row-group-rows` to set Parquet row-group size (default 1,000,000 rows, capped by `--file-rows`); buffered writing keeps one open row group per active file in memory. ([#330](https://github.com/stroppy-io/stroppy/pull/330))
- TPC-H query-only modes run on Trino and Impala over Iceberg tables, with engine-specific query assets; RF1/RF2 refresh functions and `full` mode remain unavailable on those engines. ([#326](https://github.com/stroppy-io/stroppy/pull/326))
- The `trino` driver supports retained query sessions for TPC-H query streams and marks dead connections invalidated so streams reopen them. ([#326](https://github.com/stroppy-io/stroppy/pull/326))
- TPC-DS generated query streams and read-only `--query-benchmark` now run on YDB, rendering YQL for YDB cross joins, date-string comparisons, builtins, and CTE column aliases. Full `--benchmark=true` maintenance on YDB remains unavailable. ([#329](https://github.com/stroppy-io/stroppy/pull/329))
- TPC-H generated streams, power/throughput modes, and RF1/RF2 refresh functions now run on YDB and Picodata with retained sessions; YDB refresh writes use serializable transactions, while Picodata reports `non_atomic_refresh`/`non_atomic` because its server accepts `BEGIN`/`COMMIT` but does not roll back writes. ([#327](https://github.com/stroppy-io/stroppy/pull/327))
- YDB and Picodata drivers now provide dedicated retained sessions for query streams and refresh workers. ([#327](https://github.com/stroppy-io/stroppy/pull/327))
- TPC-C and TPC-H accept `--load-recovery=false` to skip durable load metadata checks and the load activation fence, so ordinary loads and traffic can run on servers that do not keep metadata rows such as pg-noop; the flag cannot be combined with `--load-id` or `--resume-load`. ([#325](https://github.com/stroppy-io/stroppy/pull/325))

### Fixed

- `tpcds/s3` and `tpch/s3` respect the configured row-group size instead of starting a new Parquet row group for every 4,096-row batch. ([#330](https://github.com/stroppy-io/stroppy/pull/330))
- Retried and reset `tpcds/s3` and `tpch/s3` loads delete only failed-attempt or pre-reset files, and reset drops only the verified old table instance under a unique temporary registration, so a pending drop cannot remove a successor's distinct registration; concurrent resets remain unsupported. ([#326](https://github.com/stroppy-io/stroppy/pull/326))
- `tpcds/s3` and `tpch/s3` reset refuses existing tables whose schema does not match the workload, validates all targets, and moves every existing target aside before dropping any, so a rename refusal aborts without purging earlier tables. ([#326](https://github.com/stroppy-io/stroppy/pull/326))
- `tpcds/s3` and `tpch/s3` reset recovers temporary registrations from interrupted runs, including older unsuffixed names, and requires catalog table listing and rename operations before moving a table. ([#326](https://github.com/stroppy-io/stroppy/pull/326))
- `tpcds/s3` and `tpch/s3` preserve the provisioned table identity and snapshot across steps, and verification reopens tables without provisioning replacements. ([#326](https://github.com/stroppy-io/stroppy/pull/326))
- Trino and Impala execute literal-rendered SQL without rescanning it for bind parameters, so queries containing comments or quoted colons such as `/* :USD */` run unchanged. ([#326](https://github.com/stroppy-io/stroppy/pull/326))
- Built-in Impala TPC-H setup refuses existing external table registrations that point to a different catalog or table identifier; `--sql-file` overrides skip that fixed identifier check. ([#326](https://github.com/stroppy-io/stroppy/pull/326))
- TPC-H named modes and generated streams apply `--pico-motion-row-max` and `--pico-vdbe-opcode-max` options to measured Picodata queries, matching legacy query runs. ([#327](https://github.com/stroppy-io/stroppy/pull/327))
- Retained-session connection validation no longer deadlocks when a YDB or MySQL session loses its connection during an active transaction or result set. ([#327](https://github.com/stroppy-io/stroppy/pull/327))
- MySQL and TiDB retained sessions report an open result cursor as busy instead of invalidating a healthy connection. ([#327](https://github.com/stroppy-io/stroppy/pull/327))
- TPC-H RF1 inserts on YDB are chunked to stay within YDB's default query-text limit. ([#327](https://github.com/stroppy-io/stroppy/pull/327))
- Picodata retained sessions preserve query cancellation and timeout errors, classify SQLSTATE 57014 as a timeout, and reject session use after teardown. ([#327](https://github.com/stroppy-io/stroppy/pull/327))

## [6.7.1] - 2026-12-18

### Added

- `tpcds/s3` can authenticate to an Iceberg REST catalog with OAuth2 client credentials and select a separate catalog warehouse identifier, so it can load into catalogs such as Apache Polaris and Lakekeeper. Catalog credentials are masked in reports and probe output, and OAuth URLs require HTTPS outside loopback tests. ([#319](https://github.com/stroppy-io/stroppy/pull/319))
- `tpcds/s3` accepts `s3a://` warehouse locations and writes `s3a://` Iceberg paths so Impala 4.5.3 can scan loaded tables; Lakekeeper warehouses must enable `allow_alternative_protocols` for `s3a://` table locations. ([#320](https://github.com/stroppy-io/stroppy/pull/320))

### Fixed

- Concurrent durable-load finalization retries a duplicate index for a bounded window while the other process's schema change completes, reducing concurrent-resume failures with `index already exists` on CockroachDB or PostgreSQL; an index that stays invalid through the window still returns the original error. ([#314](https://github.com/stroppy-io/stroppy/pull/314))

## [6.7.0] - 2026-12-16

### Added

- TPC-C and TPC-H loads can keep committed chunks in the target database and resume after interruption on PostgreSQL, CockroachDB, and MySQL, with bounded retries and explicit compatibility checks. ([#308](https://github.com/stroppy-io/stroppy/pull/308))

- TPC-DS can run the complete power, throughput, and maintenance sequence on preloaded object-store tables; Trino maintenance uses the REST catalog directly and Impala maintenance provisions managed Iceberg v2 tables from committed source snapshots. ([#306](https://github.com/stroppy-io/stroppy/pull/306))
- TPC-DS object-store runs use engine maintenance SQL (`maintenance.trino.sql`, `maintenance.impala.sql`), with persistent staging tables and explicit decimal/null handling for Trino and Impala. ([#306](https://github.com/stroppy-io/stroppy/pull/306))

### Changed

- TPC-H performance-mode reports retain at most 10 rows per query by default, with the full row count and a truncation marker, so reports stay readable at large scale; `--report-rows full` keeps every returned row. ([#313](https://github.com/stroppy-io/stroppy/pull/313))
- Impala registers TPC-DS tables through the `tpcds_rest` Iceberg catalog, so queries see committed snapshots rather than raw folders containing uncommitted files. ([#306](https://github.com/stroppy-io/stroppy/pull/306))
- TPC-DS Impala maintenance stages each refresh set as external pipe-delimited text tables on the object store, avoiding the Impala 4.5 INSERT VALUES memory leak that blacklists the backend at large scale. ([#306](https://github.com/stroppy-io/stroppy/pull/306))

### Fixed

- TPC-H refresh functions run on Greenplum-family engines: `orders` and `lineitem` are created as heap tables there, so RF2 can delete old rows even when server storage defaults favor append-optimized tables; the other large tables stay append-optimized column-oriented. ([#310](https://github.com/stroppy-io/stroppy/pull/310))
- PostgreSQL and MySQL stored-procedure workloads accept `--tx-isolation none` and `conn`, using the connection's configured default isolation without adding a client-side transaction. ([#307](https://github.com/stroppy-io/stroppy/pull/307))
- TPC-DS full benchmark streams consume every query result before recording success, so timings include result production and late fetch errors stop the phase. ([#306](https://github.com/stroppy-io/stroppy/pull/306))
- Impala DDL and DML statements no longer panic in the driver; statements without result sets use the execution path, and catalog propagation is retried for staging and marker tables. ([#306](https://github.com/stroppy-io/stroppy/pull/306))
- Impala keeps HTTP session cookies, handles cancellation without racing response reads, reports retained-session connection loss and timeout invalidation, and returns rows for comment- or parenthesis-prefixed queries. ([#306](https://github.com/stroppy-io/stroppy/pull/306))
- TPC-DS maintenance preserves replay protection on existing datasets, verifies exclusive refresh claims, reports partially committed changes, and cleans temporary staging tables and objects after failures or cancellation. ([#306](https://github.com/stroppy-io/stroppy/pull/306))
- Impala waits for terminal statement status, cancels timed-out server operations, rejects unsupported transaction isolation, and keeps completed writes successful when operation cleanup fails. ([#306](https://github.com/stroppy-io/stroppy/pull/306))
- Object-store benchmarks withhold QphDS@SF because their initial data load occurs in a separate invocation; per-phase query and maintenance measurements remain available. ([#306](https://github.com/stroppy-io/stroppy/pull/306))

## [6.6.0] - 2026-12-01

### Added

- The `simple-s3` workload loads generated rows as Parquet into S3-compatible storage, publishes an Iceberg snapshot through a REST catalog, and verifies the stored rows. ([#304](https://github.com/stroppy-io/stroppy/pull/304))
- The `tpcds/s3` workload loads all 24 TPC-DS tables as typed Parquet into an S3-hosted Iceberg REST catalog, ready for Trino or Impala to query. ([#304](https://github.com/stroppy-io/stroppy/pull/304))
- The `trino` and `impala` drivers run TPC-DS query workloads over S3-backed Iceberg/Parquet catalogs, with engine-specific query assets. ([#304](https://github.com/stroppy-io/stroppy/pull/304))
- TPC-DS can measure read-only power and throughput runs on preloaded tables with `--query-benchmark`, reporting per-query latency, statement rates, cache state, and dataset identity without a TPC-DS score. ([#304](https://github.com/stroppy-io/stroppy/pull/304))
- The local S3 engine fixture routes store traffic through a logging proxy, and the query benchmark can attach per-phase request, byte, and latency counters with `--s3-metrics-url`. ([#304](https://github.com/stroppy-io/stroppy/pull/304))
- Saved read-only TPC-DS query reports can be compared by engine with `test/verify/tpcds_perf` or `make tpcds-compare`. ([#304](https://github.com/stroppy-io/stroppy/pull/304))

### Changed

- `tpcds/s3` writes larger Parquet files by default, reports generated/uploaded bytes and timing in the dataset report, and retries transient S3 failures from a fresh source. ([#304](https://github.com/stroppy-io/stroppy/pull/304))

### Fixed

- Read-only TPC-DS query benchmarks run through the workload driver and read every result row, so Trino and Impala timings include full query execution and late errors. ([#304](https://github.com/stroppy-io/stroppy/pull/304))
- `tpcds/s3 --file-rows` sets rows per Parquet file; a failed insert or append clears only that attempt's upload, while committed and ambiguous snapshots and earlier files are left intact. ([#304](https://github.com/stroppy-io/stroppy/pull/304))
- `tpcds/s3` rejects non-S3 warehouse targets, including trailing `?` and `#`, before dropping or purging tables, and strips URL credentials from its dataset report. ([#304](https://github.com/stroppy-io/stroppy/pull/304))
- `tpcds/s3` reset purges previous Parquet data only when the catalog still owns the table, and refuses a non-empty unowned prefix so a shared warehouse is not deleted. ([#304](https://github.com/stroppy-io/stroppy/pull/304))
- TPC-DS encoded offline answers are checked on Trino and Impala as well as the built-in SQL drivers when the SF=1 dataset is already loaded. ([#304](https://github.com/stroppy-io/stroppy/pull/304))
- TPC-DS queries 12, 20, and 98 return null instead of failing with division by zero when a generated revenue group is empty. ([#304](https://github.com/stroppy-io/stroppy/pull/304))
- TPC-DS grouping queries 36, 70, and 86 run on Trino and Impala by ordering over selected output aliases instead of grouping expressions. ([#304](https://github.com/stroppy-io/stroppy/pull/304))
- TPC-DS queries that divide integer quantities or average decimal sales use wider decimal inputs and cross-products, so Trino and Impala keep the specification's fractional answers and growth ranking. ([#304](https://github.com/stroppy-io/stroppy/pull/304))
- `tpcds/s3` no longer contacts the catalog while a workload is described, so `stroppy probe` works offline. ([#304](https://github.com/stroppy-io/stroppy/pull/304))
- Trino and Impala query runs never execute `drop_schema`, Impala can register missing external tables with `create_schema`, and S3 credentials come from the AWS default chain instead of workload parameters. ([#304](https://github.com/stroppy-io/stroppy/pull/304))
- TPC-DS answer validation matches rows as complete tolerance-aware multisets, and saved-report comparisons mark phases that did not finish every repetition. ([#304](https://github.com/stroppy-io/stroppy/pull/304))
- The Impala driver defaults to NOSASL authentication when the URL omits `auth`, and query timeouts and cancellation now reach the active Hive operation. ([#304](https://github.com/stroppy-io/stroppy/pull/304))
- The local S3 proxy reuses upstream connections, so larger TPC-DS query runs no longer exhaust ephemeral ports. ([#304](https://github.com/stroppy-io/stroppy/pull/304))
- Read-only query benchmark latency excludes failed statements, and a phase reports `complete: false` unless every selected stream and repetition finished. ([#304](https://github.com/stroppy-io/stroppy/pull/304))
- Trino rejects managed transaction isolation levels; workloads must use the `conn` or `none` isolation mode. ([#304](https://github.com/stroppy-io/stroppy/pull/304))
- Impala rejects bound query parameters with a driver-specific error and accepts literal SQL only. ([#304](https://github.com/stroppy-io/stroppy/pull/304))
- TPC-DS query 41 factors its manufacturer correlation out of the `OR`, so Impala accepts the query. ([#304](https://github.com/stroppy-io/stroppy/pull/304))
- TPC-DS refreshes Impala external-table metadata after `create_schema`, so a S3 reload's new files are visible to queries. ([#304](https://github.com/stroppy-io/stroppy/pull/304))
- `tpcds/s3` refuses `load_data` without `create_tables` unless `--reset=false` explicitly requests append, preventing duplicate generated rows. ([#304](https://github.com/stroppy-io/stroppy/pull/304))

## [6.5.0] - 2026-11-27

### Added

- Go workloads can compose named execution graphs with concurrent phases, readiness dependencies, joined auxiliary work, and scoped cleanup without changing existing immediate steps. ([#300](https://github.com/stroppy-io/stroppy/pull/300))
- TPC-H offers explicit power, throughput, query-only, qualification, and complete two-run modes with load-derived seeds, refresh-set advancement, retained query output, and validity-gated formula results. ([#300](https://github.com/stroppy-io/stroppy/pull/300))
- Runs show live step, query, and load activity alongside a best-effort completion percentage, with native progress in telemetry and saved reports. ([#299](https://github.com/stroppy-io/stroppy/pull/299))
- Paced TPC-C runs report terminal throughput ceilings, actual keying and think waits, per-warehouse rates, and deferred Delivery timing; strict noop runs explicitly identify simulated results. ([#298](https://github.com/stroppy-io/stroppy/pull/298))
- TPC-C offers an explicit strict terminal model for both variants, separating ten terminals per warehouse from execution workers and recording deferred Delivery outcomes with unaudited qualification diagnostics. ([#296](https://github.com/stroppy-io/stroppy/pull/296))
- Go workloads can retrieve committed stored-procedure results with `Bench.RoutineRows` without changing existing `Routine` calls. ([#296](https://github.com/stroppy-io/stroppy/pull/296))

### Changed

- Metric recording uses worker-local aggregation to reduce client overhead while preserving local reports and OTLP output. ([#297](https://github.com/stroppy-io/stroppy/pull/297))
- Updated OpenTelemetry to 1.47.0 without restoring its per-observation SDK recording overhead. ([#297](https://github.com/stroppy-io/stroppy/pull/297))

## [6.4.3] - 2026-11-24

### Fixed

- TPC-DS call-center square footage now matches the reference generator's signed 32-bit arithmetic, preventing integer overflow during SF1000 loads on PostgreSQL and Greenplum-family databases. ([#293](https://github.com/stroppy-io/stroppy/pull/293))

## [6.4.2] - 2026-11-17

### Fixed

- TPC-DS query 69 on YDB uses semi/anti joins instead of materialized customer-key lists to avoid the server's 48 MiB intermediate-reply limit at larger scale factors. ([#291](https://github.com/stroppy-io/stroppy/pull/291))
- TPC-DS query 75 no longer aborts PostgreSQL or Greenplum-family runs when returned sales leave a previous-year group with zero net quantity, including after benchmark maintenance. ([#290](https://github.com/stroppy-io/stroppy/pull/290))

## [6.4.1] - 2026-11-15

### Added

- TPC-DS can run transactional data maintenance and the full load/power/throughput sequence with `--benchmark=true`, reporting QphDS@SF and its timing terms only for complete successful runs. ([#287](https://github.com/stroppy-io/stroppy/pull/287))

### Fixed

- TPC-H query-only streams replace lost sessions before running later queries, keeping the original query failure without reporting unexecuted queries as database errors. ([#283](https://github.com/stroppy-io/stroppy/pull/283))

### Changed

- TPC-DS loading avoids intermediate formatting allocations, and PostgreSQL COPY encodes common numeric text without arbitrary-precision arithmetic. ([#285](https://github.com/stroppy-io/stroppy/pull/285))
- PostgreSQL COPY reuses generated byte cells and numeric wrappers, while TPC-DS sales and returns reuse row buffers during loading. ([#285](https://github.com/stroppy-io/stroppy/pull/285))
- TPC-DS loading reuses scalar cells in its largest tables and uses smaller text batches while preserving canonical generated values. ([#285](https://github.com/stroppy-io/stroppy/pull/285))
- TPC-DS loads through PostgreSQL COPY use less client CPU by encoding integer and decimal text directly for numeric columns. ([#284](https://github.com/stroppy-io/stroppy/pull/284))

## [6.4.0] - 2026-11-12

### Added

- Successful TPC-B and TPC-C operations allocate less client memory while keeping the same retry behavior and error reporting. ([#277](https://github.com/stroppy-io/stroppy/pull/277))
- Repeated queries in dedicated sessions and PostgreSQL routines allocate less client memory for query parameters. ([#277](https://github.com/stroppy-io/stroppy/pull/277))
- PostgreSQL routine calls allocate less client memory when discarding results, without changing database error or cancellation handling. ([#277](https://github.com/stroppy-io/stroppy/pull/277))
- TPC-H can opt into transactional RF1/RF2 with `--refresh-functions=true`, sequencing refreshes around power queries or on an extra throughput worker, with explicit update-set continuation and diagnostic reporting rather than canonical scores. ([#276](https://github.com/stroppy-io/stroppy/pull/276))
- Runs report client connection-pool gauges and backend-specific wait counters, with explicit unsupported, main-pool-only, and SQL-only coverage. ([#273](https://github.com/stroppy-io/stroppy/pull/273))
- Local HTML reports and Grafana dashboards show connection-pool diagnostics with separate backend wait semantics and run/database filters; pool gauges retain labeled snapshots instead of adding step capacities. ([#273](https://github.com/stroppy-io/stroppy/pull/273))
- TPC-DS exposes per-query timings and attempt/error counters in summaries, reports, and OTLP, with matching baked/generated names, separate success/error timing series, and histogram buckets that retain multi-hour queries. ([#272](https://github.com/stroppy-io/stroppy/pull/272))
- TPC-DS supports MariaDB 11.8 with `-d mysql --sql-dialect mariadb`, using dedicated compatible qualification queries and generated streams without changing the MySQL dialect. ([#271](https://github.com/stroppy-io/stroppy/pull/271))
- TPC-H can execute independent seeded query streams in the specification's prescribed orders, with one session and one query pass per stream and an explicitly query-only throughput report. ([#263](https://github.com/stroppy-io/stroppy/pull/263))
- TPC-H and TPC-DS run on Greenplum-family MPP servers (Greenplum, Greengage, WarehousePG, Apache Cloudberry) with `--sql-dialect gp`: tables are hash-distributed or replicated, and the large ones are append-optimized column-oriented with zstd. A run against such a server without the flag, or with the flag against plain PostgreSQL, stops before changing the database and says which flag to use. The check is skipped when you supply your own schema. ([#259](https://github.com/stroppy-io/stroppy/pull/259))

### Changed

- Updated database drivers and supporting libraries while retaining OpenTelemetry 1.44.0 to preserve client throughput. ([#279](https://github.com/stroppy-io/stroppy/pull/279))
- HTML reports use the current Stroppy UI kit while retaining offline charts, static fallbacks, and embedded fonts. ([#279](https://github.com/stroppy-io/stroppy/pull/279))
- Builds and standalone workload compilation require Go 1.27.4 or newer, including the verified private compiler download. ([#279](https://github.com/stroppy-io/stroppy/pull/279))

### Fixed

- YDB TPC-C schemas no longer impose fixed item/index partition counts or warehouse-count growth ceilings; TPC-H/TPC-DS row tables use database partition floors while column layouts remain unchanged. ([#274](https://github.com/stroppy-io/stroppy/pull/274))
- The simple workload loads YDB through native BulkUpsert instead of compiling SQL bulk inserts. ([#274](https://github.com/stroppy-io/stroppy/pull/274))
- TPC-C, TPC-H, and TPC-DS setup failures identify the individual statement, driver, and elapsed time while preserving the database error. ([#274](https://github.com/stroppy-io/stroppy/pull/274))
- TPC-DS reason rows and return-reason foreign keys now follow specification scaling (35 reasons at SF=1, retained for fractional datasets), rather than the kit 4.0.0 generator's fixed 75; reload existing TPC-DS data before qualification checks. ([#269](https://github.com/stroppy-io/stroppy/pull/269))
- TPC-DS baked queries use the specification's fixed qualification substitutions, and SF=1 reference validation covers all 103 statements without importing display artifacts as data. ([#269](https://github.com/stroppy-io/stroppy/pull/269))
- TPC-DS answer checks now run on TiDB, YugabyteDB, and YDB using the shared qualification answers; mismatches warn about possible data or SQL-port differences without hiding failed comparisons. ([#269](https://github.com/stroppy-io/stroppy/pull/269))
- TPC-H exposes per-query Picodata row and opcode limits, merging them with existing SQL override options without changing cluster settings. ([#270](https://github.com/stroppy-io/stroppy/pull/270))
- TPC-H binds only the parameters selected SQL uses, including custom Picodata and YDB date bounds, avoiding unused-argument warnings without removing override inputs. ([#270](https://github.com/stroppy-io/stroppy/pull/270))
- SQL warnings now state that unused query arguments are ignored and execution continues, distinguishing them from binding failures that stop the query. ([#270](https://github.com/stroppy-io/stroppy/pull/270))
- TPC-DS generated query streams now include queries 51 and 97 on MySQL and TiDB, enabling explicit query streams and concurrent throughput runs without falling back to the baked query set. ([#265](https://github.com/stroppy-io/stroppy/pull/265))
- TPC-DS generated streams use distinct, reproducible parameters per stream, and MySQL query 66 preserves generated carrier labels as text. ([#265](https://github.com/stroppy-io/stroppy/pull/265))
- PostgreSQL, CockroachDB, and YugabyteDB routines share the main connection pool instead of doubling warm connections, while preserving per-operation isolation and ordinary session defaults. ([#261](https://github.com/stroppy-io/stroppy/pull/261))
- TPC-DS queries 2, 14, 23 and 49, and generated query streams, give every derived table an alias, so they run on PostgreSQL before 16 and on Greenplum. ([#259](https://github.com/stroppy-io/stroppy/pull/259))

## [6.3.3] - 2026-11-06

### Added

- Driver transaction settings can apply a default isolation level to every connection and disable the default first-query transaction-start folding when eager starts are needed. ([#254](https://github.com/stroppy-io/stroppy/pull/254))
- TPC-B and TPC-C procedure variants execute atomic server-side routines with one invocation per operation while preserving per-operation isolation overrides. ([#254](https://github.com/stroppy-io/stroppy/pull/254))

### Fixed

- MySQL TPC-C no longer rechecks isolation or repeats matching isolation settings after procedure calls and SQL comments, removing the extra round trips introduced in 6.3.2. ([#254](https://github.com/stroppy-io/stroppy/pull/254))

## [6.3.2] - 2026-11-05

### Fixed

- Picodata TPC-C reserves order IDs atomically to prevent concurrent New-Order duplicates, and explicitly identifies execution as a non-transactional approximation requiring Picodata 26.2 or newer. ([#251](https://github.com/stroppy-io/stroppy/pull/251))
- Unique-key and other constraint failures have distinct error classes, and terminal-error groups retain a bounded, sanitized sample and backend code without changing iteration continuation. ([#252](https://github.com/stroppy-io/stroppy/pull/252))
- MySQL avoids redundant isolation-setting round trips when transactions match the physical connection's known session default, while preserving explicit isolation overrides and safe fallback after session-changing SQL. ([#253](https://github.com/stroppy-io/stroppy/pull/253))

## [6.3.1] - 2026-11-02

### Added

- CLI commands and Go SDK runs can expose loopback-only Go CPU, heap, goroutine, contention, and trace diagnostics through profiling flags, environment variables, or explicit library options. ([#246](https://github.com/stroppy-io/stroppy/pull/246))

### Changed

- Transaction execution uses less temporary memory, and parallel workers keep database cancellation bookkeeping separate without changing workload APIs, retries, or reported metrics. ([#245](https://github.com/stroppy-io/stroppy/pull/245))
- Typed query results avoid redundant text conversion, PostgreSQL transactions allocate fewer wrappers, and initialized workers start with less temporary memory. ([#245](https://github.com/stroppy-io/stroppy/pull/245))

## [6.3.0] - 2026-10-30

### Added

- Go workloads can initialize worker-local state before measurement and use dedicated sessions with reusable prepared statements, same-session transactions, and automatic cleanup through the public SDK. ([#243](https://github.com/stroppy-io/stroppy/pull/243))
- PostgreSQL and MySQL drivers can retain dedicated sessions with explicitly prepared statements reused across transactions; recording captures session and statement lifecycle. ([#243](https://github.com/stroppy-io/stroppy/pull/243))
- Runs warn once per step and database when worker concurrency exceeds the driver's effective connection-pool limit, making possible client-side queueing visible without resizing the pool. ([#242](https://github.com/stroppy-io/stroppy/pull/242))

### Fixed

- TPC-C can select built-in dialects with `--sql-dialect`, including `crdb24` for CockroachDB 24.1 procedures, without copying SQL files to disk. ([#241](https://github.com/stroppy-io/stroppy/pull/241))
- The README MySQL quick-start command uses the connection-string format accepted by the driver. ([#240](https://github.com/stroppy-io/stroppy/pull/240))
- `tpcb/procs` accepts CockroachDB and YugabyteDB while continuing to reject engines without stored procedures. ([#239](https://github.com/stroppy-io/stroppy/pull/239))
- Insert results and `insert_rows_total` count rows actually drained by successful loaders, rather than source estimates for variable-size tables such as TPC-H lineitem. ([#238](https://github.com/stroppy-io/stroppy/pull/238))
- YDB connections allow 30 seconds for authentication, discovery, and readiness on managed endpoints, while metadata fallback remains bounded to 3 seconds. ([#237](https://github.com/stroppy-io/stroppy/pull/237))
- CockroachDB and YugabyteDB retain their pool and PostgreSQL settings, TiDB retains its pool settings, and CLI pool overrides use the selected driver's actual backend. ([#236](https://github.com/stroppy-io/stroppy/pull/236))

## [6.2.1] - 2026-10-26

### Added

- A workload that runs its own retry loop can ask `bench.RetryPolicy.Retries` whether the database's own classification makes an error worth another attempt, instead of keeping its own list of retryable failures. ([#226](https://github.com/stroppy-io/stroppy/pull/226))

### Fixed

- The `simple` workload completes clean iterations with the noop driver while retaining row-count validation for real databases. ([#223](https://github.com/stroppy-io/stroppy/pull/223))
- Transaction retries no longer repeat non-idempotent writes after an ambiguous commit failure; rejected serialization and deadlock commits, including YDB operation and gRPC aborts, can still retry. ([#220](https://github.com/stroppy-io/stroppy/pull/220))
- TPC-DS resolves TiDB and YugabyteDB to the SQL dialects they speak: `-d tidb` reads the MySQL assets, and generated query streams no longer fail at define time. ([#228](https://github.com/stroppy-io/stroppy/pull/228))
- `tpcc/procs` now refuses TiDB and the other engines without stored procedures, instead of loading data and then panicking on the first missing procedure. ([#227](https://github.com/stroppy-io/stroppy/pull/227))
- Banking verification now fails on the evidence it has: a broken invariant is reported at once instead of being retried until a later read happens to look healthy, and a failure the database can explain is reported without waiting it out — only a server that could not answer yet is retried. ([#226](https://github.com/stroppy-io/stroppy/pull/226))
- Release container images build with the Go 1.27 toolchain required by Stroppy.
- Container images include pg-noop, so `stroppy baseline` works without internet access or runtime downloads. ([#222](https://github.com/stroppy-io/stroppy/pull/222))
- YDB connection failures no longer hang on metadata authentication: only authentication failures without explicit credentials retry, and both connection attempts have bounded deadlines. ([#221](https://github.com/stroppy-io/stroppy/pull/221))

## [6.2.0] - 2026-10-20

### Added

- Saved runs can be compared with `stroppy reports compare` or catalog selection, with shared numeric deltas, configuration differences, script-free comparison HTML, and aligned captured metric timelines. ([#210](https://github.com/stroppy-io/stroppy/pull/210))
- Runs can optionally record timestamped metrics and structured logs with independent `--capture-metrics` and `--capture-logs` flags; rich reports show timelines, phase events, and searchable, expandable logs, and `reports artifact` / `reports bundle` retrieve complete recordings with report-owned cleanup. ([#209](https://github.com/stroppy-io/stroppy/pull/209))
- Saved runs can be browsed with `stroppy reports serve` or exported as self-contained HTML with `stroppy reports export` and `--report-html`; generic metrics, custom results, charts, and full report identity remain readable without JavaScript. ([#203](https://github.com/stroppy-io/stroppy/pull/203))
- `stroppy reports` lists and filters saved runs, retrieves complete JSON, previews or removes reports, and shows storage health; `--no-save-report` disables history for one run without disabling report output. ([#199](https://github.com/stroppy-io/stroppy/pull/199))
- `banking` moves money between accounts and checks that total balances and the token permutation are preserved; token checks detect partial swaps, not whole transfers that are lost or repeated, and are unavailable on Picodata. An optional `banking/inject` variant exercises PostgreSQL commit failures through Macavity. See the verification limitation below. ([#205](https://github.com/stroppy-io/stroppy/pull/205))
- `crdb`, `yugabyte` and `tidb` are driver names of their own: each speaks another's protocol (postgres, postgres, mysql) but selects its own SQL asset and transaction defaults, so `-d crdb` replaces the `--sql-file crdb.sql` that was documented and could never work — that flag takes a filesystem path, not an embedded asset. TPC-H could not run on CockroachDB at all before, and now ships the `crdb.sql` it needed. ([#206](https://github.com/stroppy-io/stroppy/pull/206))
- TPC-C can spread each VU's transactions across all configured warehouses with `--spread-warehouses`, independently of concurrency. ([#195](https://github.com/stroppy-io/stroppy/pull/195))
- TPC-C supports optional `--warmup` traffic before measurement, using existing `step=warmup` and `step=workload` metric labels. ([#195](https://github.com/stroppy-io/stroppy/pull/195))
- `stroppy build`, `stroppy remove`, and `stroppy export` accept `--source-root PATH` (or `STROPPY_SOURCE_ROOT`) to compile local artifacts against a Stroppy source tree instead of the pinned SDK module, and every build states which SDK the activated runtime uses, including the effective module version when a workload pins a newer one. ([#191](https://github.com/stroppy-io/stroppy/pull/191))
- `stroppy init` creates a minimal standalone Go workload, and `stroppy eject` restores explicitly published workload source into a new or empty directory, including built-in sources and exported collections. ([#188](https://github.com/stroppy-io/stroppy/pull/188))
- Workload tests can use public noop/recording helpers and a recording driver that captures typed query arguments, transactions, and inserts without a database. ([#188](https://github.com/stroppy-io/stroppy/pull/188))
- Selected-workload probe can show resolved values, sources, aliases, constraints, steps, and metric schemas without running actions or connecting to databases. ([#187](https://github.com/stroppy-io/stroppy/pull/187))
- Runnable Go authoring examples cover queries, transactional loading, reports, and named databases; the supported API is documented with a v6 minor-release compatibility guarantee. ([#187](https://github.com/stroppy-io/stroppy/pull/187))
- Custom workload builds and exports reuse content-addressed artifacts, preserve owned source snapshots, expose secret-free provenance through `stroppy cache inspect`, and identify generated runtime reports by build digest. ([#186](https://github.com/stroppy-io/stroppy/pull/186))
- `stroppy export` creates one portable binary containing every built-in and all or selected custom workload packages, with standard cross-compilation support and a verified private Go 1.26.8 fallback under `~/.stroppy`. ([#185](https://github.com/stroppy-io/stroppy/pull/185))
- `stroppy build`, `list`, and `remove` manage compiled custom workloads under `~/.stroppy/workloads/`, and registered workloads run or probe by name without their source tree. ([#184](https://github.com/stroppy-io/stroppy/pull/184))
- Custom Go workloads can run as standalone Stroppy applications with the standard drivers, CLI, probe, version, reports, and programmatic runtime API. ([#183](https://github.com/stroppy-io/stroppy/pull/183))
- Every constructed workload run report is saved under `~/.stroppy/reports/`; history write failures warn without failing the run. ([#183](https://github.com/stroppy-io/stroppy/pull/183))

### Changed

- Report catalogs, run views, and comparisons use Stroppy kit 0.1.0 styles, embedded fonts, and optional interactive charts while keeping offline exports, static SVG fallbacks, and JavaScript-free controls. ([#216](https://github.com/stroppy-io/stroppy/pull/216))
- Parallel workloads spend less time contending on metric updates while retaining the same public counters, histogram buckets, gauges, and sampled trace exemplars. ([#189](https://github.com/stroppy-io/stroppy/pull/189))
- Repeated SQL queries avoid allocating cache keys after warmup, and combining absent errors no longer allocates. ([#189](https://github.com/stroppy-io/stroppy/pull/189))
- `stroppy build PATH` accepts a standalone project root by checking its conventional `workload/` package when the root is not importable. ([#188](https://github.com/stroppy-io/stroppy/pull/188))
- Workload authors use ordinary test definitions and immediate named steps, with typed parameters, generic query reads, named databases, neutral metrics and reporting, and the same supported API as built-ins. ([#187](https://github.com/stroppy-io/stroppy/pull/187))
- Stroppy requires Go 1.27 and can install verified private Go 1.27.1 under `~/.stroppy`; repeated runs expose explicit drain settings and schema-3 reports record named drivers and measured step windows. ([#187](https://github.com/stroppy-io/stroppy/pull/187))
- Workload inputs use typed flags, process environment, and typed config; legacy `-e` and config `env` are rejected, and additional drivers are configured by name rather than numeric index. ([#187](https://github.com/stroppy-io/stroppy/pull/187))

- Go applications can depend on Stroppy v6 through the standard `github.com/stroppy-io/stroppy/v6` module path. ([#181](https://github.com/stroppy-io/stroppy/pull/181))

### Fixed

- Interactive report charts restore their static view when leaving the page and reinitialize when returning through the browser's back-forward cache. ([#216](https://github.com/stroppy-io/stroppy/pull/216))
- Comparison timelines scale to recorded values instead of forcing zero into the Y-axis range, making small latency changes easier to see. ([#210](https://github.com/stroppy-io/stroppy/pull/210))
- Comparison HTML export keeps selected runs and filters, metric navigation targets the right section, and stale or oversized selections no longer block catalog browsing. ([#210](https://github.com/stroppy-io/stroppy/pull/210))
- Clarified that the banking workload's token checks detect partial token swaps, not whether every transfer happened exactly once. ([#213](https://github.com/stroppy-io/stroppy/pull/213))
- The banking workload on YDB no longer fails during schema creation: its asset used `CREATE UNIQUE INDEX`, which YDB's parser refuses, where YDB requires a unique index to be declared global and synchronous. ([#212](https://github.com/stroppy-io/stroppy/pull/212))
- A rejected `COMMIT` is now counted as an ended transaction: it reaches `tx_errors_total`, and it no longer leaves the client with a spurious `tx is closed` beside the real error. Previously `tx_errors_total` under-reported exactly the runs worth measuring — a workload with commit failures showed none of them there while `failed_iterations_total` showed all of them. ([#204](https://github.com/stroppy-io/stroppy/pull/204))
- Rich-report sample links retain selected metrics and log filters, and failed capture cleanup restores the report without overwriting concurrent replacements. ([#209](https://github.com/stroppy-io/stroppy/pull/209))
- Capture retains larger execution-event bursts, and unfinished manifests omit the finish timestamp instead of showing a year-one date. ([#209](https://github.com/stroppy-io/stroppy/pull/209))
- JSON and HTML reports can use case-distinct filenames on case-sensitive filesystems, while aliases remain rejected; catalog filter controls inherit the report font correctly. ([#203](https://github.com/stroppy-io/stroppy/pull/203))
- Listing reports during concurrent saves ignores hidden publication artifacts instead of warning that partial reports are unreadable. ([#203](https://github.com/stroppy-io/stroppy/pull/203))
- Run-report failure and built-in validation diagnostics redact configured database credentials and decoded exporter headers before saving or JSON output. ([#199](https://github.com/stroppy-io/stroppy/pull/199))
- Report-history commands handle empty cleanup selections, show their own help in standalone workloads, bound oversized-report inspection, and reject files replaced after selection; saving also works without filesystem hard-link support. ([#199](https://github.com/stroppy-io/stroppy/pull/199))
- TPC-C pacing waits stop on cancellation, think once after nonfatal failures, and preserve successful transactions when post-transaction thinking is interrupted. ([#195](https://github.com/stroppy-io/stroppy/pull/195))
- TPC-C reports count successful measured completions separately from failures and drain, with phase and outcome labels on existing latency metrics. ([#195](https://github.com/stroppy-io/stroppy/pull/195))
- TPC-C transaction history IDs continue above existing data across sequential runs instead of colliding when a dataset is reused. ([#195](https://github.com/stroppy-io/stroppy/pull/195))
- Custom workload builds no longer infer the SDK source tree from the working directory, which made `stroppy build` inside a workload project replace the SDK with that project and fail. ([#191](https://github.com/stroppy-io/stroppy/pull/191))
- Selected-workload help no longer advertises the optional positional SQL file for workloads that reject it, and omits an empty "Workload parameters" section for workloads that declare none. ([#191](https://github.com/stroppy-io/stroppy/pull/191))
- `stroppy run <name> --help` prints the selected workload's parameters and steps for custom compiled workloads too, instead of reporting that the workload is unknown. ([#191](https://github.com/stroppy-io/stroppy/pull/191))
- Source ejection rejects trailing-slash symlink targets, preserves concurrently replaced directories, and relocates published self-imports without changing query data; starters reject reserved names before writing, and testkit runs honor supplied inputs while keeping every database declaration offline. ([#188](https://github.com/stroppy-io/stroppy/pull/188))
- Programmatic PostgreSQL workloads work with logging disabled, and successful runs still export explicit zero error and retry counters. ([#187](https://github.com/stroppy-io/stroppy/pull/187))
- Named databases default to native insertion, nested database facades count one logical operation, framework metric-name collisions fail before actions, concurrent logs are serialized, and row-generator panics propagate after workers and resources are cleaned up. ([#187](https://github.com/stroppy-io/stroppy/pull/187))

### Migration from 6.1.x

- Go imports now use `github.com/stroppy-io/stroppy/v6`; source builds require Go 1.27. Released binaries do not require a local Go installation for built-in workloads.
- Custom Go workloads must migrate from the former `Workload` lifecycle API to `bench.Test` definitions and immediate execution steps. See [the workload authoring API](docs/workload-authoring-api.md).
- Replace `-e key=value` and the config `env` map with typed workload/run flags, projected process environment variables, and the config `params` / `run` fields. Timed runs must explicitly select `--executor constant-vus`; `DURATION` alone no longer selects it.
- Version 6.2.0 includes these source and configuration incompatibilities; existing custom workloads and saved configurations may need migration.

### Known issues

- Banking verification could retry away an observed invariant violation if a later check succeeded, so a successful banking run was not conclusive corruption-test evidence. Fixed after this release: verification reports a violation the moment it sees one. ([#217](https://github.com/stroppy-io/stroppy/issues/217), [#226](https://github.com/stroppy-io/stroppy/pull/226))
- TPC-DS selects the wrong baked dialect on TiDB, and generated query streams reject TiDB/YugabyteDB engine names. Use the established MySQL/PostgreSQL driver names for these TPC-DS runs until dialect mapping is corrected. ([#218](https://github.com/stroppy-io/stroppy/issues/218))
- `tpcc/procs -d tidb` is not rejected before setup and can panic on missing procedure queries; use `tpcc/tx -d tidb` instead. ([#219](https://github.com/stroppy-io/stroppy/issues/219))

## [6.1.1] - 2026-09-28

### Added

- YDB supports `serviceAccountKeyFile` authentication with automatic IAM token management by the official Yandex Cloud credentials library; this mode requires `grpcs://` with certificate verification to protect tokens in transit. `version --json` advertises `ydb_service_account_key_file=1`. ([#173](https://github.com/stroppy-io/stroppy/pull/173))

### Fixed

- Successfully drained SQL streams no longer turn into `context canceled` errors when their per-query timeout context is released. ([#173](https://github.com/stroppy-io/stroppy/pull/173))
- Generated TPC-DS includes Q88 and rejects incomplete query sets before schema changes or data loading instead of silently skipping unsupported queries. ([#173](https://github.com/stroppy-io/stroppy/pull/173))

## [6.1.0] - 2026-09-24

### Added

- Every workload can emit one versioned JSON run report to stdout or a file, with effective inputs, host details, steps, metrics, bounded errors, and structured TPC-C, TPC-H, and TPC-DS results. ([#172](https://github.com/stroppy-io/stroppy/pull/172))
- CockroachDB SQL variants for TPC-B and TPC-C (`--sql-file tpcb/crdb.sql` or `tpcc/crdb.sql`) retain native workload metrics. ([#166](https://github.com/stroppy-io/stroppy/pull/166))
- Export native transaction, iteration and query throughput over the measured workload window, including explicit zero error counters. ([#166](https://github.com/stroppy-io/stroppy/pull/166))

### Fixed

- CockroachDB TPC-C loads ignore the PostgreSQL-only unlogged option instead of issuing unsupported durability changes. ([#166](https://github.com/stroppy-io/stroppy/pull/166))
- Yandex Cloud dedicated connections load the internal CA before the first IAM-token handshake; explicit credentials are never replaced by VM metadata credentials after an error. ([#166](https://github.com/stroppy-io/stroppy/pull/166))
- TPC-C population validation retries transient read failures within the configured attempt limit and reports setup retries separately; data mismatches still fail validation. ([#166](https://github.com/stroppy-io/stroppy/pull/166))
- Retry YDB overload errors even when the SDK also reports cancellation of its query stream; explicit caller cancellation still stops the workload. ([#166](https://github.com/stroppy-io/stroppy/pull/166))
- TPC-C population checks now log the underlying database query error, and setup failures report zero measurement time when execution never started. ([#166](https://github.com/stroppy-io/stroppy/pull/166))
- The simple workload uses YDB-compatible table definitions and accepts unsigned row counts. ([#166](https://github.com/stroppy-io/stroppy/pull/166))
- Picodata now honors pgx pool and query execution options supplied through config files or driver flags. ([#166](https://github.com/stroppy-io/stroppy/pull/166))
- Picodata reads exact decimal values in text format to avoid a legacy numeric-zero decoding hang. ([#166](https://github.com/stroppy-io/stroppy/pull/166))
- TPC-C population validation handles fractional Picodata percentages without decimal encoding errors. ([#166](https://github.com/stroppy-io/stroppy/pull/166))
- Retry MySQL/MariaDB snapshot conflicts (error 1020) according to the workload's serialization retry policy. ([#166](https://github.com/stroppy-io/stroppy/pull/166))
- Count the final partial SQL insert batch once in load progress, keeping generated and confirmed row counts consistent. ([#166](https://github.com/stroppy-io/stroppy/pull/166))
- Keep concurrent benchmark metrics distinct and preserve run metadata when exporting through OTLP to Prometheus-compatible storage. ([#166](https://github.com/stroppy-io/stroppy/pull/166))
- Count expected TPC-C procedure rollbacks as successful logical transactions on PostgreSQL and MySQL, while preserving rollback failures. ([#166](https://github.com/stroppy-io/stroppy/pull/166))

## [6.0.0] - 2026-09-08

### Added

- New `stroppy baseline` command measures stroppy's own performance ceiling on the current machine without a database: a noop-driver framework tier and a pg-wire protocol tier against the pg-noop blackhole server, each reporting load throughput plus single-VU and parallel transaction rates. Verdicts check hardware-independent invariants (parallel scaling, loopback latency floor, measurement sanity), every run saves a versioned JSON report under `~/.stroppy/baselines/` with a delta versus the previous run, and the pg-noop server ships embedded in release builds or downloads with consent (sha256-verified) otherwise. ([#162](https://github.com/stroppy-io/stroppy/pull/162))
- `--query-timeout` (also `QUERY_TIMEOUT` and config `run.queryTimeout`) bounds each executed statement with a per-statement deadline; `0` (the default) disables it. Timed-out statements are reported distinctly from a canceled run, and MySQL adds a server-side `MAX_EXECUTION_TIME` hint so a timed-out query keeps its pooled connection. ([#153](https://github.com/stroppy-io/stroppy/pull/153))
- All TPC-C runs now emit text and JSON reports with per-transaction count, mix, throughput, and p50/p90/p95/p99 response times; paced runs additionally receive §5.2.5 response-time and transaction-mix verdicts, statistical-validity status, and a steady-state assessment, while unpaced runs mark compliance not applicable. ([#147](https://github.com/stroppy-io/stroppy/pull/147))
- Restored the `tpcb/procs` workload: TPC-B ships both `tx` and `procs` variants again, with `tpcb/procs` running each transaction as one server-side stored-procedure call (`tpcb_transaction`) on PostgreSQL and MySQL. ([#146](https://github.com/stroppy-io/stroppy/pull/146))
- `stroppy probe` now lists registered workload parameter flags, and its JSON output includes each workload's typed schema for tooling and discovery. ([#128](https://github.com/stroppy-io/stroppy/pull/128))
- Typed scenario and workload parameters can be set with `--name` flags or native JSON values in the config file's `run` and `params` objects, and `stroppy run <workload> --help` lists the available parameters. ([#128](https://github.com/stroppy-io/stroppy/pull/128))
- Go workloads can declare typed string, boolean, numeric, and duration parameters with defaults, descriptions, source tracking, and discoverable schemas. ([#128](https://github.com/stroppy-io/stroppy/pull/128))
- Database errors are classified by each driver into shared facts, and Go workloads can override the default retry, error, ignore, or fatal action for each fact without matching backend-specific codes or messages. ([#127](https://github.com/stroppy-io/stroppy/pull/127))
- Reusable generation primitives now live in `pkg/gen`, while `pkg/datagen/source` defines the row-production seam and `pkg/datagen/tpchgen` and `pkg/datagen/tpcdsgen` adapt the canonical TPC-H and TPC-DS generators. ([#126](https://github.com/stroppy-io/stroppy/pull/126))
- `pkg/gen` now provides typed direct-output batches: a reusable columnar [Batch] with bound [Column] handles and an [IndexedSource] that fills rows through a plain Go row callback, so workload formulas write straight into prepared storage with zero generation-time allocations after preparation. ([#126](https://github.com/stroppy-io/stroppy/pull/126))
- Insert-method ownership moves to the driver package: `driver.InsertMethod` is the Go-native enum for the typed insert path, with `ParseInsertMethod` for authoring strings (`plain_query`, `plain_bulk`, `columnar`, `native`). ([#126](https://github.com/stroppy-io/stroppy/pull/126))
- Typed insert path: `driver.InsertRequest` + `Driver.Insert` + `Bench.Insert` stream rows from a workload-authored `gen.BatchSource` through every driver (postgres, mysql, picodata, ydb, noop, csv), with a typed parallel runner in `pkg/driver/common`. ([#126](https://github.com/stroppy-io/stroppy/pull/126))
- The `simple` workload loads `stroppy_demo` through the typed insert path: a plain Go row formula (id, 8-char label, uniform value) over a versioned `gen` source replaces the relational InsertSpec struct literal. ([#126](https://github.com/stroppy-io/stroppy/pull/126))
- TPC-B loads `pgbench_branches`, `pgbench_tellers`, and `pgbench_accounts` through the typed insert path: per-table `gen` sources preserve the bid fan-out arithmetic (`floor(entity/perBranch)+1`), fixed-width ASCII fillers, and the legacy per-table seeds. ([#126](https://github.com/stroppy-io/stroppy/pull/126))
- TPC-C loads all eight tables (`warehouse`, `district`, `customer`, `item`, `stock`, `orders`, `order_line`, `new_order`) through typed plain-Go sources, preserving NURand surnames, per-district customer permutations, fixed-width fields, decimal scales, credit and delivery splits, and ORIGINAL markers. ([#126](https://github.com/stroppy-io/stroppy/pull/126))
- TPC-H loads through the typed insert path: all eight tables (`region`, `nation`, `part`, `supplier`, `partsupp`, `customer`, `orders`, `lineitem`) stream from the canonical dbgen generator through `pkg/datagen/tpchgen` and `gen.BatchSource`. Canonical seeds, partition seeking, entity fan-out, and SF=1 output are unchanged; dbgen's `Make*` layer remains the documented internal allocation boundary. ([#126](https://github.com/stroppy-io/stroppy/pull/126))
- TPC-DS loads through the typed insert path: all 24 tables (18 dimension tables, inventory, and 6 fan-out sales/returns fact tables) stream from the canonical dsdgen generator through `pkg/datagen/tpcdsgen` and `gen.BatchSource`, preserving text output, null semantics, ticket fan-out, partition seeking, and nominal fact-row reporting. ([#126](https://github.com/stroppy-io/stroppy/pull/126))
- The legacy `InsertSpec` load path is gone. `Driver.InsertSpec`, `Bench.InsertSpec`, `loadsource.Build`, the per-driver `InsertSpec` methods, `RunParallelByWorkers`, and the dgproto↔driver `MethodFromProto`/`MethodToProto` boundary converters are removed; every workload now loads exclusively through the typed `driver.Insert`/`Bench.Insert` path over `gen.BatchSource`. The shared `Chunk`/`SplitChunks` helpers moved to `pkg/driver/common/chunks.go`; per-driver `runInsertChunk`/bulk/COPY helpers are unchanged. Insert-method strings (`plain_query`, `plain_bulk`, `columnar`, `native`), probe output, and progress/metrics semantics are preserved. ([#126](https://github.com/stroppy-io/stroppy/pull/126))
- Metrics can again be exported to an OpenTelemetry collector through the existing `global.exporter.otlpExport` gRPC or HTTP configuration. ([#125](https://github.com/stroppy-io/stroppy/pull/125))

### Changed

- `stroppy baseline` now uses pg-noop v0.2.0, with its custom sans-I/O PostgreSQL protocol engine and shard-per-core serving.
- Benchmark duration histograms add sub-100µs buckets (5–50µs) so loopback-scale latencies are no longer clamped to the coarsest 100µs bucket. ([#162](https://github.com/stroppy-io/stroppy/pull/162))
- Nonfatal transaction and query-set errors now keep virtual users running, exit successfully, and appear in bounded warnings, terminal-error metrics, and a prominent final summary; the unused driver `errorMode` option has been removed and is now rejected. ([#156](https://github.com/stroppy-io/stroppy/pull/156))
- Logging now uses one safely replaceable process-wide logger, with configurable level and output mode precedence plus redacted database connection diagnostics. ([#154](https://github.com/stroppy-io/stroppy/pull/154))
- Driver insert-method defaults now fill only load requests that leave their method unset, preserving methods selected by workloads. ([#152](https://github.com/stroppy-io/stroppy/pull/152))
- SIGINT and SIGTERM now cancel the running workload and trigger graceful teardown; a second signal forces immediate exit. Exit status is 130 (SIGINT) or 143 (SIGTERM) after a graceful cancellation, 2 after a forced exit, and 1 for other errors. ([#148](https://github.com/stroppy-io/stroppy/pull/148))
- Built-in workloads expose their tuning options as typed parameters while preserving the existing environment-variable names. ([#128](https://github.com/stroppy-io/stroppy/pull/128))
- TPC-DS typed loads format common cell types directly into reusable buffers. ([#126](https://github.com/stroppy-io/stroppy/pull/126))
- Benchmark metrics now use standard OpenTelemetry counters, gauges, and fixed-bucket histograms. Query throughput and error rates are derived from monotonic `*_total` counters instead of k6-style sampled rates. ([#125](https://github.com/stroppy-io/stroppy/pull/125))
- The `stroppy help <topic>` topics (drivers, config-file, steps, resolution, sql, envs, datagen, probe) now describe the Go-native binary — the previous text still documented the removed TypeScript/k6 workflow (`k6Args`, `declareDriverSetup`, `.ts` script mode, the `--` passthrough).
- Stroppy configuration is now plain Go under `pkg/config` instead of frozen application protobuf types. Existing v5 lower-camel and snake_case JSON field names, nullable fields, int32 number forms, and logger enum names/ordinals remain compatible, while duplicate, colliding, mis-cased, unknown, malformed, and trailing input is rejected recursively across config files and raw driver JSON. `global.seed` is the sole accepted-form change and now requires a bare unsigned JSON integer. The generated schema documents the complete `stroppy-config.json` envelope, including `run.queryTimeout` and workload parameters. ([#150](https://github.com/stroppy-io/stroppy/pull/150))
- Inputs now resolve once through typed parameters and pass directly to workloads and drivers instead of using process-environment bridges for step filters, execute-SQL sources, pool sizing, CSV workload identity, or serialized driver config. Process environment variables remain supported as typed input sources, space-separated `--sql-body` accepts query text beginning with a `--= name` marker, and SQL sources without named queries report a source-neutral error. The historical `k6Args`, `k6Config`, and driver `defaultTxIsolation` fields are now rejected as unknown; use typed executor settings and each workload's `--tx-isolation` parameter instead. ([#151](https://github.com/stroppy-io/stroppy/pull/151))

### Fixed

- Unknown run flags and arguments after `--` now point to workload help and supported typed flags instead of recommending a removed passthrough. ([#164](https://github.com/stroppy-io/stroppy/pull/164))
- Baseline runs now reject empty measurements and invalid negative inputs, isolate concurrent benchmark state, cancel and bound pg-noop downloads, use target-specific authoritative server caches, verify embedded release assets against Stroppy-pinned checksums, and preserve report output and history integrity. ([#162](https://github.com/stroppy-io/stroppy/pull/162))
- CSV output now publishes shards, merged files, and manifests atomically across fresh and repeated loads, so canceled or failed loads retain recoverable shards and never expose partial output as complete. ([#157](https://github.com/stroppy-io/stroppy/pull/157))
- Query helpers now return an empty result instead of panicking when a driver supplies no result set, and query timeouts that surface while closing result sets are reported once instead of repeating the same error. ([#153](https://github.com/stroppy-io/stroppy/pull/153))
- Empty, whitespace-only, or comma-only step filters no longer conflict with a real opposite filter; `--steps=` still clears configured steps before `--no-steps` is applied. ([#149](https://github.com/stroppy-io/stroppy/pull/149))
- The `workload` step is silent on the console again (no `Start`/`End` record per transaction), while setup/load/schema steps still log a single start/end and the `simple` workload now honors `--steps`/`--no-steps` like the other workloads. ([#149](https://github.com/stroppy-io/stroppy/pull/149))
- `--steps` and `--no-steps` are rejected as mutually exclusive even when one is set in the config file and the other on the command line. ([#149](https://github.com/stroppy-io/stroppy/pull/149))
- TPC-B fails fast with a named missing query/section instead of running a silent noop iteration when a custom SQL file omits required statements. ([#145](https://github.com/stroppy-io/stroppy/pull/145))
- TPC-C treats absent customer, warehouse, item, and stock rows as transaction errors, propagates rollback failures instead of reporting an unknown outcome as success, and fails population-validation checks whose aggregate queries error. ([#145](https://github.com/stroppy-io/stroppy/pull/145))
- `stroppy version` now reports the real build version for Docker images (pushed tag), nightly artifacts (`nightly-<short-sha>`), and release archives (release tag), instead of the generic `0.0.0` fallback. ([#144](https://github.com/stroppy-io/stroppy/pull/144))
- Workload help and shell completion expose typed flags accurately, including explicit booleans and contextual defaults, and SQL override positionals reach registered workload bindings. ([#128](https://github.com/stroppy-io/stroppy/pull/128))
- Typed run parameters and SQL sources keep CLI-over-environment precedence, config env names reject case-only collisions, shared driver pool settings remain active alongside driver-specific settings, and invalid pool fields fail clearly instead of being ignored. ([#128](https://github.com/stroppy-io/stroppy/pull/128))
- Typed inserts reject malformed requests consistently, and generator ranges remain correct at integer boundaries. ([#126](https://github.com/stroppy-io/stroppy/pull/126))
- Long high-throughput workloads keep bounded metric memory instead of retaining every latency observation until the final summary. ([#125](https://github.com/stroppy-io/stroppy/pull/125))

### Removed

- The relational data-generation expression framework is gone. `pkg/datagen/{compile,expr,runtime,lookup,cohort,stdlib,seed}` and the frozen `pkg/datagen/dgproto` protobuf types (InsertSpec, Expr, StreamDraw, …) are deleted. Reusable generation primitives now live in `pkg/gen`; `pkg/datagen/source` is the row-production seam, and `pkg/datagen/tpchgen` and `pkg/datagen/tpcdsgen` adapt the surviving canonical generators. The `datagen-framework.md` and `proto.md` guides were removed — `docs/parallelism.md` is the load-parallelism reference. ([#126](https://github.com/stroppy-io/stroppy/pull/126))
- Stroppy no longer depends on k6, TypeScript, sobek, esbuild, or node/npm. The engine is now a single plain Go binary built with `go build` — authoring benchmarks in TypeScript, the `--` k6-args passthrough, the `gen` scaffolding command, and the cloud status gRPC service are all gone. Configure runs primarily with `--executor`, `--vus`, `--iterations`, `--duration`, and `--query-timeout`, or the matching typed `run` config fields; environment variables remain compatibility inputs. Workloads are Go-native (`tpcc/tx`, `tpcb/tx`, `tpch/tx`, `tpcds`, `simple`, `execute_sql`); `.sql` files and inline SQL still work.

## [5.7.3] - 2026-07-29

### Fixed

- `PACING=true` now applies keying and think-time delays to `tpcc/procs` as well as `tpcc/tx`. The pacing code lived only in the `tx` variant, so stored-procedure runs ignored it entirely and ran unpaced regardless of the flag. ([#114](https://github.com/stroppy-io/stroppy/pull/114))

### Changed

- The `tpcc/tx` and `tpcc/procs` workloads now share their driver setup, load/prepare lifecycle, retry policy, pacing, weighted dispatch, and post-run summary through `tpcc_common.ts` (matching the existing `tpcb` layout), instead of each carrying its own copy. Both variants now surface database errors as exceptions consistently (previously `procs` threw while `tx` only logged). ([#114](https://github.com/stroppy-io/stroppy/pull/114))

## [5.7.2] - 2026-07-27

### Changed

- PostgreSQL data loads now keep tables `LOGGED` by default instead of flipping them to `UNLOGGED` for the bulk load. The `UNLOGGED` optimization (WAL-free load, then flip back) is now opt-in via `-e PG_UNLOGGED=true`. It traded load speed for a sharp footgun: a `prepare` that ran twice on the same schema failed with `could not change table "warehouse" to unlogged because it references logged table "district" (42P16)`, because the foreign keys added at the end of the first prepare block the unlogged flip at the start of the second — so re-running a workload without dropping the schema aborted every iteration. Logged-by-default removes that failure mode entirely. ([#111](https://github.com/stroppy-io/stroppy/pull/111))
- Stroppy allocates far less memory in the hot transaction loop. Every reference to a named import (`Step`, `ENV`, `Rel`, `Draw`, `retry`, `DriverX`, …) had k6 rebuild the full module exports table from scratch, which a 30s heap profile showed as the single largest allocator. The exports table is now built once per VU and reused, cutting that churn entirely. ([#110](https://github.com/stroppy-io/stroppy/pull/110))

## [5.7.1] - 2026-07-23

### Changed

- Stroppy runs scale better at high VU counts. A single shared mutex guarded the active-step tag and was write-locked on every `Step()` plus read on every metric sample, so all VUs serialized on it — a 30s CPU profile of a `tpcb` run showed ~940 of ~1000 goroutines parked waiting for it while the database sat idle. The step tag now lives per-VU (lock-free), and the per-transaction metrics snapshot path no longer takes a mutex (pointers are immutable after one-time registration). Microbenchmarks of both paths drop ~140 ns/op to under 1 ns/op at 8 cores. ([#109](https://github.com/stroppy-io/stroppy/pull/109))

### Fixed

- TPC-B transactions now retry on serialization conflicts instead of failing the run. The `tpcb/tx` workload issued its transaction with no retry wrapper, so under concurrent VUs the first serializable abort — PostgreSQL `40001`/`40P01`, MySQL `1213`, or YDB `Transaction locks invalidated` — was thrown straight to the error log and aborted the whole run, even though every other transactional workload (tpcc/tpch/tpcds) already retries these. tpcb now applies the same retry policy, so transient contention is replayed instead of surfaced (visible as the new `tpcb_retry_attempts` counter). ([#108](https://github.com/stroppy-io/stroppy/pull/108))

## [5.7.0] - 2026-07-22

### Added

- TPC-DS now runs on Picodata: `stroppy run tpcds -d pico -D url=postgres://admin:...@host:1336/admin -e SCALE_FACTOR=0.1`. Ships a typed sbroad schema (`schema.pico.sql`: `char`→`varchar`, `date`→`datetime`, a `PRIMARY KEY` per Tarantool space, no FK) and a picodata SQL port of the query suite (`pico.sql`) that rewrites sbroad-incompatible constructs (explicit `JOIN ON` instead of comma joins, bare date strings, etc.). 95 of the 103 queries run; the 8 that need `rank`/`dense_rank`/`lag`/`lead` (`query_36`, `query_44`, `query_47`, `query_49`, `query_57`, `query_67`, `query_70`, `query_86`) are skipped with a one-time log line, since sbroad has no window-function support. Answer-set validation stays PostgreSQL/MySQL-only. ([#100](https://github.com/stroppy-io/stroppy/pull/100))
- The `columnar` insert method is now accepted by the YDB driver and redirected to the native `BulkUpsert` (already a struct-of-arrays, limit-free payload), logging a one-time warning, instead of being rejected. `columnar` is now listed for YDB in `stroppy probe`. MySQL and Picodata keep their existing insert methods: on MySQL `columnar` showed no throughput benefit over multi-row `plain_bulk` (measured against TPC-C/H/DS at SF 1), and Picodata's SQL has no array/JSON-expansion path. ([#99](https://github.com/stroppy-io/stroppy/pull/99))
- TPC-DS now runs on YDB: `stroppy run tpcds/tpcds -d ydb -D url=grpc://host:2136/database`. Ships a typed YQL schema (`schema.ydb.sql`, column-store default with row-store as an option via `-e YDB_STORE_MODE=row`) and the 103-query suite ported to YQL (`ydb.sql`). The loader now feeds YDB's native bulk upsert directly from the generator. Answer-set validation and the in-process query-stream generator stay PostgreSQL/MySQL-only, so YDB runs the baked power test. ([#97](https://github.com/stroppy-io/stroppy/pull/97))
- `stroppy probe` (no arguments) now also lists which insert methods each driver supports — `plain_query`, `plain_bulk`, `columnar`, `native` per database — as a `DRIVERS` block in the human output and a `drivers` key in `-o json`, so external tooling can discover valid `defaultInsertMethod` values per target without reading stroppy source. ([#96](https://github.com/stroppy-io/stroppy/pull/96))

### Fixed

- TPC-H queries now run on Picodata (`stroppy run tpch/tx -d pico ...`). Every one of the 22 queries failed to even parse against current picodata: sbroad rejects implicit comma joins (`FROM a, b`), the typed `date '...'` literal, `interval` arithmetic, `extract(year FROM ...)`, `NOT LIKE`, and correlated subqueries. The picodata SQL port now uses explicit `JOIN ON`, bare date strings, `substring(cast(... AS string) FROM 1 FOR 4)` for year extraction, `NOT (x LIKE ...)` for negation, and JOIN-on-aggregate CTEs to decorrelate q2/q17/q20/q21 — each rewrite is answer-checked against PostgreSQL on identical data at SF=0.01 (all 22 result sets match row-for-row). The tmpfs-all compose init also raises sbroad's `sql_vdbe_opcode_max` and `sql_motion_row_max`, without which the wide multi-join aggregates (q3/q10/q21) blow past the default caps. ([#105](https://github.com/stroppy-io/stroppy/pull/105))
- The Grafana dashboard (`docs/dashboard.json`) shows data again. Its panel queries were written for an older metric-naming scheme and no longer matched what stroppy exports through OpenTelemetry: the metric prefix is `stroppy_` (the scenario is now a label, not baked into the name), counters carry a `_total` suffix, duration histograms a `_milliseconds_bucket` suffix, and `data_received`/`data_sent` are `_bytes_total`. It also filtered on a `service.name` label that the collector emits as `job`. All queries, template variables, and the default `${prefix}` were updated to the current names. The load-phase "Insert rows/s" panels additionally filter `event="progress"` so they track the live row counter instead of the flat final-value series. ([#103](https://github.com/stroppy-io/stroppy/pull/103))
- Pressing Ctrl-C twice during a data load now stops the run instead of leaving the process stuck and unkillable except by `kill -9`. Every InsertSpec drain loop (noop, mysql, postgres bulk/columnar, ydb, csv) never consulted its context at all, so a worker kept generating rows until the whole table drained before noticing the run was aborted — one long uninterruptible native call that k6 cannot preempt. The drain loops now check cancellation per row via a shared `insertprogress.Canceled` helper, so k6's abort (which cancels the VU context on Ctrl-C) unblocks the load promptly. ([#102](https://github.com/stroppy-io/stroppy/pull/102))
- Wide-table bulk loads on Picodata (and the latent YDB `plain_bulk` path) no longer hit the bound-parameter limit. The batch-size-by-column-count clamp that kept multi-row INSERTs under 65535 bound parameters lived in the MySQL driver only; it now runs centrally in the shared `sqldriver.RunBulkInsert`, so every sql.DB-backed dialect is protected. Previously TPC-DS `date_dim` (28 cols), `catalog_sales`, and `web_sales` (34 cols) aborted with `extended protocol limited to 65535 parameters` and loaded zero rows. ([#100](https://github.com/stroppy-io/stroppy/pull/100))

## [5.6.0] - 2026-07-01

### Added

- New PostgreSQL insert method `columnar`: pass one array per column and let the database expand it back to rows (`unnest`), so a batch binds as many parameters as there are columns instead of rows × columns. This clears PostgreSQL's 65535 bind-parameter limit that plain multi-row inserts hit on wide tables, and loads roughly 2.5–3× faster than `plain_bulk` — close to `COPY` while still being an ordinary `INSERT`. Select it with `-D defaultInsertMethod=columnar` (or `"defaultInsertMethod": "columnar"` in a driver config). ([#93](https://github.com/stroppy-io/stroppy/pull/93))
- Each completed step now reports how long it took, e.g. `End of 'create_schema' step (took 1.23s)`. ([#83](https://github.com/stroppy-io/stroppy/pull/83))
- The `create_indexes` and `set_logged` steps now log one progress line per statement, with elapsed time, so you can see which index or table flip is slow instead of waiting on one opaque step boundary. ([#83](https://github.com/stroppy-io/stroppy/pull/83))

### Changed

- The per-iteration `workload` step no longer prints a `Start/End of 'workload' step` line on every transaction — that pair was flooding the log. The step still runs and reports its status as before; it is just silent on the console. ([#83](https://github.com/stroppy-io/stroppy/pull/83))

### Fixed

- A failed TPC-C `validate_population` check now makes the run exit non-zero instead of reporting success. The check detected a bad population and logged every failed assertion, but `stroppy run` still exited `0`, so CI and matrix runs that gate on the exit code saw a false pass. The run now aborts with a dedicated exit code (108) on any population mismatch; a skipped check (`--no-steps validate_population`) still exits `0`. ([#92](https://github.com/stroppy-io/stroppy/pull/92))

## [5.5.2] - 2026-06-30

### Fixed

- Fixed-duration throughput runs (with `DURATION` set) no longer fail to start. The run selects k6's constant-VUs executor, which does not accept the `maxDuration` option the workload was still passing, so it aborted at startup with `json: unknown field "maxDuration"`. `maxDuration` is now applied only to power tests, where it belongs. ([#82](https://github.com/stroppy-io/stroppy/pull/82))
- Power tests with more than one VU (`VUS>1`) and the default iteration count no longer fail to start with `the number of iterations can't be less than the number of VUs`. The iteration count is now raised to at least `VUS`. ([#82](https://github.com/stroppy-io/stroppy/pull/82))
- The TPC-DS workload can now be re-run against a database that still holds its schema from a previous run. `drop_schema` drops with `CASCADE`, so it no longer fails with `cannot drop table item because other objects depend on it` (SQLSTATE 2BP01). ([#82](https://github.com/stroppy-io/stroppy/pull/82))
- The published Docker image (`ghcr.io`) builds again. Its build stage used Go 1.25 while the module requires Go 1.26, so image publishing had failed since v5.4.0.

## [5.5.1] - 2026-06-29

### Fixed

- The default `UNLOGGED` fast bulk-load (`PG_UNLOGGED=true`) on PostgreSQL no longer fails while preparing TPC-C or TPC-B. PostgreSQL refuses to flip a table to `UNLOGGED`/`LOGGED` while it shares a foreign key with a table in the other persistence state (in either direction), so TPC-C errored on `set_unlogged` (`could not change table … because it references logged table …`, SQLSTATE 42P16) and TPC-B would hit the same on `set_logged`. Foreign keys are now created in a `create_foreign_keys` step that runs **after** `set_logged`, once every table is back to `LOGGED`. The unlogged fast-load path now works for all workloads; previously only `PG_UNLOGGED=false` succeeded. Runs that pass an explicit `steps` allowlist must add `create_foreign_keys` to it.

## [5.5.0] - 2026-06-27

### Added

- All four TPC workloads (B, C, H, DS) now share one consistent lifecycle. Every workload builds its indexes in a dedicated `create_indexes` step **after** the bulk load and runs `ANALYZE` (`analyze` step) so the planner has fresh statistics — previously some workloads built indexes during schema creation, some not at all. On PostgreSQL the bulk load now runs against `UNLOGGED` tables and flips them back to `LOGGED` afterwards (`set_unlogged`/`set_logged` steps) for a much faster, WAL-free load; disable with `PG_UNLOGGED=false`.

- TPC-C now defines the two spec-permitted secondary indexes (`idx_customer_name`, `idx_order`) on PostgreSQL and MySQL — they serve the mandatory by-last-name customer lookup and the customer's-latest-order path (TPC-C Clause 1.4 / §2.5.2.2 / §2.6.2.2). Previously only the YDB dialect had them.

- Workloads accept unified run knobs: `VUS`, `DURATION`, `ITER`, and `MAX_DURATION`. Setting `DURATION` runs a fixed-duration throughput test (constant VUs); leaving it unset runs a power test (`ITER` iterations). `MAX_DURATION` (default 24h) lifts k6's 10-minute per-iteration cap so large loads never time out.

- TPC-DS data can now be generated by a faithful Go port of the official `dsdgen`, validated byte-for-byte against the reference C generator across all 24 base tables. Generation is parallel and streaming — any table (including the multi-million-row sales/returns fact tables) can be produced in independent partitions with identical output. The `tpcds` workload now creates the schema and generates/loads all 24 tables itself (`create_schema` + `load_data` steps) before running the query set, mirroring the TPC-H workload; scale via `SCALE_FACTOR`.

- The TPC-DS query set now runs on PostgreSQL and MySQL out of the box. The 99 queries ship as per-dialect SQL (`pg.sql`, `mysql.sql`) generated from the official query templates, replacing the old non-portable pre-baked blobs. After loading, the workload builds single-table indexes and runs `ANALYZE` so the heavy queries have usable plans; correlated subqueries that were O(n²) without indexes are pre-aggregated so they stay fast at scale.

- TPC-DS query parameters can be regenerated as seed-reproducible *streams* of varied-but-valid values (`QUERY_STREAM`/`QUERY_SEED`), and the workload can drive several concurrent query streams (`STREAMS`), each running its own seeded permutation of the 99 queries — closer to the TPC-DS throughput test.

- TPC-DS results can be validated for correctness: results are checked against the official SF1 answer set, and a cross-database diff tool (`tpcds-diff`) compares the same queries run on two engines (e.g. PostgreSQL vs MySQL) using a multiset comparator with numeric tolerance, so engine-specific null/tie ordering isn't flagged as a mismatch.

- TPC-H data is now generated by a faithful port of the official `dbgen`, producing correct query answers (validated against the official SF1 answer set) and finalizing `o_totalprice` at generation time so no post-load fix-up step is needed. It is also markedly faster — lineitem generation runs several times quicker. Selectable via `TPCH_GENERATOR` (`gotpc` by default, `relgen` for the previous generator). ([#75](https://github.com/stroppy-io/stroppy/pull/75))

- Release binaries are now published for arm64 (`aarch64`) in addition to x86-64.

### Changed

- Data loading moved out of k6's `setup()` and into the workload phase for every workload, so load progress now emits **live metrics** (k6 emits none during `setup()`). The measured workload is a single skippable `workload` step, which enables a clean two-run flow: load once with `--no-steps workload`, then measure against the loaded data with `--steps workload` (the throughput number is then uncontaminated by load time). A normal single run still loads and measures in one pass.

### Fixed

- TPC-B now declares the canonical pgbench `--foreign-keys` constraints (tellers/accounts/history → branches, history → tellers/accounts) on PostgreSQL and MySQL, added post-load in a `create_foreign_keys` step. They were missing — the schema had the `bid` indexes that exist to back those references but not the references themselves. (YDB/Picodata don't support foreign keys, so the step is a no-op there.)

- Loading wide tables on MySQL no longer fails with `Error 1390` (too many placeholders). Bulk-insert batches are now clamped by column count, so wide tables such as TPC-DS `catalog_sales` (34 columns) load correctly.

- Generated data now loads on YDB. The bulk-upsert path coerces generated cells to the table's declared column types (ISO date strings → `Timestamp`, integral quantities → `Double`), so TPC-H loads on YDB with zero errors; previously these failed with `SCHEME_ERROR`.

### Removed

- The pre-baked TPC-DS query blobs (`tpcds-scale-1.sql` … `tpcds-scale-100000.sql`) are gone — the workload now generates and loads its own data and ships per-dialect query files. Use `stroppy run tpcds/tpcds -e SCALE_FACTOR=<n>` instead of `stroppy run tpcds tpcds-scale-<n>`.

## [5.4.0] - 2026-06-22

### Added

- `stroppy probe` with no script argument now lists the available preset catalog. ([#73](https://github.com/stroppy-io/stroppy/pull/73))

### Fixed

- Clearer error when a probed script has no `options` export. ([#73](https://github.com/stroppy-io/stroppy/pull/73))
- Fatal log lines no longer dump a goroutine stacktrace. ([#73](https://github.com/stroppy-io/stroppy/pull/73))

## [5.3.4] - 2026-06-16

### Changed

- Faster data generation and bulk inserts: TPC-H lineitem loading now runs significantly quicker and uses far less memory, with up to ~38% higher throughput on the insert path and large reductions in allocations during generation. ([#72](https://github.com/stroppy-io/stroppy/pull/72))

## [5.3.3] - 2026-05-29

### Changed

- TPC-H now prepares the database once per run instead of repeating setup work.

### Fixed

- Insert throughput is now reported from live progress metrics for more accurate numbers.

## [5.3.2] - 2026-05-27

### Added

- TPC-H now reports per-query timings for the workload.

### Fixed

- Worked around a YDB error that could interrupt TPC-H runs.

## [5.3.1] - 2026-05-27

### Fixed

- TPC-H totals no longer apply YDB column coalescing, producing correct results.

## [5.3.0] - 2026-05-27

### Added

- TPC-H can now run against YDB column-store tables.

## [5.2.0] - 2026-05-26

### Added

- Live insert progress is now reported while data loads. ([#71](https://github.com/stroppy-io/stroppy/pull/71))
- A single TPC-C test can now drive multiple tool instances at once.
- k6 logger settings are now synced with the runner configuration.

### Changed

- Faster data generation through performance refactoring.
- YDB data ingestion, table partitioning, and index partitioning settings improved for better load performance.
- YDB now uses lazy transactions and parameter-based IN queries.
- Query arguments now go through dialect conversion, with YDB list parameters still normalized to typed slices.
- TPC-H finalize step is now dynamic.

### Fixed

- YDB now retries UNAVAILABLE errors instead of failing.

## [5.1.3] - 2026-05-20

### Fixed

- TPC-H scale-factor 1 queries now pass on YDB.
