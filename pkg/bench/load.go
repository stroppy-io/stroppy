package bench

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sync/atomic"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/stroppy-io/stroppy/v6/pkg/driver"
	"github.com/stroppy-io/stroppy/v6/pkg/gen"
)

var ErrLoadRecovery = errors.New("durable load recovery")

const (
	defaultLoadChunkUnits = 10000
	defaultLoadAttempts   = 3
	loadSecondsPerDay     = 86400
)

type LoadOptions struct {
	ID          string
	Resume      bool
	Disabled    bool
	ChunkUnits  int
	MaxAttempts int
}

func LoadParameters(p *ParamDeclarations) LoadOptions {
	var o LoadOptions

	o.ID, _ = p.String("load-id", "", "Durable load identity; empty disables load recovery.")
	o.Resume, _ = p.Bool("resume-load", false, "Continue the existing load-id without recreating tables.")
	enabled, _ := p.Bool("load-recovery", true,
		"Check durable load metadata for recovery and the activation fence; false skips those checks.")
	o.Disabled = !enabled
	o.ChunkUnits, _ = p.Int("load-chunk-units", defaultLoadChunkUnits,
		"Source units committed per recovery transaction.", Min(1))
	o.MaxAttempts, _ = p.Int("load-retry-attempts", defaultLoadAttempts,
		"Maximum attempts per recovery transaction.", Min(1))

	return o
}

func (o LoadOptions) Validate() error {
	if o.Disabled && (o.ID != "" || o.Resume) {
		return fmt.Errorf("%w: load-recovery=false cannot be combined with load-id or resume-load", ErrLoadRecovery)
	}

	if o.Disabled {
		return nil
	}

	if o.Resume && o.ID == "" {
		return fmt.Errorf("%w: resume-load requires load-id", ErrLoadRecovery)
	}

	if o.ID != "" && (o.ChunkUnits < 1 || o.MaxAttempts < 1) {
		return fmt.Errorf("%w: durable load chunk units and attempts must be positive", ErrLoadRecovery)
	}

	if o.ID != "" && !loadName.MatchString(o.ID) {
		return fmt.Errorf("%w: load-id must contain 1–100 letters, digits, underscores, dots or hyphens", ErrLoadRecovery)
	}

	return nil
}

