# Workload authoring API

Stroppy workloads are ordinary Go packages. An author defines parameters and
steps, passes named functions or methods as actions, and owns their workload
state. The runtime provides execution, database operations, generation,
telemetry, and report data without exposing mutable engine objects.

## Supported packages and compatibility

Use the v6 module path and Go 1.27 or newer:

```go
import (
    "github.com/stroppy-io/stroppy/v6"
    "github.com/stroppy-io/stroppy/v6/pkg/bench"
    "github.com/stroppy-io/stroppy/v6/pkg/gen"
    "github.com/stroppy-io/stroppy/v6/pkg/report"
)
```

The supported authoring surface is:

- Root `stroppy`: `New`, `NewCatalog`, `Application.Name`, `Application.Run`,
  `Application.Execute`, `RunRequest`, `Main`, and `RegisteredMain`.
- `bench`: test descriptors, catalogs/discovery, `Def` subspaces, typed
  parameters, execution policies/options/results, worker-scoped `Bench` and
  `Database` operations, rows, transactions/retry, SQL loading/handles,
  typed metric declarations/handles, neutral logger, and report declarations.
  `RunTest`, `RunCatalog`, `RunOptions`, `MetricsConfig`, and `ReportOptions`
  support programmatic hosts.
- `bench/testkit`: database-free execution through noop or the repository-provided
  recording driver, with ordinary run inputs and reports.
- `record`: structured operation snapshots, typed values and explicit query replies.
  `Test.Source` optionally publishes an `fs.FS` for safe source ejection;
  `Test.SourcePackage` explicitly identifies a package-relative publication's
  original import root. See
  [author tooling](author-tooling.md).
- `gen`: general scalar/draw primitives, coordinate-based sources, `FromRows`
  and its options, schemas, rows, batches, and cursor/source interfaces.
- `report`: versioned run/report data and explicit history persistence. Use the
  standard `encoding/json` package to encode or decode report values.

Once the full v6 standalone-workload stack is released, this supported API stays
source-compatible across the remaining v6 minor releases. Breaking authoring
changes require the next major module version. New capabilities may be added;
interfaces intended for user implementation retain their existing method
contracts. Versioned report JSON has its own schema number; consumers must check
it and tolerate additive fields. Workload-owned contribution schemas are
independent of the run-envelope schema.

An exported identifier elsewhere in the repository is not automatically a
supported SDK. In particular, `cmd`, `internal`, `pkg/config`, concrete drivers,
`pkg/datagen`, built-in workload packages, and canonical benchmark ports are
implementation-facing. In `bench`, `DriverConfiguration`, `LoggerFromBackend`,
`ParseDriverType`, `DriverTypeNameOf`, and `ParseTxIsolation` are backend/CLI
adapters, not authoring contracts; they expose implementation types. Use
`DriverConfig`, `DriverTypeName`, `TxIsolationName`, and neutral operations
instead. Third-party driver plugins are separate future work.

All built-in workloads use the same author capabilities. Their asset packages
also register embedded files with the built-in catalog so `probe` and `eject`
can list them; that catalog metadata is not required to load SQL or run a custom
workload.

## A complete small workload

```go
package workload

import (
    "context"
    "github.com/stroppy-io/stroppy/v6/pkg/bench"
)

var Test = bench.Test{Name: "example/query", Define: define}

func init() { bench.Register(Test) }

func define(d *bench.Def) error {
    run := bench.RunParameters(&d.Param, bench.RunDefaults{Iterations: 10})
    d.Execution.Step("query", query, run.Policy())
    return d.Execution.Err()
}

func query(ctx context.Context, b *bench.Bench) error {
    return b.Exec(ctx, "SELECT :value", map[string]any{"value": b.Iteration()})
}
```

`Register` stores a descriptor value copy and returns it; declaration-time
registration is also valid. Explicit catalogs need no global registration:

```go
catalog, err := bench.NewCatalog(first.Test, second.Test)
application, err := stroppy.NewCatalog(catalog)
```

Registration does not create shared mutable run state. Create that state inside
`Define`, using ordinary Go structs, slices, and maps. `Bench.Worker()` is a
zero-based index within the current step. A worker retains its `Bench` across
that step's iterations; other steps and runs have separate framework scopes.
Shared workload state and synchronization remain the author's responsibility.

## Definition, observation, and immediate steps

The runtime first calls `Define` to resolve inputs and observe encountered
steps. It does not invoke step actions or connect to databases. After validation,
it calls `Define` again with the same parameter/environment snapshot and runs
selected actions synchronously at each `Execution.Step` call.

Ordinary Go outside an action runs on both replays. Keep external side effects
inside actions when they should happen only during execution. A description is
the normal input-resolved path, not an exhaustive graph of branches depending
on action results. Pass `Param`, `Execution`, `Drivers`, `Queries`, `Metrics`, or
`Report` to ordinary helpers as needed; no lifecycle interface or nested flow
callback is required.

