# Durable load recovery

TPC-C and TPC-H support opt-in load recovery on PostgreSQL, CockroachDB, and
MySQL. The target database stores the manifest and committed source ranges in
`stroppy_meta`. Ordinary loading without `--load-id` keeps its existing behavior,
but TPC-C transaction traffic and TPC-H refresh traffic still check for a durable
activation fence. Pass `--load-recovery=false` to disable durable load recovery
and that fence when the target does not keep metadata rows, such as pg-noop. The
flag cannot be combined with `--load-id` or `--resume-load`. Use it only on
targets verified not to hold durable datasets: opted-out traffic neither checks
load readiness nor marks an existing durable dataset active, so a later resume
can pass its state check on data already modified by traffic.

## Start and resume

Start on an empty target, with a stable load identity:

```bash
stroppy run tpcc/tx -d pg -D url=postgres://... \
  --load-id population-a --load-workers 8 \
  --steps create_schema,load_data,create_indexes,create_foreign_keys,analyze,validate_population
```

After an interruption, repeat the same generation parameters and load ID with
`--resume-load`. Worker count and retry attempts may change:

```bash
stroppy run tpcc/tx -d pg -D url=postgres://... \
  --load-id population-a --resume-load true --load-workers 4 \
  --steps load_data,create_indexes,create_foreign_keys,analyze,validate_population
```

TPC-H uses the same flags. Its finalization steps are `create_indexes,analyze`.
Schema drop is disabled whenever a load ID is present. Resume also skips schema
and procedure creation. If the initial schema creation itself fails before the
manifest exists, inspect and repair that schema explicitly; the loader does not
adopt partially created targets.

`--load-chunk-units` defaults to 10000 source entities per recovery transaction.
It is independent of `bulkSize`, which controls generation/SQL buffers. An entity
may emit several rows. Chunk boundaries remain fixed across resumed invocations;
use the original chunk size. Smaller chunks bound lost work but add commit and
metadata overhead. `--load-retry-attempts` defaults to three total attempts per
recovery transaction, with cancellation-aware backoff for contention failures.

## Safety contract

Each chunk inserts its uniquely keyed checkpoint and all target rows in one
transaction. A checkpoint becomes visible only with its data. A retry starts by
reading the checkpoint; if a prior commit is still unresolved, checkpoint-key
arbitration occurs before any data is replayed. Exhausted attempts stop loading
and retain committed work for operator-invoked resume. Database errors and retry
attempts remain visible.

The manifest pins generator identity, generation parameters, source ranges,
original load date, schema/table identities, exact finalization statements, and chunk size.
Changing these inputs refuses continuation. Changing worker count does not change
the generated dataset. `insert_rows_total` counts newly inserted rows;
`load_recovered_rows_total` counts rows retained from committed checkpoints.

Existing data without compatible metadata is unknown, not resumable. Counts,
maximum keys, duplicate-key suppression, and implicit upserts are not recovery
proof. Do not delete or edit `stroppy_meta` to force a resume. No credentials are
stored there.

TPC-C supports appending disjoint warehouse ranges using distinct load IDs and
`--warehouse-start`. Skip schema recreation for appends and set `--load-items=false`.
The shared item table must have a compatible completed durable load; arbitrary
preexisting item rows are not adopted. Installed indexes and foreign keys remain
in place. Finalization verifies existing supported definitions before reusing
them.

Compatible processes may resume the same load concurrently: unique chunk records
arbitrate ownership. Overlapping incompatible loads are rejected. Concurrent
finalization retries duplicate index creation for a bounded window until the
other process's schema change completes; if the competing index remains invalid
through the window, the original duplicate error is returned. Tables execute in
workload dependency order; completed parent work survives child failures.

Datasets become ready only after required finalization. Unless
`--load-recovery=false` is passed, TPC-C transaction traffic and TPC-H refresh
traffic mark owned datasets active, even when the traffic run omits `--load-id`.
Initial-population replay is refused afterward. Ordinary
external SQL writers are not tracked: keep unfinished datasets exclusive to the
loader and do not mutate target data or schema while loading/resuming. Arbitrary
external corruption is not repaired.

## Backend requirements and limits

- PostgreSQL recovery requires logged target tables. `--pg-unlogged` is rejected.
  Native COPY, plain query, bulk, and columnar insert methods are supported.
- CockroachDB uses explicit transactions around COPY and checkpoints. Recovery
  does not depend on implicit COPY batch-commit settings.
- MySQL requires InnoDB targets and metadata, plus `PROCESS` privilege to inspect
  `information_schema.INNODB_TABLES` durable table IDs. The traffic account also
  needs `PROCESS` and read/update access to `stroppy_meta` when activating a durable
  dataset, even without `--load-id`. A role with insufficient metadata access fails
  with a hint to grant access or verify `stroppy_meta` exists. A confirmed absent
  metadata table does not require recovery privileges. Native/bulk and plain-query methods are
  supported; columnar is not. ASCII database names, including escaped punctuation
  and reserved names, are supported; non-ASCII cased identifiers are refused.
- Picodata, YDB, YugabyteDB, TiDB, CSV, noop, recording, and MPP recovery are not
  supported. Selecting recovery fails explicitly rather than weakening guarantees.
- Finalization supports the built-in simple secondary indexes, single-column
  foreign keys where supported, and analyze statements. Custom finalization SQL
  must fit those verifiable shapes or fails explicitly.

A fully complete load can be resumed without reinserting its chunks. A dataset
modified by transaction traffic must be used as an existing database, not resumed
as an initial population. Traffic run with `--load-recovery=false` leaves no
activation record, so do not resume a durable load after such traffic.