var (
	loadName      = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,100}$`)
	loadTableName = regexp.MustCompile(`^[a-z][a-z0-9_]{0,62}$`)
)

type LoadTable struct {
	Name   string
	Source func(loadDays int64) (gen.BatchSource, error)
	// Predicate confines emptiness checks to the authored append range.
	Predicate string
	Shared    bool
	Skip      bool
}

type LoadSpec struct {
	Workload     string
	Generator    string
	Inputs       any
	RangeStart   int64
	RangeEnd     int64
	Tables       []LoadTable
	Finalization map[string][]string
}

type loadManifest struct {
	Version      int                       `json:"version"`
	Generator    string                    `json:"generator"`
	Identity     string                    `json:"identity"`
	LoadDays     int64                     `json:"load_days"`
	ChunkUnits   int                       `json:"chunk_units"`
	Tables       map[string]loadTableState `json:"tables"`
	Finalization map[string][]string       `json:"finalization"`
	Descriptor   json.RawMessage           `json:"descriptor"`
}

type loadTableState struct {
	Fingerprint string `json:"fingerprint"`
	Units       int64  `json:"units"`
	Shared      bool   `json:"shared"`
	Skip        bool   `json:"skip"`
}

type loadOwner struct {
	ID       string   `json:"id"`
	Workload string   `json:"workload"`
	Tables   []string `json:"tables"`
	Start    int64    `json:"start"`
	End      int64    `json:"end"`
}

type Load struct {
	bench     *Bench
	backend   driver.LoadBackend
	options   LoadOptions
	spec      LoadSpec
	manifest  loadManifest
	state     string
	recovered atomic.Int64
	inserted  atomic.Int64
	method    driver.InsertMethod
	writer    string
}

type loadCheckpoint struct {
	Rows   int64  `json:"rows"`
	Writer string `json:"writer"`
}

// RecoverLoad requires transactional checkpoints. Existing rows without owned
// checkpoints are deliberately not adopted: neither counts nor max keys prove completeness.
func (b *Bench) RecoverLoad(ctx context.Context, options LoadOptions, spec *LoadSpec) (*Load, error) {
	if err := options.Validate(); err != nil {
		return nil, err
	}

	if spec == nil || options.ID == "" || !loadName.MatchString(spec.Workload) || spec.RangeStart > spec.RangeEnd {
		return nil, fmt.Errorf("%w: invalid durable load identity or range", ErrLoadRecovery)
	}

	if err := b.ensureDriver(ctx); err != nil {
		return nil, err
	}

	backend, ok := b.drv.(driver.LoadBackend)
	if !ok {
		return nil, driver.ErrLoadRecoveryUnsupported
	}

	if err := backend.EnsureLoadMetadata(ctx); err != nil {
		return nil, err
	}

	method, err := driver.ResolveInsertMethod(b.cfg.DriverType, b.cfg.GetDefaultInsertMethod())
	if err != nil {
		return nil, err
	}

	if !driver.SupportsInsertMethod(b.cfg.DriverType, method) {
		return nil, driver.ErrInsertMethodNotSupported
	}

	l := &Load{bench: b, backend: backend, options: options, spec: *spec, method: method, writer: rand.Text()}
	if err := l.initialize(ctx); err != nil {
		return nil, err
	}

	b.Log.Info("Durable load opened", "load_id", options.ID, "state", l.state,
		"chunk_units", l.manifest.ChunkUnits, "resumed", options.Resume)

	return l, nil
}

type loadConflictError struct{ error }

func (e *loadConflictError) Unwrap() error { return e.error }

func (l *Load) write(ctx context.Context, tx driver.Tx, key, value string, update bool) error {
	err := loadWrite(ctx, tx, l.scope(), key, value, update)
	if !update && l.bench.drv.ClassifyError(err).Kind == driver.ErrorKindUniqueViolation {
		return &loadConflictError{err}
	}

	return err
}

func loadScope(workload, id string) string {
	hash := sha256.Sum256([]byte(workload + ":" + id))

	return "load:" + hex.EncodeToString(hash[:])
}

func (l *Load) scope() string { return loadScope(l.spec.Workload, l.options.ID) }

func loadRead(ctx context.Context, tx driver.Tx, scope, key string, lock bool) (value string, found bool, err error) {
	mode := ""
	if lock {
		mode = " FOR UPDATE"
	}

	return loadReadLocked(ctx, tx, scope, key, mode)
}

func loadReadLocked(ctx context.Context, tx driver.Tx, scope, key, lock string) (value string, found bool, err error) {
	query := "SELECT value FROM stroppy_meta WHERE scope = :scope AND record_key = :key" + lock

	result, err := tx.RunQuery(ctx, query, map[string]any{"scope": scope, "key": key})
	if err != nil {
		return "", false, err
	}

	if result.Rows == nil {
		return "", false, fmt.Errorf("%w: load metadata query returned no cursor", ErrLoadRecovery)
	}
	defer result.Rows.Close()

	if !result.Rows.Next() {
		return "", false, result.Rows.Err()
	}

	values := result.Rows.Values()
	if err := result.Rows.Err(); err != nil {
		return "", false, err
	}

	if len(values) != 1 {
		return "", false, fmt.Errorf("%w: invalid load metadata row", ErrLoadRecovery)
	}

	switch value := values[0].(type) {
	case string:
		return value, true, nil
	case []byte:
		return string(value), true, nil
	default:
		return "", false, fmt.Errorf("%w: invalid load metadata value", ErrLoadRecovery)
	}
}

func loadWrite(ctx context.Context, tx driver.Tx, scope, key, value string, update bool) error {
	query := "INSERT INTO stroppy_meta (scope,record_key,value) VALUES (:scope , :key , :value )"
	if update {
		query = "UPDATE stroppy_meta SET value = :value WHERE scope = :scope AND record_key = :key"
	}

	result, err := tx.RunQuery(ctx, query, map[string]any{"scope": scope, "key": key, "value": value})
	if result != nil && result.Rows != nil {
		err = errors.Join(err, result.Rows.Close())
	}

	return err
}

func (l *Load) transaction(ctx context.Context, operation func(driver.LoadTx) error) error {
	options := TxRetryPolicyOptions{
		MaxAttempts: l.options.MaxAttempts, Idempotent: true,
		OnRetry: func(attempt int, err error, _ RetryDecision) {
			l.bench.Log.Warn("Retrying durable load transaction", "load_id", l.options.ID, "attempt", attempt, "error", err)
		},
	}
	policy := l.bench.TxRetryPolicy(options)
	classify := policy.Classify
	policy.Classify = func(err error) driver.ErrorFacts {
		if _, ok := errors.AsType[*loadConflictError](err); ok {
			return driver.ErrorFacts{Kind: driver.ErrorKindSerialization, Backoff: true}
		}

		facts := classify(err)
		switch facts.Kind {
		case driver.ErrorKindSerialization, driver.ErrorKindDeadlock, driver.ErrorKindLockTimeout:
			facts.Backoff = true
		default:
		}

		return facts
	}

	return Retry0(ctx, policy, func() (attemptErr error) {
		tx, err := l.backend.BeginLoad(ctx)
		if err != nil {
			return err
		}
		defer func() {
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), defaultCleanupTimeout)
			defer cancel()

			rollbackErr := tx.Rollback(cleanup)
			if attemptErr != nil && rollbackErr != nil {
				l.bench.Log.Warn("Durable load rollback failed", "load_id", l.options.ID, "error", rollbackErr)
			}
		}()

		if err := operation(tx); err != nil {
			return err
		}

		if err := tx.Commit(ctx); err != nil {
			l.bench.Log.Warn("Durable load commit needs reconciliation", "load_id", l.options.ID, "error", err)

			return &commitError{err: &loadConflictError{err}}
		}

		return nil
	})
}

func (l *Load) initialize(ctx context.Context) error {
	rootScope := "target:loads"
	// The registry serializes ownership changes, not data loading.
	err := l.transaction(ctx, func(tx driver.LoadTx) error {
		_, found, err := loadRead(ctx, tx, rootScope, "owners", false)
		if err != nil || found {
			return err
		}

		return loadWrite(ctx, tx, rootScope, "owners", "[]", false)
	})
	if err != nil && l.bench.drv.ClassifyError(err).Kind != driver.ErrorKindUniqueViolation {
		return err
	}

	identity, err := json.Marshal(struct {
		Generator    string              `json:"generator"`
		Inputs       any                 `json:"inputs"`
		Start        int64               `json:"start"`
		End          int64               `json:"end"`
		Finalization map[string][]string `json:"finalization"`
	}{
		l.spec.Generator, l.spec.Inputs, l.spec.RangeStart, l.spec.RangeEnd, l.spec.Finalization,
	})
	if err != nil {
		return err
	}

	hash := sha256.Sum256(identity)
	fingerprint := hex.EncodeToString(hash[:])
	created := false

	return l.transaction(ctx, func(tx driver.LoadTx) error {
		registry, _, err := loadRead(ctx, tx, rootScope, "owners", true)
		if err != nil {
			return err
		}

		owners := make([]loadOwner, 0, 1)
		if err := json.Unmarshal([]byte(registry), &owners); err != nil {
			return err
		}

		stored, exists, err := loadRead(ctx, tx, l.scope(), "manifest", false)
		if err != nil {
			return err
		}

		if exists {
			return l.restore(ctx, tx, stored, fingerprint, created)
		}

		if l.options.Resume {
			return fmt.Errorf("%w: no durable manifest for load-id; existing data cannot be adopted safely", ErrLoadRecovery)
		}

		if err := l.checkOwners(ctx, tx, owners); err != nil {
			return err
		}

		if err := l.createManifest(ctx, tx, fingerprint, identity, owners); err != nil {
			return err
		}

		created = true

		return nil
	})
}

func (l *Load) createManifest(
	ctx context.Context, tx driver.LoadTx, fingerprint string, identity []byte, owners []loadOwner,
) error {
	l.manifest = loadManifest{
		Version: 1, Generator: l.spec.Generator, Identity: fingerprint, LoadDays: time.Now().UTC().Unix() / loadSecondsPerDay,
		ChunkUnits: l.options.ChunkUnits, Tables: map[string]loadTableState{},
		Finalization: l.spec.Finalization, Descriptor: identity,
	}
	for _, table := range l.spec.Tables {
		if err := l.adoptEmptyTable(ctx, tx, table, owners); err != nil {
			return err
		}
	}

	encoded, err := json.Marshal(l.manifest)
	if err != nil {
		return err
	}

	if err := loadWrite(ctx, tx, l.scope(), "manifest", string(encoded), false); err != nil {
		return err
	}

	if err := loadWrite(ctx, tx, l.scope(), "state", "loading", false); err != nil {
		return err
	}

	tableNames := make([]string, 0, len(l.spec.Tables))
	for _, table := range l.spec.Tables {
		tableNames = append(tableNames, table.Name)
	}

	owner := loadOwner{
		ID: l.options.ID, Workload: l.spec.Workload, Tables: tableNames,
		Start: l.spec.RangeStart, End: l.spec.RangeEnd,
	}

	encoded, err = json.Marshal(append(owners, owner))
	if err != nil {
		return err
	}

	l.state = "loading"

	return loadWrite(ctx, tx, "target:loads", "owners", string(encoded), true)
}

func (l *Load) checkOwners(ctx context.Context, tx driver.LoadTx, owners []loadOwner) error {
	for _, owner := range owners {
		for _, table := range l.spec.Tables {
			if !slices.Contains(owner.Tables, table.Name) {
				continue
			}

			if l.ownerConflicts(owner, table) {
				current, err := loadOwnerCurrent(ctx, tx, owner)
				if err != nil {
					return err
				}

				if current {
					return fmt.Errorf("%w: target range overlaps load %q", ErrLoadRecovery, owner.ID)
				}
			}
		}
	}

	return nil
}

func (l *Load) ownerConflicts(owner loadOwner, table LoadTable) bool {
	overlap := owner.Start <= l.spec.RangeEnd && l.spec.RangeStart <= owner.End

	return owner.Workload != l.spec.Workload || (!table.Shared && overlap) || (table.Shared && !table.Skip)
}

func (l *Load) adoptEmptyTable(ctx context.Context, tx driver.LoadTx, table LoadTable, owners []loadOwner) error {
	if !loadTableName.MatchString(table.Name) {
		return fmt.Errorf("%w: unsupported load table %q", ErrLoadRecovery, table.Name)
	}

	fingerprint, err := tx.InspectLoadTable(ctx, table.Name)
	if err != nil {
		return err
	}

	state := loadTableState{Fingerprint: fingerprint, Shared: table.Shared, Skip: table.Skip}
	if table.Source != nil {
		source, err := table.Source(l.manifest.LoadDays)
		if err != nil {
			return err
		}

		state.Units = source.Units()
	}

	l.manifest.Tables[table.Name] = state
	if table.Shared && table.Skip {
		return l.verifyShared(ctx, tx, table.Name, owners)
	}

	query := "SELECT 1 FROM " + table.Name
	if table.Predicate != "" {
		query += " WHERE " + table.Predicate
	}

	result, err := tx.RunQuery(ctx, query+" LIMIT 1", nil)
	if err != nil {
		return err
	}

	present := result.Rows.Next()

	err = errors.Join(result.Rows.Err(), result.Rows.Close())
	if err != nil {
		return err
	}

	if present {
		return fmt.Errorf("%w: table %q contains unowned rows in target range; refusing recovery",
			ErrLoadRecovery, table.Name)
	}

	return nil
}

func (l *Load) restore(ctx context.Context, tx driver.LoadTx, stored, fingerprint string, created bool) error {
	if !l.options.Resume && !created {
		return fmt.Errorf("%w: load-id already exists; use resume-load", ErrLoadRecovery)
	}

	if err := json.Unmarshal([]byte(stored), &l.manifest); err != nil {
		return err
	}

	if l.manifest.Version != 1 || l.manifest.Identity != fingerprint || l.manifest.ChunkUnits != l.options.ChunkUnits {
		return fmt.Errorf("%w: load identity, generator, inputs or chunk plan differs from stored manifest", ErrLoadRecovery)
	}

	state, _, err := loadRead(ctx, tx, l.scope(), "state", false)
	if err != nil {
		return err
	}

	l.state = state
	if state == "active" {
		return fmt.Errorf("%w: dataset has entered transaction traffic; initial-load replay is forbidden", ErrLoadRecovery)
	}

	if state != "loading" && state != "loaded" && state != "ready" {
		return fmt.Errorf("%w: load lifecycle record is missing or invalid", ErrLoadRecovery)
	}

	return l.verifyTables(ctx, tx)
}

func (l *Load) verifyTables(ctx context.Context, tx driver.LoadTx) error {
	if len(l.spec.Tables) != len(l.manifest.Tables) {
		return fmt.Errorf("%w: load table plan changed", ErrLoadRecovery)
	}

	for _, table := range l.spec.Tables {
		state, found := l.manifest.Tables[table.Name]
		if !found || state.Shared != table.Shared || state.Skip != table.Skip {
			return fmt.Errorf("%w: load table plan changed", ErrLoadRecovery)
		}

		fingerprint, err := tx.InspectLoadTable(ctx, table.Name)
		if err != nil {
			return err
		}

		if fingerprint != state.Fingerprint {
			return fmt.Errorf("%w: schema or table identity changed for %q", ErrLoadRecovery, table.Name)
		}

		if table.Source != nil {
			source, err := table.Source(l.manifest.LoadDays)
			if err != nil {
				return err
			}

			if source.Units() != state.Units {
				return fmt.Errorf("%w: source range changed for %q", ErrLoadRecovery, table.Name)
			}
		}
	}

	return nil
}

func (l *Load) verifyShared(ctx context.Context, tx driver.Tx, table string, owners []loadOwner) error {
	for _, owner := range owners {
		if owner.Workload != l.spec.Workload {
			continue
		}

		scope := loadScope(l.spec.Workload, owner.ID)

		value, found, err := loadRead(ctx, tx, scope, "manifest", false)
		if err != nil {
			return err
		}

		if !found {
			continue
		}

		var manifest loadManifest
		if err := json.Unmarshal([]byte(value), &manifest); err != nil {
			return err
		}

		state, found := manifest.Tables[table]
		if manifest.Generator != l.spec.Generator {
			continue
		}

		if !found || state.Skip || state.Fingerprint != l.manifest.Tables[table].Fingerprint {
			continue
		}

		_, complete, err := loadRead(ctx, tx, scope, "table:"+table, false)
		if err != nil {
			return err
		}

		if complete {
			return nil
		}
	}

	return fmt.Errorf("%w: shared table %q has no compatible completed durable load", ErrLoadRecovery, table)
}

func (l *Load) Run(ctx context.Context, workers int) error {
	l.writer = rand.Text()
	for _, table := range l.spec.Tables {
		if table.Skip || table.Source == nil {
			continue
		}

		if err := l.runTable(ctx, table, max(workers, 1)); err != nil {
			return fmt.Errorf("load %q table %q: %w", l.options.ID, table.Name, err)
		}
	}

	return l.setState(ctx, "loaded")
}

func (l *Load) runTable(ctx context.Context, table LoadTable, workers int) (runErr error) {
	started := time.Now()
	defer func() { l.bench.root.txMetrics.recordInsertResult(l.bench.vu, table.Name, time.Since(started), runErr) }()

	source, err := table.Source(l.manifest.LoadDays)
	if err != nil {
		return err
	}

	group, groupCtx := errgroup.WithContext(ctx)

	var (
		next                atomic.Int64
		recovered, inserted atomic.Int64
	)

	units := source.Units()
	chunks := loadChunks(units, int64(l.manifest.ChunkUnits))

	type completion struct {
		rows, units int64
		skipped     bool
	}

	completed := make(chan completion, workers)
	total := float64(units)
	l.bench.Progress(ctx, ProgressUpdate{Activity: table.Name, Unit: "source_units", Current: 0, Total: &total})

	for range workers {
		group.Go(func() error {
			for {
				index := next.Add(1) - 1

				if index >= chunks {
					return nil
				}

				start := index * int64(l.manifest.ChunkUnits)
				count := min(int64(l.manifest.ChunkUnits), units-start)

				rows, skipped, err := l.chunk(groupCtx, table.Name, loadRange{source, start, count})
				if err != nil {
					return err
				}

				completed <- completion{rows: rows, units: count, skipped: skipped}
			}
		})
	}

	joined := make(chan error, 1)
	go func() { joined <- group.Wait(); close(completed) }()

	var done int64

	for item := range completed {
		addLoadRows(&inserted, &recovered, item.rows, item.skipped)
		done += item.units
		l.bench.Progress(ctx, ProgressUpdate{
			Activity: table.Name, Unit: "source_units", Current: float64(done), Total: &total,
		})
	}

	err = <-joined

	l.recovered.Add(recovered.Load())
	l.inserted.Add(inserted.Load())
	l.bench.root.txMetrics.recordInsert(l.bench.vu, table.Name, inserted.Load())
	metrics := l.bench.root.txMetrics
	metrics.emit(l.bench.vu, metrics.loadRecoveredRows, float64(recovered.Load()),
		metrics.tableAttributes(l.bench.vu.stepTag, table.Name))

	if err != nil {
		return err
	}

	l.bench.Progress(ctx, ProgressUpdate{Activity: table.Name, Unit: "source_units", Current: total, Total: &total})

	if err := l.transaction(ctx, func(tx driver.LoadTx) error {
		_, found, err := loadRead(ctx, tx, l.scope(), "table:"+table.Name, false)
		if err != nil || found {
			return err
		}

		return l.write(ctx, tx, "table:"+table.Name, "complete", false)
	}); err != nil {
		return err
	}

	l.bench.Log.Info("Durable table load complete", "load_id", l.options.ID, "table", table.Name,
		"recovered_rows", recovered.Load(), "inserted_rows", inserted.Load())

	return nil
}

func loadChunks(units, size int64) int64 {
	if units <= 0 {
		return 0
	}

	return (units-1)/size + 1
}

func addLoadRows(inserted, recovered *atomic.Int64, rows int64, skipped bool) {
	counter := inserted
	if skipped {
		counter = recovered
	}

	counter.Add(rows)
}

func (l *Load) guardChunk(ctx context.Context, tx driver.LoadTx) error {
	state, found, err := loadReadLocked(ctx, tx, l.scope(), "state", " FOR SHARE")
	if err != nil {
		return err
	}

	if !found {
		return fmt.Errorf("%w: load lifecycle is missing", ErrLoadRecovery)
	}

	if state == "active" {
		return fmt.Errorf("%w: dataset is already active", ErrLoadRecovery)
	}

	return nil
}

func (l *Load) chunk(ctx context.Context, table string, source loadRange) (rows int64, skipped bool, err error) {
	key := fmt.Sprintf("chunk:%s:%d:%d", table, source.start, source.count)
	err = l.transaction(ctx, func(tx driver.LoadTx) error {
		if stateErr := l.guardChunk(ctx, tx); stateErr != nil {
			return stateErr
		}

		value, found, readErr := loadRead(ctx, tx, l.scope(), key, false)
		if readErr != nil {
			return readErr
		}

		if found {
			var checkpoint loadCheckpoint
			if err := json.Unmarshal([]byte(value), &checkpoint); err != nil {
				return err
			}

			rows = checkpoint.Rows
			skipped = checkpoint.Writer != l.writer

			return nil
		}
		// The unique insert arbitrates against a still-running commit whose
		// acknowledgement was lost. Data writes never precede that arbitration.
		if writeErr := l.write(ctx, tx, key, "pending", false); writeErr != nil {
			return writeErr
		}

		result, insertErr := tx.Insert(ctx, &driver.InsertRequest{Table: table, Workers: 1, Source: source, Method: l.method})
		if insertErr != nil {
			return insertErr
		}

		rows = result.Rows
		skipped = false

		encoded, encodeErr := json.Marshal(loadCheckpoint{Rows: rows, Writer: l.writer})
		if encodeErr != nil {
			return encodeErr
		}

		return l.write(ctx, tx, key, string(encoded), true)
	})

	return rows, skipped, err
}

type loadRange struct {
	gen.BatchSource
	start, count int64
}

func (s loadRange) Units() int64     { return s.count }
func (s loadRange) TotalRows() int64 { return s.count }
func (s loadRange) Prepare(start, count int64, batchRows int) (gen.Cursor, error) {
	if start < 0 || count < 0 || start > s.count || count > s.count-start {
		return nil, gen.ErrPrepareRange
	}

	return s.BatchSource.Prepare(s.start+start, count, batchRows)
}

func (l *Load) setState(ctx context.Context, state string) error {
	actual := state

	err := l.transaction(ctx, func(tx driver.LoadTx) error {
		current, found, err := loadRead(ctx, tx, l.scope(), "state", true)
		if err != nil {
			return err
		}

		if !found {
			return fmt.Errorf("%w: load lifecycle record is missing", ErrLoadRecovery)
		}

		if current == "active" && state == "active" {
			return nil
		}

		if current == "active" {
			return fmt.Errorf("%w: dataset is already active", ErrLoadRecovery)
		}

		if current == "ready" && state == "loaded" {
			actual = current

			return nil
		}

		return loadWrite(ctx, tx, l.scope(), "state", state, true)
	})
	if err == nil {
		l.state = actual
	}

	return err
}

func (l *Load) Finalize(ctx context.Context, name string, queries []string) error {
	if l.state != "loaded" && l.state != "ready" {
		return fmt.Errorf("%w: load must finish before finalization", ErrLoadRecovery)
	}

	expected, declared := l.manifest.Finalization[name]
	if !declared || !slices.Equal(expected, queries) {
		return fmt.Errorf("%w: finalization definition changed", ErrLoadRecovery)
	}

	for i, query := range queries {
		if err := l.backend.FinalizeLoadDDL(ctx, query); err != nil {
			return fmt.Errorf("finalize %s statement %d: %w", name, i+1, err)
		}
	}

	return l.transaction(ctx, func(tx driver.LoadTx) error {
		key := "finalize:" + name

		_, found, err := loadRead(ctx, tx, l.scope(), key, false)
		if err != nil || found {
			return err
		}

		return l.write(ctx, tx, key, "complete", false)
	})
}

func (l *Load) Ready(ctx context.Context) error {
	if l.state != "loaded" && l.state != "ready" {
		return fmt.Errorf("%w: load has not finished", ErrLoadRecovery)
	}

	if err := l.transaction(ctx, func(tx driver.LoadTx) error {
		for name := range l.manifest.Finalization {
			_, found, err := loadRead(ctx, tx, l.scope(), "finalize:"+name, false)
			if err != nil {
				return err
			}

			if !found {
				return fmt.Errorf("%w: load finalization %q is incomplete", ErrLoadRecovery, name)
			}
		}

		return nil
	}); err != nil {
		return err
	}

	return l.setState(ctx, "ready")
}

// ActivateLoads fences initial-load replay before a workload first mutates an
// already loaded target, even when that invocation did not specify a load ID.
// Options that disable load recovery skip the metadata fence entirely.
func (b *Bench) ActivateLoads(ctx context.Context, workload string, start, end int64, options ...LoadOptions) error {
	for _, option := range options {
		if option.Disabled {
			return nil
		}
	}

	if err := b.ensureDriver(ctx); err != nil {
		return err
	}

	backend, ok := b.drv.(driver.LoadBackend)
	if !ok {
		return nil
	}

	found, err := backend.HasLoadMetadata(ctx)
	if err != nil || !found {
		return err
	}

	load := &Load{bench: b, backend: backend, options: LoadOptions{MaxAttempts: defaultLoadAttempts}}

	return load.transaction(ctx, func(tx driver.LoadTx) error {
		return activateLoadOwners(ctx, tx, workload, start, end)
	})
}

func loadOwnerCurrent(ctx context.Context, tx driver.LoadTx, owner loadOwner) (bool, error) {
	scope := loadScope(owner.Workload, owner.ID)

	value, found, err := loadRead(ctx, tx, scope, "manifest", false)
	if err != nil {
		return false, err
	}

	if !found {
		return false, fmt.Errorf("%w: ownership manifest is missing", ErrLoadRecovery)
	}

	var manifest loadManifest
	if err := json.Unmarshal([]byte(value), &manifest); err != nil {
		return false, err
	}

	for table, state := range manifest.Tables {
		fingerprint, err := tx.InspectLoadTable(ctx, table)
		if err != nil {
			return false, err
		}

		if fingerprint != state.Fingerprint {
			return false, nil
		}
	}

	return true, nil
}

func activateLoadOwners(ctx context.Context, tx driver.LoadTx, workload string, start, end int64) error {
	registry, found, err := loadRead(ctx, tx, "target:loads", "owners", true)
	if err != nil || !found {
		return err
	}

	var owners []loadOwner
	if err := json.Unmarshal([]byte(registry), &owners); err != nil {
		return err
	}

	for _, owner := range owners {
		if owner.Workload != workload || owner.Start > end || start > owner.End {
			continue
		}

		current, err := loadOwnerCurrent(ctx, tx, owner)
		if err != nil {
			return err
		}

		if !current {
			continue
		}

		scope := loadScope(workload, owner.ID)

		state, _, err := loadRead(ctx, tx, scope, "state", true)
		if err != nil {
			return err
		}

		if state != "ready" && state != "active" {
			return fmt.Errorf("%w: load %q is not ready for transaction traffic", ErrLoadRecovery, owner.ID)
		}

		if err := loadWrite(ctx, tx, scope, "state", "active", true); err != nil {
			return err
		}
	}

	return nil
}

func (l *Load) Active(ctx context.Context) error {
	if l.state != "ready" {
		return fmt.Errorf("%w: durable dataset is not finalized and ready for transaction traffic", ErrLoadRecovery)
	}

	return l.setState(ctx, "active")
}