```go
work := accountWork{rows: rows}
d.Execution.Step("create", work.create)
d.Execution.Step("load", work.load)
d.Execution.Step("transfer", work.transfer, bench.SharedIterations(4, 100))
d.Execution.Step("drop", work.drop, bench.Always(5*time.Second))
return d.Execution.Err()
```

A step without an execution policy runs once. Repeated steps are measured
automatically; `Measure()` also measures a once-only step. Options precede the
immediate execution, not a chained builder afterward.

`Step` returns a copied `Result` with `Status` and `Err`:

- `Observed`: description replay; no action was invoked.
- `Completed`: selected action(s) completed successfully.
- `CompletedWithErrors`: repeated work completed with terminal iteration errors.
- `Skipped`: operator filters disabled the reached step; no stopping error.
- `Blocked`: a previous stopping failure or cancellation prevented execution;
  the cause remains on `Execution.Err()`.
- `Failed` or `Canceled`: the reached step stopped the flow.

Linear definitions can ignore results and return `Execution.Err()` once. A
once-only action error, `Fatal(err)`, or parent cancellation stops normal later
steps. Ordinary repeated-action errors count failed iterations and let workers
continue; they do not produce a stopping error or a nonzero CLI exit status.
Use `RecordError` for a deliberately swallowed terminal failure, not for an
error also returned by the action. Logging alone does not count failures.

`--steps` and `--no-steps` remain ordinary filters, including for `Always`.
`Execution.Enabled(name)` permits input-dependent preflight work for selected
steps without executing or recording them. `Always(timeout)` gives a reached,
selected once-only action a detached context preserving parent values with an
explicit positive timeout. It does not register a future finalizer: early Go
returns must still reach cleanup, or arrange the call with `defer`. Framework
resource finalization always runs. Cleanup errors preserve earlier causes.

## Execution graphs and modes

`Execution.Graph` adds declarative orchestration without changing `Step` or
`WorkerStep`. Nodes reuse ordinary actions, initializers, and step options.
Declaring a node does not run it; `Graph.Run` resolves a mode, validates its
selected dependencies, then waits for all started work and owned cleanup.

```go
g := d.Execution.Graph("example")
create := g.Node("create", work.create)
load := g.Node("load", work.load).AfterSuccess(create)
queries := g.WorkerNode("queries", work.initialize,
    bench.OncePerWorker(4), bench.RetainSession()).AfterSuccess(load)
refresh := g.WorkerNode("refresh", work.initializeRefresh,
    bench.OncePerWorker(1), bench.RetainSession()).AfterSuccess(load)
g.Measure("throughput", queries, refresh)
g.Node("cleanup", work.drop).Finally(5*time.Second, queries, refresh)
g.Mode("full", "Load and run queries with refresh", queries, refresh)
return g.Run("full")
```

Modes select shared nodes and their hard prerequisites. `Group` namespaces an
ordinary declaration helper and returns its node references for composition.
Instantiate the same helper under different group names to reuse a phase more
than once. Group names do not create workers or duplicate metric counters.

Dependency semantics are explicit:

- `AfterSuccess`: require clean completion, not `CompletedWithErrors`.
- `AfterCompletion`: wait for the predecessor to finish, even with ordinary
  errors. This does not ignore graph cancellation or a fatal failure.
- `AfterStarted`: wait until the predecessor begins its action window.
- `AfterReady`: wait for successful worker initialization, or for every worker's
  `Bench.Ready()` when the producer declares `SignalsReady()`. Explicit readiness
  is action-only; calls during initialization or after the action window fail.
- `After`: order work when selected, but permit an excluded predecessor. This
  supports existing-data workflows; it is not a data-validity prerequisite.

`Sequence` connects consecutive nodes with success dependencies. Nodes without a
dependency can run concurrently. `Join(name, nodes...)` creates a success barrier
without a worker, database action, or synthetic progress weight. Joins accept entry
dependencies, not action-only dependencies. A graph rejects cycles, cross-graph handles,
conflicting session use, missing selected prerequisites, and unavailable modes
before any graph action runs. Its execution topology must match observation.
Readiness that a producer never publishes fails instead of leaving waiters behind.

`RunAfterReady` and `RunAfterSuccess` gate only actions, after the node initializes.
Use reciprocal `RunAfterReady` dependencies to initialize both query and refresh
workers before either action window starts. A node may initialize before RF1,
then use `RunAfterSuccess(rf1)` to delay its queries until RF1 completes. Lifecycle
validation distinguishes initialization from action waits, rejecting real deadlocks
without rejecting these startup barriers. Retained connections count from
initialization through node completion, including action-barrier waits.

Ordinary action failure blocks hard dependents; unrelated work and explicit
completion-dependent diagnostics can finish. `Fatal`, parent cancellation, and
panics cancel running work, join it, and retain their error or panic semantics.
Repeated-policy iteration errors keep their existing continuation behavior.

`Finally(timeout, owners...)` runs once after entered owners have joined, using a
bounded detached cleanup context. It is resource cleanup, not an optional filtered
phase. Existing `Always(timeout)` remains a filterable once-only action. `While`
assigns a long-lived auxiliary node to foreground work: owner completion cancels
that auxiliary, and graph completion still waits for it. Finite required refresh
work should be an ordinary node, not `While`, so query completion never discards
unfinished writes. Actions must honor their contexts; the framework cannot join
arbitrary goroutines created outside its declared work.

Each node owns its workers, initialization, sessions, policy, errors, and native
measurement window. `Graph.Session` plus `NodeRef.UseSession` retains one connection
across explicitly ordered single-worker nodes. Concurrent borrowers are rejected;
node-local cursors, transactions, and prepared statements are cleaned up before the
next borrower, and the connection closes after its final selected user.
`RetainSession()` declares and opens one retained connection per worker before
its action window. Graph preflight checks the maximum overlapping declared demand
against configured limits, then verifies the actual driver capacity before graph
actions. Declare retained usage in initializers too; arbitrary undeclared session
acquisition cannot be inferred from Go closures.
Note that a graph-owned session remains reserved between its sequential borrowers.

`Before` runs once after initialization, immediately before action execution.
`AfterResult` receives the joined node outcome. These execution-only boundaries
support workload-owned measurement state without adding fake database actions.
`Graph.Measure` reports the enclosing action window of its named participants;
it does not add their counters again. Exact workload-specific submission/commit
intervals remain separate. Sequential graphs retain per-step connection-pool
counters. Graphs with overlapping work use one common pool scope rather than
attributing the same wait delta to overlapping nodes.

Use `DescribeGraphs` or `Catalog.DescribeGraphs` for copied topology and mode
availability. Resolved probe JSON includes `graphs`; saved run reports carry the
versioned `stroppy.execution_graphs` contribution. Call `Run.ExecutionGraphs()` to
decode node outcomes, dependency events, policies, timing offsets, and measurement
participants without changing the existing `Run` struct. A group path can be selected with `--steps` or `--no-steps` using
its prefix. Filters never silently restore an excluded destructive prerequisite.

## Live activity and progress

The engine publishes one `progress_ratio` gauge in `[0,1]` for generic UIs.
It is a best-effort work estimate, not an ETA: selected phases have equal weights,
and the active phase uses its duration budget, finished iterations, or native
work fraction. Unknown work advances at phase completion. The estimate never
moves backward and stays below 100% until the run, drain, and cleanup complete.
Failed or canceled runs retain their last estimate; completion with errors keeps
its distinct status even at 100%. Runtime-dependent branches can make the phase
plan approximate. No executor, retry, or throughput window changes.

Long-running work logs an update every ten seconds. Activities also log at start,
with subsequent activity changes limited to once per second. `probe` and selected
workload help describe the policy-derived basis; query and load totals may only
become known during execution.

Authors can report native work within the current invocation:

```go
total := float64(len(queries))
for index, query := range queries {
    b.Progress(ctx, bench.ProgressUpdate{
        Activity: query.Name, Unit: "queries", Current: float64(index), Total: &total,
    })
    err := execute(ctx, query)
    b.Progress(ctx, bench.ProgressUpdate{
        Activity: query.Name, Unit: "queries", Current: float64(index + 1), Total: &total,
    })
    if err != nil {
        return err
    }
}
```

Report finished work, not only successes. `Total: nil` means unknown; zero remains
an explicit zero total and does not define a source ratio. Each worker owns its
activity, so concurrent streams do not overwrite each other. Report the inner
schedule afresh for every invocation; the execution policy owns the outer budget.
Single-worker fixed-size schedules expose the repeated total. If observed invocation
totals vary or become unknown, the native completed count remains cumulative but
the projected total is omitted.
`Activity` and `Unit` are bounded identifiers (ASCII letters, digits, `_./-`, up to
96 characters). Never include SQL, arguments, credentials, or connection details.

`progress_current`, optional `progress_total` and `progress_source_ratio`, and
`progress_activity_elapsed_seconds` retain `step`, `worker`, `activity`, and `unit`.
`progress_activity_active` distinguishes running work from a retained finished
activity; finished workers' activity clocks freeze. Native sources are not summed
across workers or units in reports or SDK aggregate snapshots; report contributors
can read labeled values from `ReportContext.Series`. Run and step elapsed time
have separate gauges. Lifecycle counts use `progress_events_total`;
event labels do not create historical variants of state gauges. The additive
`progress` report object preserves the final estimate, outcome, and native sources;
OTLP and optional metric capture collect the same live state. Existing insert
progress metrics remain unchanged; new load progress uses confirmed writes.

## Dedicated sessions and prepared statements

`Execution.WorkerStep(name, initialize, options...)` accepts a
`func(context.Context, *Bench) (bench.Action, error)`. The initializer runs once
per step-worker and returns the repeated action, whose closure owns ordinary Go
state. Observation and filtered steps never invoke the initializer.

All initializers must succeed before the iteration/duration budget and native
throughput window start. Initialization has a 30-second deadline; actions must
honor their contexts. Initialization failures stop the step and close resources
already acquired by any worker. Reports record `startup_seconds` separately
from `measurement_seconds`. Session cleanup runs after drain and before the
step returns, outside the native measurement window.

```go
d.Execution.WorkerStep("read", func(ctx context.Context, b *bench.Bench) (bench.Action, error) {
    session, err := b.Session(ctx)
    if err != nil {
        return nil, err
    }
    statement, err := session.Prepare(ctx, bench.QueryHandle{
        Name: "account/read",
        Text: "SELECT balance FROM account WHERE id = :id",
    })
    if err != nil {
        return nil, err
    }
    return func(ctx context.Context, b *bench.Bench) error {
        return b.LogicalOperation(func() error {
            return session.BeginTx(ctx, bench.BeginOpts{
                Name: "read", Isolation: bench.IsoReadCommitted,
            }, func(tx *bench.Tx) error {
                _, err := tx.QueryRowPrepared(ctx, statement, map[string]any{"id": int64(1)})
                return err
            })
        })
    }, nil
}, bench.SharedIterations(4, 100))
```

`b.Session(ctx)` retains one physical connection per step-worker/database.
Repeated calls return the same open session, including calls through newly
created `b.Database(ref)` facades. `Use(ref)` selects the default database for
both ordinary operations and session acquisition. Existing `Bench` calls remain
pooled; acquiring a session does not redirect `b.Exec` or `b.Begin`.

PostgreSQL, MySQL, YDB, and Picodata support this contract. Picodata sessions
reject transactions; YDB sessions use serializable or default transactions.
Recording captures `session_open`,
`prepare`, prepared `query`, `statement_close`, and `session_close`, with session,
statement, query-name, and transaction identities. Other drivers return
`ErrSessionUnsupported`; there is no ordinary-query fallback. Session support on
other engines sharing these driver implementations is not independently certified.

A dedicated session holds a pool connection throughout its worker lifetime.
Known pool limits below the step's worker count fail with `ErrSessionCapacity`;
acquisition is also bounded by 30 seconds and the caller's earlier deadline.
Configure enough connections for all participating workers. Pooled operations
issued while every connection is pinned still need spare pool capacity.

`Session` offers ordinary query/read operations, `Prepare`, same-session `Begin`
and `BeginTx`, and `Close(ctx)`. `Prepared` offers `Exec`, `Query`, `QueryRow`,
`QueryValue[T]`, `QueryValues[T]`, `RawRow`, `RawRows`, `Identity`, and `Close(ctx)`.
Transaction read/execution methods have corresponding `*Prepared` forms taking
that session's prepared handle. Commit/rollback ends only the transaction;
prepared handles survive. Transactions cannot use another session's statements.
Direct session/prepared execution while a transaction is active returns
`ErrSessionTransaction`; execute through the transaction handle instead. Session
transactions reject `none` and `conn` isolation rather than inventing a boundary.

Arguments, row ownership, per-statement deadlines, error classification, and
exactly-once query metrics match ordinary queries. Preparation and close do not
count as executed queries. One streaming cursor may be open per session; close
or exhaust it before another operation. Transaction finalization closes remaining
SDK cursors and preserves their errors. Use `LogicalOperation` for successful
logical transaction throughput; `BeginTx` itself does not enable retries.

Explicit close is idempotent. Runtime cleanup also closes cursors, rolls back any
unfinished transaction, closes statements, and releases the connection, including
partial initialization, failure, cancellation, and panic. Do not defer session
close inside the initializer: its returned action still needs the session.
These handles belong to one worker; do not share them between concurrent actions.

A lost connection invalidates the session and its statements with
`ErrSessionInvalidated`; failed writes are never automatically replayed. Close
the old session, call `b.Session(ctx)` again, restore any session state, and
prepare new handles. Timeouts do not necessarily lose a connection: PostgreSQL
may preserve it, while client-canceled MySQL queries discard it. MySQL's fixed
server timeout hint is applied when preparing eligible SELECT statements.
Prepared support does not establish identical wire traffic to another driver or
workload; compare transport behavior before claiming scheduler-only overhead.

See [`examples/authoring/prepared.go`](../examples/authoring/prepared.go) for a
complete counter workload with per-worker state, validation, and schema cleanup.

## Policies and drain

```go
power := bench.SharedIterations(4, 100) // 100 total, not 100 per worker
throughput := bench.ConstantWorkers(4, time.Minute, bench.DrainTimeout(5*time.Second))
policy := bench.SelectExecutor(mode, power, throughput)
```

Constructors validate immediately and panic with `*bench.ValidationError` on
invalid input. `TrySharedIterations` and `TryConstantWorkers` return an error
for callers wanting checked construction. `SelectExecutor` selects already-valid
policies; all candidates are eagerly constructed. Missing/duplicate modes,
unknown selection strings, and explicitly passed zero policies are invalid.
Plain Go selection or a fixed policy is equally supported.

`bench.OncePerWorker(workers)` executes one action on each worker, with no shared
iteration allocation. It reports `per-worker-iterations` and a total iteration
budget equal to the worker count; this is useful when every worker owns a distinct
finite query stream. It also works with `Execution.WorkerStep` initialization.

Timed policies stop starting actions when duration expires. Active actions can
finish during the explicit drain. `DrainNoTimeout` waits without a grace limit;
`DrainHalfMinuteTimeout` allows 30 seconds; `DrainTimeout(0)` cancels immediately
at duration expiry. Grace expiry cancels remaining action contexts and joins
workers; context-ignoring native code cannot be forcibly terminated. Actions
should honor context and return cancellation. Drain-interrupted invocations
are failed iterations, not a run-stopping error solely from normal drain expiry.
Parent cancellation/deadline propagates immediately regardless of drain.

`RunParameters` is optional convenience over individual declarations, not an
implicitly injected registry. Its standard settings are `executor`, `vus`,
`iterations`, `duration`, `drain-timeout`, and `query-timeout`. Omitted helper
defaults are one worker, one iteration, one minute duration, and 30-second drain.
`drain-timeout=none` chooses unlimited drain. Workloads may expose fewer or
different parameters and choose policies directly.

## Typed parameters and discovery

```go
rows, info := d.Param.Int64("rows", 100, "Rows to load.", bench.Min(int64(1)))
scale, _ := d.Param.Int("scale-factor", 1, "Warehouse count.", bench.Aliases("warehouses"), bench.Min(1))
```

Methods return ordinary values plus `ParamInfo` provenance. Available types:
`String`, `Bool`, `Int`, `Int64`, `Uint64`, `Float64`, and `Duration`. Matching
`*Var` methods write destinations; generic `Declare[T]` and `Var[T]` use the same
resolver. `info.Explicit()` distinguishes a supplied input from a default.

Canonical lower-case kebab names project to `--scale-factor`, `SCALE_FACTOR`,
and config `scaleFactor`. Parameter aliases project to all three channels too.
Source precedence is typed CLI > process environment > matching typed config
(`run` or `params`) > declared default. Within a channel, canonical spelling wins,
then aliases in declaration order. Malformed winning input fails immediately;
it never falls back to a lower-priority source.

Optional `Min`, `Max`, and `OneOf` constraints apply to defaults and supplied
values. `Secret()` masks a parameter's resolved value as `<redacted>` in
reports and probe output while returning the original value to the workload.
Cross-parameter checks are ordinary Go. Invalid names, duplicate
projections, nil destinations/options, and unknown supplied CLI/config keys
fail before actions. Unrelated environment variables are ignored. Boolean CLI
values are explicit, e.g. `--validate=false`. There is no `-e` or config `env`
compatibility layer and no duration-based executor inference.

`DescribeTest`, `Catalog.Describe`, and `DescribeAll` discover declared defaults
without ambient input. `d.Param.Discovering()` is true only during this discovery.
Declare conditional parameters when discovering or when their feature is active;
otherwise the runtime rejects their CLI/config keys and ignores their environment
variables. `Catalog.Resolve` adds values, sources, and winning
spellings under supplied input; `ResolveRun` also applies step selection for
input-dependent preflight. Neither runs actions. CLI equivalents:

```bash
stroppy run tpcc/tx --help
stroppy probe tpcc/tx -o json
stroppy probe tpcc/tx --resolved --scale-factor 2 -d noop -o json
```

Descriptions include aliases, constraints, derived-default descriptions,
encountered steps, finite metric schemas, and secret-free named driver facts.
Resolved probe uses run input parsing/configuration but never opens a driver.
Do not put secrets in workload parameters or report metadata.

## Databases, SQL, and owned reads

Default `Bench` operations need no driver declaration. Declare references for
soft defaults or multiple databases:

```go
primary := d.Drivers.Declare("primary", bench.DriverConfig{Kind: bench.DriverPostgres})
secondary := d.Drivers.Declare("secondary", bench.DriverConfig{Kind: bench.DriverMySQL})
d.Execution.Step("compare", work.compare, policy, bench.Use(primary))
```

Inside the action, `b.Exec`, `b.QueryValue[T]`, `b.Insert`, and `b.Transaction`
use the step-selected database. `b.Database(secondary)` returns another neutral
facade. References belong to the current definition replay. Use `Kind()` and
`SupportsInsert()` for ordinary Go capability checks. Operator configuration
overrides authored soft defaults. `DriverConfig` supports neutral kind, URL,
insertion fallback, bulk size, backend tuning, and optional authentication/TLS
fields; credentials are not included in driver discovery or reports. Named and
default databases use native insertion when no fallback is configured.

CLI uses `-d`/`-D` for the default and `-dprimary`/`-Dprimary` for named drivers.
Config uses driver names, with `"default"` for the default database. Numeric
identities are no longer the workload-authoring convention.

`Exec(ctx, text, args)` and reads are distinct. `:name` placeholders and reusable
`map[string]any` arguments remain backend-neutral. Optional `QueryHandle`,
`SQL.Lookup`, and `SQL.Require` add identity/required-query checks, not an ORM.
`Queries.Load(fs, filename)` searches cwd, `~/.stroppy`, then the supplied
workload-owned `fs.FS`. `Queries.Override(filename)` is explicit local-only and
errors if missing. Route dialect filenames with ordinary Go. Use `fs.ReadFile`
for ordinary JSON assets; no built-in asset registry import is required.

```go
count, err := b.QueryValue[int64](ctx, "SELECT count(*) FROM account", nil)
accounts, err := b.QueryValues[Account](ctx, "SELECT id, balance FROM account", nil)
```

Scalars require one result column. Shallow structs map exported fields using
`db:"column"` tags or lower-case field names. Missing/ambiguous mapped columns,
nonnullable SQL NULL, overflow, fractional-to-integer conversion, and incompatible
types are errors. Pointers express nullable fields. Extra result columns may be
ignored for struct reads. `QueryValue` returns the first row or `ErrNoRows`;
`QueryValues` returns an empty slice for no rows and collects all results, so use
streaming `Query`/`Rows` for large result sets. Returned common values own their
bytes. Cursor row views last until advance/close; call `Copy` for retention.
`RawRow`/`RawRows` are advanced positional reads for heterogeneous query suites;
`RawRow` preserves nil/no-error on absence rather than generic `ErrNoRows`.

## Transactions and retry

```go
err := b.Transaction(ctx, bench.TransactionOptions{
    Name: "transfer",
    Isolation: bench.IsoReadCommitted,
    Retry: bench.RetryOptions{MaxAttempts: 3},
}, transfer.run)
```

The managed body receives `(context.Context, *bench.Tx)`. Nil commits; error
rolls back; optional retry reruns the whole body. Construct random arguments
outside the body when retries must preserve them. Manual `Begin`, `Commit`, and
`Rollback` remain available, including existing `none`/`conn` modes. Rollback
failure retains the original error; expected rollback is successful only after
rollback is confirmed.

Explicit isolation levels retain the same meaning across drivers and pooled or
dedicated sessions; `db_default` uses the connection's current default without
changing it. MySQL reads each new physical connection's session isolation once
and omits the per-transaction `SET` only when the requested level matches that
known default. Different levels retain transaction-scoped overrides. Ordinary
DML, SQL comments, and stored-procedure calls preserve that knowledge, including
prepared execution. Visible isolation-setting statements, RESET, and dynamic
EXECUTE disable the fast path for the connection. Detection is conservative and
can also match those tokens in comments or data. Later explicit transactions
then use the original per-transaction SET without any isolation refresh query;
`db_default` is still passed through unchanged. Reconnects read their own default.
Unrecognized session isolation values disable the optimization, not the
connection; explicit transaction levels still reach the backend unchanged.

Workload stored procedures, functions, and triggers must not change session or
next-transaction isolation. Their side effects are hidden inside otherwise
ordinary CALL/SELECT/DML and cannot be inferred from the submitted SQL. Change
isolation through visible SET statements or transaction options instead. This
requirement preserves the fast path without probing after every operation.

Driver-wide defaults are configured under `transactions`:

```json
{"transactions":{"defaultIsolation":"read_committed","foldBegin":true}}
```

Use `-D transactions.defaultIsolation=read_committed` and
`-D transactions.foldBegin=false` on the CLI. The SDK exposes the same fields in
`bench.DriverConfig.Transactions`. Defaults apply to every new physical
connection, including replacements. Built-in transactional workloads resolve
explicit `--tx-isolation`, then this driver default, then their backend fallback.
Explicit transaction isolation overrides the default for that transaction only.
Custom workloads can use `DriverRef.ResolveIsolation(override, fallback)` for the
same precedence. Supported default names are `db_default`,
`read_uncommitted`, `read_committed`, `repeatable_read`, and `serializable`;
backend restrictions still apply.

`foldBegin` defaults to true. PostgreSQL-compatible drivers batch `BEGIN` and
the first query; MySQL sends transaction settings, `START TRANSACTION`, and the
first query in one command. No server transaction starts for an unused handle.
Disable folding for eager error timing. MySQL uses safe driver parameter
interpolation and enables multi-statements when folding; the first execution of
an explicitly prepared statement uses its parameterized SQL text, then later
executions reuse the prepared statement. If interpolation cannot handle the
parameters, execution falls back to an eager start and the prepared statement.
Unsafe interpolation collations keep a non-interpolating, eager connection path.
PostgreSQL prepared statements with `simple_protocol` also use an eager start
before prepared execution. YDB uses its native lazy-transaction option. Picodata
continues to reject driver-managed transactions.

`b.Routine(ctx, bench.BeginOpts{Name: "payment", Isolation: bench.IsoSerializable},
query, arguments)` executes one self-contained server-owned atomic routine.
PostgreSQL-compatible functions use the invocation's implicit transaction. MySQL
procedures must own `START TRANSACTION`, `COMMIT`, and an exception handler that
rolls back and rethrows. TPC-B/TPC-C's built-in procedures follow this contract;
recreate their MySQL procedures before reusing a database created by an older
binary. Atomic MySQL procedures use `_atomic` names, so stale definitions
fail explicitly instead of silently running without a transaction. Custom SQL
overrides must follow the same contract.

`rows, err := b.RoutineRows(ctx, options, query, arguments)` follows the same
atomic contract and returns `[][]any` only after the complete invocation succeeds.
PostgreSQL and MySQL collect the result before releasing the connection; a late
server error, cancellation, or unknown commit outcome returns no rows. Drivers
without a server-owned routine path use a managed transaction. An atomic-routine
driver that cannot return results is rejected rather than invoked twice.

PostgreSQL, CockroachDB, and YugabyteDB routines share the main connection pool
and its configured connection limit. Explicit routine isolation is applied to
the acquired physical connection and cached there; repeated invocations at the
same level send only the SELECT. Switching levels adds isolation setup traffic.
Before a connection returns to ordinary queries or dedicated sessions, its
pre-routine session default is restored. Visible session changes therefore do
not override an explicit routine level or leak routine overrides into ordinary
work. Routine functions must preserve session isolation, as described above.
MySQL explicit routine levels retain dedicated, lazily initialized pools, each
with the configured pool limit; warmed invocations send only the CALL. The
driver drains the complete invocation response before reporting success.
Unconfirmed outcomes require idempotency before retry, even when a joined error
also contains a retryable fact. Confirmed ends increment
transaction commit/rollback series; unknown outcomes and pre-invocation setup
failures use separate `tx_action` values (`unknown`, `setup_error`) in duration
and error metrics without incrementing rollback transaction counts.

Backend classification returns neutral `ErrorFacts`; workload policies choose
actions and retry budget. Zero/default attempts mean one attempt, not automatic
retry. Serialization, deadlock, lock timeout, and unconditional transient facts
follow the default transaction policy when retries are enabled. Conditional
transient retries need explicit idempotency; unknown facts fail instead of
blindly retrying uncertain outcomes. Backoff honors cancellation. Scheduled
retries have separate metrics and do not count failed iterations if they succeed.
`Retry0` and `TxRetryPolicy` also support procedure/grouped operations.

`unique_violation` identifies duplicate primary/unique keys; `constraint_violation`
identifies foreign-key, not-null, and check failures. Neither retries by default
or implies a broken workload: reused data or conflicting clients can also cause
them. A terminal error fails the iteration while the VU continues under the
existing continuation policy.

Terminal-error groups retain their first representative `sample` and native
backend `code` in saved reports and the text summary. Samples are capped at 512
UTF-8 bytes, remove configured credentials, quoted values, recognized SQL and
argument suffixes, and omit PostgreSQL detail/context fields. SQL recognition
covers SELECT, INSERT/REPLACE INTO, UPDATE ... SET, DELETE FROM, CALL,
CREATE/ALTER/DROP TABLE, and WITH ... AS. If credential redaction overlaps a
recognized SQL-bearing message, the entire sample is omitted. This is not a SQL
parser or a general data-loss-prevention boundary. Samples are diagnostic, not
metric labels; group cardinality remains bounded. Arbitrary unquoted application
error text can still contain authored data: do not put secrets in errors.

Managed transactions count one logical success across retries. Use
`LogicalOperation` for a procedure or custom grouped operation; nested managed
transactions do not double-count. A logical success is not a TPC compliance score.

## Loading and generation

```go
source := gen.FromRows(rows, accountRow, gen.BatchRows(64), gen.MaxBytes(4096))
result, err := b.Insert(ctx, "account", source,
    bench.InsertMethod(bench.InsertPlainBulk), bench.LoadWorkers(4))
```

`accountRow(index uint64) (Account, error)` is an ordinary named function.
`FromRows` derives columns from a shallow struct and fills reusable typed batches.
It supports signed integers, floats, booleans, timestamps, strings, bytes, and
nullable pointers to supported fields. Variable-width fields have a bounded
per-column batch budget (4096 bytes per row by default); excess data is an error.
It does not promise zero allocations for arbitrary author callbacks. Advanced
`BatchSource`/`Cursor`/`Row` sources remain available for stateful or variable
cardinality algorithms.

Insert returns neutral row/elapsed measurements and emits progress/metrics.
An explicit insertion method overrides configured fallback; unsupported methods
fail rather than silently substituting. Current backend partitioning/pooling
is preserved.

General `gen.Root`, `Domain`, `Field`, `Draw`, `Permute`, and `SplitMix64` remain
available. The author chooses the seed; zero is deterministic, not an implicit
random keyword. Coordinates can make row data independent of worker/batch
partitioning, not guarantee identical runtime interleaving. TPC-H/TPC-DS canonical
adapters, distributions, and ports belong to their workload packages, outside
the general SDK compatibility promise.

## Telemetry, final reports, and logging

Declare typed counters, histograms, gauges, and rates through `d.Metrics`:

```go
counter := d.Metrics.Counter("requests", bench.LabelValues("database", "primary", "secondary"))
latency := d.Metrics.Histogram("latency", bench.Unit("s"), bench.Bounds(.001, .01, .1, 1))
```

Record with explicit action context: `Add`, `Record`, or `Set`. Labels must use
finite declared keys/values; unknown/missing labels and nonfinite numbers fail.
The framework owns `step` and reserves `stroppy.internal.metric_writer` for
private aggregation; the latter never appears in exported metric dimensions.
The metric pipeline also has a bounded series capacity; choose small dimensions
instead of row IDs or unbounded values.
Database operations and logical transactions already emit automatic telemetry.
Framework metric names, including native throughput and iteration/error counters,
are reserved and rejected during observation. Rate instruments also reserve their
`_events_total` and `_true_total` names against other declarations.

Each measured step has its own elapsed window, including actual drain time.
`measurement_seconds`, successful logical transaction totals, and native rates
share that window. Once-only setup/cleanup are excluded unless explicitly
measured. Prefer per-step series when multiple measured steps exist.

`d.Report.Contribute(kind, schema, builder)` receives an independently copied
final snapshot after framework teardown and final collection. It includes metric
aggregates/label series, reached step outcomes, measurement windows, and run
status. `Put` encodes/copies a directly computed payload. `Render` writes human
output from that finalized payload through an explicit writer. Contribution
errors are represented in their workload-report entry; they do not conceal the
run's original failure. `Metadata` attaches non-secret string metadata.

`NoReport` skips builders and payload encoding, not metrics/error accounting.
Direct `Application.Run` returns data without writing history. CLI `Execute` and
`Main` retain history/export behavior. See [Run reports](run-reports.md).

`b.Log` is a neutral structured logger with Debug/Info/Warn/Error methods and
fields, not process-exiting Fatal/Panic methods. The current telemetry/logging
backend stays internal to normal authoring.

Application/run/discovery boundaries convert recognized `ValidationError` panics
into errors after joining workers and cleaning framework resources. Arbitrary
user panics are rethrown after cleanup. Only `Main`/`RegisteredMain` own signals
and `os.Exit`; programmatic hosts own their context and process lifecycle.

## Migrating pre-stabilization workloads

- Replace `Factory`/`Workload` lifecycle implementations with a `Test` value and
  `Define(*Def)`. Register the descriptor, not a constructor. Create fresh mutable
  state in `Define`.
- Move Setup/Iterate/Teardown work into explicit immediate steps. Give repeated
  work an explicit policy; use `Always(timeout)` only for reached cleanup.
- Replace parameter handles with returned values and `ParamInfo`; use typed flags,
  process environment, and typed `run`/`params` config. Remove `-e`, config `env`,
  and duration-inferred executor selection.
- Replace numeric driver identities with names and `DriverRef`/`Database`.
  Default config key is `"default"`; use `-dsecondary`, not `-d1`.
- Replace backend requests/raw configuration access with `Insert`, neutral
  configuration and capability facts. Use `QueryValue[T]`/`QueryValues[T]` or
  explicit cursor/positional reads instead of untyped common-read casts.
- Declare metrics under `d.Metrics` and record using action context. Use final
  report contributors/renderers instead of global output or mutable engine state.
- Raise the compiler floor to Go 1.27 for concrete generic methods and check
  run-report schema 3.

See [runnable examples](../examples/authoring/README.md) and
[standalone/catalog workflows](standalone-workloads.md). The detailed design
ledger is [workload-authoring-api-design.md](workload-authoring-api-design.md).
