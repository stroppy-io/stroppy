package icebergs3

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/iceberg-go"
	"github.com/apache/iceberg-go/catalog"
	"github.com/apache/iceberg-go/catalog/rest"
	iceio "github.com/apache/iceberg-go/io"
	"github.com/apache/iceberg-go/table"

	"github.com/stroppy-io/stroppy/v6/pkg/driver/s3"
	"github.com/stroppy-io/stroppy/v6/pkg/gen"
)

// attemptCleanupTimeout bounds the detached cleanup of an uncommitted upload,
// where the parent context is already canceled.
const (
	attemptCleanupTimeout = 30 * time.Second
	resetPurgeTimeout     = 5 * time.Minute
	retryBaseDelay        = 250 * time.Millisecond
	retryMaxDelay         = 2 * time.Second
	retryMaxShift         = 3
)

// PurgeAttempt removes only this attempt's uploaded files. The data directory
// can hold committed files from earlier runs, so a failed insert or append
// must not delete them.
func PurgeAttempt(ctx context.Context, props iceberg.Properties, paths []string) error {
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

// PrefixEmpty reports whether the location holds no objects. A reset may reuse
// an empty prefix without catalog ownership, but must not delete files another
// catalog sharing the warehouse may own.
func PrefixEmpty(ctx context.Context, props iceberg.Properties, location string) (bool, error) {
	storage, err := iceio.LoadFS(ctx, props, location)
	if err != nil {
		return false, err
	}

	if closer, ok := storage.(io.Closer); ok {
		defer closer.Close()
	}

	listable, ok := storage.(iceio.ListableIO)
	if !ok {
		return false, fmt.Errorf("%w: storage cannot list %s", ErrConfiguration, location)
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

// PurgeDataPrefix removes Parquet files left by an earlier load. Regenerated
// data must never mix with stale files because Impala scans this directory.
func PurgeDataPrefix(ctx context.Context, props iceberg.Properties, location string) error {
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
		return fmt.Errorf("%w: storage cannot list %s", ErrConfiguration, location)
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
		return fmt.Errorf("%w: storage cannot delete files in %s", ErrConfiguration, location)
	}

	if _, err := bulk.DeleteFiles(ctx, paths); err != nil {
		return fmt.Errorf("delete %s: %w", location, err)
	}

	return nil
}

// PurgePaths removes the given table-owned object paths.
func PurgePaths(ctx context.Context, props iceberg.Properties, paths []string) error {
	if len(paths) == 0 {
		return nil
	}

	storage, err := iceio.LoadFS(ctx, props, paths[0])
	if err != nil {
		return err
	}

	if closer, ok := storage.(io.Closer); ok {
		defer closer.Close()
	}

	if bulk, ok := storage.(iceio.BulkRemovableIO); ok {
		if _, err := bulk.DeleteFiles(ctx, paths); err != nil {
			return fmt.Errorf("delete files: %w", err)
		}

		return nil
	}

	var cleanupErr error

	for _, path := range paths {
		if err := storage.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			cleanupErr = errors.Join(cleanupErr, fmt.Errorf("remove %s: %w", path, err))
		}
	}

	return cleanupErr
}

// listPrefixFiles returns every object under the validated table data prefix.
func listPrefixFiles(ctx context.Context, props iceberg.Properties, location string) ([]string, error) {
	storage, err := iceio.LoadFS(ctx, props, location)
	if err != nil {
		return nil, err
	}

	if closer, ok := storage.(io.Closer); ok {
		defer closer.Close()
	}

	listable, ok := storage.(iceio.ListableIO)
	if !ok {
		return nil, fmt.Errorf("%w: storage cannot list %s", ErrConfiguration, location)
	}

	var paths []string

	err = listable.WalkDir(location, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			if errors.Is(walkErr, fs.ErrNotExist) {
				return fs.SkipAll
			}

			return walkErr
		}

		if !entry.IsDir() {
			paths = append(paths, path)
		}

		return nil
	})
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("walk %s: %w", location, err)
	}

	return paths, nil
}

const (
	resetTempPrefix     = "__stroppy_reset_"
	resetTempTokenBytes = 16
	resetTempTokenLen   = resetTempTokenBytes * 2
)

func resetTempName(name, token string) string {
	return resetTempPrefix + name + "_" + token
}

func newResetTempToken() (string, error) {
	var raw [resetTempTokenBytes]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("generate reset token: %w", err)
	}

	return hex.EncodeToString(raw[:]), nil
}

func resetTempPrefixFor(name string) string { return resetTempPrefix + name + "_" }

func isResetTempName(name, tableName string) bool {
	if name == resetTempPrefix+tableName {
		return true
	}

	prefix := resetTempPrefixFor(tableName)
	if !strings.HasPrefix(name, prefix) {
		return false
	}

	token := name[len(prefix):]
	if len(token) != resetTempTokenLen {
		return false
	}

	_, err := hex.DecodeString(token)

	return err == nil
}

// ResetTable drops the catalog table instance that owned the captured prefix
// files, moving it aside first so a concurrent replacement at the same name is
// never dropped. Without a catalog table, a non-empty prefix may belong to
// another catalog sharing the warehouse, so a reset refuses to delete it.
func (c *Config) ResetTable(ctx context.Context, cat *rest.Catalog, name string) error {
	return c.resetTable(ctx, cat, name, nil)
}

func (c *Config) resetTable(
	ctx context.Context, cat *rest.Catalog, name string, expected *iceberg.Schema,
) error {
	location := c.DataLocation(name)
	identifier := table.Identifier{c.Namespace, name}

	if err := c.recoverInterruptedReset(ctx, cat, identifier, name); err != nil {
		return err
	}

	tbl, err := cat.LoadTable(ctx, identifier)
	if err != nil && !errors.Is(err, catalog.ErrNoSuchTable) {
		return fmt.Errorf("load %s: %w", name, err)
	}

	if err == nil {
		return c.resetExistingTable(ctx, cat, identifier, name, tbl, expected)
	}

	empty, err := PrefixEmpty(ctx, c.Properties(), location)
	if err != nil {
		return fmt.Errorf("inspect %s data: %w", name, err)
	}

	if !empty {
		return fmt.Errorf("%w: %s data exists but the catalog has no table %s.%s owning it; "+
			"after a partial reset, remove %s with an S3 client before retrying",
			ErrConfiguration, name, c.Namespace, name, location)
	}

	return nil
}

func (c *Config) resetExistingTable(
	ctx context.Context, cat *rest.Catalog, identifier table.Identifier, name string,
	tbl *table.Table, expected *iceberg.Schema,
) error {
	if err := c.ValidateTableLocation(name, tbl.Location()); err != nil {
		return err
	}

	if expected != nil && !schemaMatches(tbl.Schema(), expected) {
		return fmt.Errorf("%w: existing table %s.%s schema does not match the workload schema",
			ErrConfiguration, c.Namespace, name)
	}

	if err := c.ensureResetListing(ctx, cat, identifier, name); err != nil {
		return err
	}

	files, err := listPrefixFiles(ctx, c.Properties(), c.DataLocation(name))
	if err != nil {
		return fmt.Errorf("list %s data files: %w", name, err)
	}

	return c.resetOwnedTable(ctx, cat, identifier, name, IdentityOf(tbl), files)
}

type resetPlan struct {
	schemaName       string
	identifier       table.Identifier
	tempIdentifier   table.Identifier
	expected         TableIdentity
	files            []string
	metadataLocation string
}

type resetCatalog interface {
	LoadTable(ctx context.Context, identifier table.Identifier) (*table.Table, error)
	DropTable(ctx context.Context, identifier table.Identifier) error
	RenameTable(ctx context.Context, from, to table.Identifier) (*table.Table, error)
	RegisterTable(ctx context.Context, identifier table.Identifier, metadataLocation string) (*table.Table, error)
}

// ResetTables resets all existing target tables as one batch: every target is
// validated and moved aside before any table is dropped or files are purged, so
// a catalog that refuses a later rename aborts without replacing earlier tables.
func (c *Config) ResetTables(ctx context.Context, cat *rest.Catalog, schemas []Schema) error {
	if err := c.PreflightReset(ctx, cat, schemas); err != nil {
		return err
	}

	for _, schema := range schemas {
		identifier := table.Identifier{c.Namespace, schema.Name}
		if err := c.recoverInterruptedReset(ctx, cat, identifier, schema.Name); err != nil {
			return err
		}
	}

	plans, err := c.planResetTables(ctx, cat, schemas)
	if err != nil || len(plans) == 0 {
		return err
	}

	if err := c.renameResetTables(ctx, cat, plans); err != nil {
		return err
	}

	if err := c.verifyResetTempsListed(ctx, cat, plans); err != nil {
		return errors.Join(err, c.restoreResetPlans(ctx, cat, plans))
	}

	return c.dropAndPurgeResetTables(ctx, cat, plans)
}

func (c *Config) planResetTables(
	ctx context.Context, cat *rest.Catalog, schemas []Schema,
) ([]resetPlan, error) {
	plans := make([]resetPlan, 0, len(schemas))

	for _, schema := range schemas {
		identifier := table.Identifier{c.Namespace, schema.Name}

		expected, err := table.ArrowSchemaToIcebergWithFreshIDs(schema.ArrowSchema(), false)
		if err != nil {
			return nil, fmt.Errorf("convert %s schema: %w", schema.Name, err)
		}

		tbl, err := cat.LoadTable(ctx, identifier)
		if errors.Is(err, catalog.ErrNoSuchTable) {
			continue
		}

		if err != nil {
			return nil, fmt.Errorf("load %s: %w", schema.Name, err)
		}

		if err := c.ValidateTableLocation(schema.Name, tbl.Location()); err != nil {
			return nil, err
		}

		if !schemaMatches(tbl.Schema(), expected) {
			return nil, fmt.Errorf("%w: existing table %s.%s schema does not match the workload schema",
				ErrConfiguration, c.Namespace, schema.Name)
		}

		files, err := listPrefixFiles(ctx, c.Properties(), c.DataLocation(schema.Name))
		if err != nil {
			return nil, fmt.Errorf("list %s data files: %w", schema.Name, err)
		}

		token, err := newResetTempToken()
		if err != nil {
			return nil, fmt.Errorf("reset %s: %w", schema.Name, err)
		}

		plans = append(plans, resetPlan{
			schemaName: schema.Name,
			identifier: identifier,
			tempIdentifier: table.Identifier{
				c.Namespace, resetTempName(schema.Name, token),
			},
			expected:         IdentityOf(tbl),
			files:            files,
			metadataLocation: tbl.MetadataLocation(),
		})
	}

	return plans, nil
}

func (c *Config) renameResetTables(ctx context.Context, cat *rest.Catalog, plans []resetPlan) error {
	for index := range plans {
		plan := &plans[index]
		if _, err := cat.RenameTable(ctx, plan.identifier, plan.tempIdentifier); err != nil {
			reconcileErr := c.reconcileRenameError(ctx, cat, plan.identifier, plan.tempIdentifier,
				plan.schemaName, err)
			rollbackErr := c.restoreResetPlans(ctx, cat, plans[:index])

			return errors.Join(fmt.Errorf("rename %s for reset: %w", plan.schemaName, err),
				reconcileErr, rollbackErr)
		}

		moved, err := cat.LoadTable(ctx, plan.tempIdentifier)
		if err != nil || IdentityOf(moved) != plan.expected {
			restoreErr := restoreRenamedTable(ctx, cat, plan.tempIdentifier, plan.identifier)

			rollbackErr := c.restoreResetPlans(ctx, cat, plans[:index])
			if err != nil {
				return errors.Join(fmt.Errorf("load reset table %s: %w", plan.tempIdentifier[1], err),
					restoreErr, rollbackErr)
			}

			return errors.Join(fmt.Errorf("%w: table %s.%s changed during reset; restored",
				ErrConfiguration, c.Namespace, plan.schemaName), restoreErr, rollbackErr)
		}
	}

	return nil
}

func (c *Config) verifyResetTempsListed(
	ctx context.Context, cat *rest.Catalog, plans []resetPlan,
) error {
	listed := make(map[string]bool)

	for identifier, err := range cat.ListTables(ctx, table.Identifier{c.Namespace}) {
		if err != nil {
			return fmt.Errorf("list reset targets in %s: %w", c.Namespace, err)
		}

		if len(identifier) == 2 && identifier[0] == c.Namespace {
			listed[identifier[1]] = true
		}
	}

	for index := range plans {
		plan := &plans[index]
		if !listed[plan.tempIdentifier[1]] {
			return fmt.Errorf("%w: catalog does not list temporary reset table %s.%s",
				ErrConfiguration, c.Namespace, plan.tempIdentifier[1])
		}
	}

	return nil
}

func (c *Config) dropAndPurgeResetTables(
	ctx context.Context, cat resetCatalog, plans []resetPlan,
) error {
	for index := range plans {
		plan := &plans[index]

		beforeDrop, err := cat.LoadTable(ctx, plan.tempIdentifier)
		if err != nil || IdentityOf(beforeDrop) != plan.expected {
			rollbackErr := c.rollbackResetTables(ctx, cat, plans[:index], plans[index:])
			if err != nil {
				return errors.Join(fmt.Errorf("reload reset table %s: %w", plan.tempIdentifier[1], err),
					rollbackErr)
			}

			return errors.Join(fmt.Errorf("%w: table %s.%s changed during reset; restored",
				ErrConfiguration, c.Namespace, plan.schemaName), rollbackErr)
		}

		if err := cat.DropTable(ctx, plan.tempIdentifier); err != nil {
			probeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), attemptCleanupTimeout)
			_, loadErr := cat.LoadTable(probeCtx, plan.tempIdentifier)

			cancel()

			return c.rollbackResetDropFailure(ctx, cat, plans, index, err, loadErr)
		}
	}

	var purgeErr error

	for index := range plans {
		plan := &plans[index]
		purgeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), resetPurgeTimeout)
		err := PurgePaths(purgeCtx, c.Properties(), plan.files)

		cancel()

		if err != nil {
			purgeErr = errors.Join(purgeErr, fmt.Errorf(
				"reset %s data: %w (catalog table %s.%s was dropped; remove %s manually before retrying)",
				plan.schemaName, err, c.Namespace, plan.schemaName, c.DataLocation(plan.schemaName)))
		}
	}

	return purgeErr
}

func (c *Config) rollbackResetDropFailure(
	ctx context.Context, cat resetCatalog, plans []resetPlan, index int,
	dropCause, loadErr error,
) error {
	plan := &plans[index]
	dropped := plans[:index]
	remaining := plans[index:]

	dropErr := fmt.Errorf("drop reset table %s (metadata %s): %w",
		plan.tempIdentifier[1], plan.metadataLocation, dropCause)

	if errors.Is(loadErr, catalog.ErrNoSuchTable) {
		dropped = plans[:index+1]
		remaining = plans[index+1:]

		return errors.Join(dropErr, c.rollbackResetTables(ctx, cat, dropped, remaining))
	}

	if loadErr == nil {
		return errors.Join(dropErr, c.rollbackResetTables(ctx, cat, dropped, remaining))
	}

	dropErr = fmt.Errorf("%w; probe of %s was inconclusive (%w)",
		dropErr, plan.tempIdentifier[1], loadErr)

	currentRestoreErr := c.restoreResetPlans(ctx, cat, []resetPlan{*plan})
	otherRollbackErr := c.rollbackResetTables(ctx, cat, dropped, remaining[1:])
	rollbackErr := errors.Join(otherRollbackErr, currentRestoreErr)

	if currentRestoreErr != nil {
		dropErr = fmt.Errorf("%w; check whether %s still exists; if it is absent and %s "+
			"is not registered, re-register it with metadata %s instead of deleting %s",
			dropErr, plan.tempIdentifier[1], plan.identifier[1],
			plan.metadataLocation, c.DataLocation(plan.schemaName))
	}

	return errors.Join(dropErr, rollbackErr)
}

func (c *Config) rollbackResetTables(
	ctx context.Context, cat resetCatalog, dropped, remaining []resetPlan,
) error {
	var errs error

	for index := range dropped {
		plan := &dropped[index]
		registerCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), attemptCleanupTimeout)
		_, err := cat.RegisterTable(registerCtx, plan.identifier, plan.metadataLocation)

		cancel()

		if err != nil {
			errs = errors.Join(errs, fmt.Errorf("restore dropped table %s.%s with metadata %s: %w",
				c.Namespace, plan.schemaName, plan.metadataLocation, err))
		}
	}

	return errors.Join(errs, c.restoreResetPlans(ctx, cat, remaining))
}

func (c *Config) restoreResetPlans(
	ctx context.Context, cat resetCatalog, plans []resetPlan,
) error {
	var errs error

	for index := range plans {
		plan := &plans[index]
		if err := restoreRenamedTable(ctx, cat, plan.tempIdentifier, plan.identifier); err != nil {
			errs = errors.Join(errs, fmt.Errorf("restore %s (metadata %s): %w",
				plan.schemaName, plan.metadataLocation, err))
		}
	}

	return errs
}

func schemaMatches(existing, expected *iceberg.Schema) bool {
	if existing == nil || expected == nil {
		return false
	}

	if !slices.Equal(existing.IdentifierFieldIDs, expected.IdentifierFieldIDs) {
		return false
	}

	existingFields, expectedFields := existing.Fields(), expected.Fields()
	if len(existingFields) != len(expectedFields) {
		return false
	}

	for index := range existingFields {
		actual, want := existingFields[index], expectedFields[index]
		if actual.Name != want.Name || actual.Required != want.Required ||
			actual.Doc != want.Doc || !reflect.DeepEqual(actual.InitialDefault, want.InitialDefault) ||
			!reflect.DeepEqual(actual.WriteDefault, want.WriteDefault) || !actual.Type.Equals(want.Type) {
			return false
		}
	}

	return true
}

// PreflightReset validates existing reset targets before any table is moved or
// deleted. A catalog that omits listing or a table with an unexpected schema
// fails here rather than after earlier targets were already replaced.
func (c *Config) PreflightReset(ctx context.Context, cat *rest.Catalog, schemas []Schema) error {
	listed := make(map[string]bool)

	for identifier, err := range cat.ListTables(ctx, table.Identifier{c.Namespace}) {
		if err != nil {
			return fmt.Errorf("list reset targets in %s: %w", c.Namespace, err)
		}

		if len(identifier) == 2 && identifier[0] == c.Namespace {
			listed[identifier[1]] = true
		}
	}

	for _, schema := range schemas {
		expected, err := table.ArrowSchemaToIcebergWithFreshIDs(schema.ArrowSchema(), false)
		if err != nil {
			return fmt.Errorf("convert %s schema: %w", schema.Name, err)
		}

		temps := c.resetTempsFromListing(listed, schema.Name)
		if err := c.preflightResetTarget(ctx, cat, schema, expected, listed[schema.Name], temps); err != nil {
			return err
		}
	}

	return nil
}

func (c *Config) resetTempsFromListing(listed map[string]bool, name string) []table.Identifier {
	var identifiers []table.Identifier

	for listedName := range listed {
		if isResetTempName(listedName, name) {
			identifiers = append(identifiers, table.Identifier{c.Namespace, listedName})
		}
	}

	return identifiers
}

func (c *Config) preflightResetTarget(
	ctx context.Context, cat *rest.Catalog, schema Schema, expected *iceberg.Schema,
	listed bool, temps []table.Identifier,
) error {
	identifier := table.Identifier{c.Namespace, schema.Name}

	existing, err := cat.LoadTable(ctx, identifier)
	if errors.Is(err, catalog.ErrNoSuchTable) {
		return c.preflightMissingResetTarget(ctx, cat, schema, expected, temps)
	}

	if err != nil {
		return fmt.Errorf("load %s: %w", schema.Name, err)
	}

	if err := c.ValidateTableLocation(schema.Name, existing.Location()); err != nil {
		return err
	}

	if !schemaMatches(existing.Schema(), expected) {
		return fmt.Errorf("%w: existing table %s.%s schema does not match the workload schema",
			ErrConfiguration, c.Namespace, schema.Name)
	}

	if !listed {
		return fmt.Errorf("%w: catalog does not list table %s.%s; reset needs table listing "+
			"to recover an interrupted temporary registration",
			ErrConfiguration, c.Namespace, schema.Name)
	}

	for _, tempIdentifier := range temps {
		tempTbl, loadErr := cat.LoadTable(ctx, tempIdentifier)
		if errors.Is(loadErr, catalog.ErrNoSuchTable) {
			continue
		}

		if loadErr != nil {
			return fmt.Errorf("load reset registration %v: %w", tempIdentifier, loadErr)
		}

		if err := c.ValidateTableLocation(schema.Name, tempTbl.Location()); err != nil {
			return err
		}
	}

	return nil
}

func (c *Config) preflightMissingResetTarget(
	ctx context.Context, cat *rest.Catalog, schema Schema, expected *iceberg.Schema,
	temps []table.Identifier,
) error {
	if len(temps) > 1 {
		return fmt.Errorf("%w: multiple interrupted reset registrations for %s: %v",
			ErrConfiguration, schema.Name, temps)
	}

	if len(temps) == 1 {
		handled, err := c.preflightInterruptedResetTemp(ctx, cat, schema, expected, temps[0])
		if err != nil {
			return err
		}

		if handled {
			return nil
		}
	}

	empty, err := PrefixEmpty(ctx, c.Properties(), c.DataLocation(schema.Name))
	if err != nil {
		return fmt.Errorf("inspect %s data: %w", schema.Name, err)
	}

	if !empty {
		return fmt.Errorf("%w: %s data exists but the catalog has no table %s.%s owning it; "+
			"if a prior reset error reported its metadata location, re-register that metadata; "+
			"otherwise remove %s with an S3 client before retrying",
			ErrConfiguration, schema.Name, c.Namespace, schema.Name, c.DataLocation(schema.Name))
	}

	return nil
}

func (c *Config) preflightInterruptedResetTemp(
	ctx context.Context, cat *rest.Catalog, schema Schema, expected *iceberg.Schema,
	tempIdentifier table.Identifier,
) (bool, error) {
	tempTbl, err := cat.LoadTable(ctx, tempIdentifier)
	if errors.Is(err, catalog.ErrNoSuchTable) {
		return false, nil
	}

	if err != nil {
		return false, fmt.Errorf("load interrupted reset table %v: %w", tempIdentifier, err)
	}

	if err := c.ValidateTableLocation(schema.Name, tempTbl.Location()); err != nil {
		return false, err
	}

	if !schemaMatches(tempTbl.Schema(), expected) {
		return false, fmt.Errorf("%w: existing table %s.%s schema does not match the workload schema",
			ErrConfiguration, c.Namespace, schema.Name)
	}

	return true, nil
}

func (c *Config) resetTempIdentifiers(
	ctx context.Context, cat *rest.Catalog, name string,
) ([]table.Identifier, error) {
	var identifiers []table.Identifier

	for identifier, err := range cat.ListTables(ctx, table.Identifier{c.Namespace}) {
		if err != nil {
			return nil, fmt.Errorf("list reset registrations for %s: %w", name, err)
		}

		if len(identifier) == 2 && identifier[0] == c.Namespace && isResetTempName(identifier[1], name) {
			identifiers = append(identifiers, identifier)
		}
	}

	return identifiers, nil
}

func (c *Config) ensureResetListing(
	ctx context.Context, cat *rest.Catalog, identifier table.Identifier, name string,
) error {
	for listed, err := range cat.ListTables(ctx, table.Identifier{c.Namespace}) {
		if err != nil {
			return fmt.Errorf("list reset registrations for %s: %w", name, err)
		}

		if len(listed) == 2 && listed[0] == c.Namespace && listed[1] == identifier[1] {
			return nil
		}
	}

	return fmt.Errorf("%w: catalog does not list table %s.%s; reset needs table listing "+
		"to recover an interrupted temporary registration",
		ErrConfiguration, c.Namespace, name)
}

// recoverInterruptedReset reconciles previous resets that stopped after moving
// the table aside. If only one temporary table exists and the public table is
// absent it is restored so the next reset can proceed; when the public table
// exists, stale temporary tables are dropped.
func (c *Config) recoverInterruptedReset(
	ctx context.Context, cat *rest.Catalog, identifier table.Identifier, name string,
) error {
	temps, err := c.resetTempIdentifiers(ctx, cat, name)
	if err != nil || len(temps) == 0 {
		return err
	}

	_, publicErr := cat.LoadTable(ctx, identifier)
	switch {
	case publicErr == nil:
		return c.dropStaleResetTables(ctx, cat, temps, name)
	case errors.Is(publicErr, catalog.ErrNoSuchTable):
		return c.restoreInterruptedReset(ctx, cat, identifier, name, temps)
	default:
		return fmt.Errorf("inspect %s during reset recovery: %w", name, publicErr)
	}
}

func (c *Config) dropStaleResetTables(
	ctx context.Context, cat *rest.Catalog, temps []table.Identifier, name string,
) error {
	for _, tempIdentifier := range temps {
		tempTbl, loadErr := cat.LoadTable(ctx, tempIdentifier)
		if errors.Is(loadErr, catalog.ErrNoSuchTable) {
			continue
		}

		if loadErr != nil {
			return fmt.Errorf("load orphan reset table %v: %w", tempIdentifier, loadErr)
		}

		if err := c.ValidateTableLocation(name, tempTbl.Location()); err != nil {
			return err
		}

		if err := cat.DropTable(ctx, tempIdentifier); err != nil && !errors.Is(err, catalog.ErrNoSuchTable) {
			return fmt.Errorf("drop orphan reset table %v: %w", tempIdentifier, err)
		}
	}

	return nil
}

func (c *Config) restoreInterruptedReset(
	ctx context.Context, cat *rest.Catalog, identifier table.Identifier, name string,
	temps []table.Identifier,
) error {
	if len(temps) > 1 {
		return fmt.Errorf("%w: multiple interrupted reset registrations for %s: %v",
			ErrConfiguration, name, temps)
	}

	tempTbl, loadErr := cat.LoadTable(ctx, temps[0])
	if errors.Is(loadErr, catalog.ErrNoSuchTable) {
		return nil
	}

	if loadErr != nil {
		return fmt.Errorf("load interrupted reset table %v: %w", temps[0], loadErr)
	}

	if err := c.ValidateTableLocation(name, tempTbl.Location()); err != nil {
		return err
	}

	if err := restoreRenamedTable(ctx, cat, temps[0], identifier); err != nil {
		return fmt.Errorf("recover interrupted reset %s: %w", name, err)
	}

	return nil
}

func (c *Config) resetOwnedTable(
	ctx context.Context, cat *rest.Catalog, identifier table.Identifier, name string,
	expected TableIdentity, files []string,
) error {
	token, err := newResetTempToken()
	if err != nil {
		return fmt.Errorf("reset %s: %w", name, err)
	}

	tempIdentifier := table.Identifier{c.Namespace, resetTempName(name, token)}
	tempName := tempIdentifier[1]

	if _, err := cat.RenameTable(ctx, identifier, tempIdentifier); err != nil {
		return c.reconcileRenameError(ctx, cat, identifier, tempIdentifier, name, err)
	}

	moved, err := cat.LoadTable(ctx, tempIdentifier)
	if err != nil {
		restoreErr := restoreRenamedTable(ctx, cat, tempIdentifier, identifier)

		return errors.Join(fmt.Errorf("load reset table %s: %w", tempName, err), restoreErr)
	}

	if IdentityOf(moved) != expected {
		restoreErr := restoreRenamedTable(ctx, cat, tempIdentifier, identifier)

		return errors.Join(fmt.Errorf("%w: table %s.%s changed during reset; restored",
			ErrConfiguration, c.Namespace, name), restoreErr)
	}

	beforeDrop, err := cat.LoadTable(ctx, tempIdentifier)
	if err != nil || IdentityOf(beforeDrop) != expected {
		restoreErr := restoreRenamedTable(ctx, cat, tempIdentifier, identifier)

		if err != nil {
			return errors.Join(fmt.Errorf("reload reset table %s: %w", tempName, err), restoreErr)
		}

		return errors.Join(fmt.Errorf("%w: table %s.%s changed during reset; restored",
			ErrConfiguration, c.Namespace, name), restoreErr)
	}

	if err := cat.DropTable(ctx, tempIdentifier); err != nil {
		restoreErr := restoreRenamedTable(ctx, cat, tempIdentifier, identifier)

		return errors.Join(fmt.Errorf("drop reset table %s: %w", tempName, err), restoreErr)
	}

	if purgeErr := PurgePaths(ctx, c.Properties(), files); purgeErr != nil {
		return fmt.Errorf("reset %s data: %w (catalog table %s.%s was dropped; remove %s manually before retrying)",
			name, purgeErr, c.Namespace, name, c.DataLocation(name))
	}

	return nil
}

func (c *Config) reconcileRenameError(
	ctx context.Context, cat *rest.Catalog, identifier, tempIdentifier table.Identifier, name string,
	renameErr error,
) error {
	reconcileCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), attemptCleanupTimeout)
	defer cancel()

	if _, err := cat.LoadTable(reconcileCtx, tempIdentifier); err != nil {
		return fmt.Errorf("rename %s for reset: %w", name, renameErr)
	}

	_, originalErr := cat.LoadTable(reconcileCtx, identifier)
	switch {
	case originalErr == nil:
		return fmt.Errorf("rename %s for reset: %w (original identifier exists; not overwriting)", name, renameErr)
	case errors.Is(originalErr, catalog.ErrNoSuchTable):
		restoreErr := restoreRenamedTable(reconcileCtx, cat, tempIdentifier, identifier)

		return errors.Join(fmt.Errorf("rename %s for reset: %w", name, renameErr), restoreErr)
	default:
		return errors.Join(fmt.Errorf("rename %s for reset: %w", name, renameErr),
			fmt.Errorf("inspect %s during rename reconciliation: %w", name, originalErr))
	}
}

func restoreRenamedTable(ctx context.Context, cat resetCatalog, from, to table.Identifier) error {
	restoreCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), attemptCleanupTimeout)
	defer cancel()

	if _, err := cat.RenameTable(restoreCtx, from, to); err != nil {
		return fmt.Errorf("restore table %v to %v: %w", from, to, err)
	}

	return nil
}

// ProvisionTable creates the table at its deterministic location, resetting or
// reusing an existing catalog table as requested.
func (c *Config) ProvisionTable(
	ctx context.Context, cat *rest.Catalog, schema Schema, reset bool,
) (Table, error) {
	icebergSchema, err := table.ArrowSchemaToIcebergWithFreshIDs(schema.ArrowSchema(), false)
	if err != nil {
		return Table{}, fmt.Errorf("convert %s schema: %w", schema.Name, err)
	}

	if reset {
		if err := c.resetTable(ctx, cat, schema.Name, icebergSchema); err != nil {
			return Table{}, err
		}
	}

	return c.createTable(ctx, cat, schema, icebergSchema, !reset)
}

// CreateTable creates a new table without reusing an existing registration.
func (c *Config) CreateTable(
	ctx context.Context, cat *rest.Catalog, schema Schema,
) (Table, error) {
	icebergSchema, err := table.ArrowSchemaToIcebergWithFreshIDs(schema.ArrowSchema(), false)
	if err != nil {
		return Table{}, fmt.Errorf("convert %s schema: %w", schema.Name, err)
	}

	return c.createTable(ctx, cat, schema, icebergSchema, false)
}

func (c *Config) createTable(
	ctx context.Context, cat *rest.Catalog, schema Schema,
	icebergSchema *iceberg.Schema, reuse bool,
) (Table, error) {
	identifier := table.Identifier{c.Namespace, schema.Name}

	tbl, err := cat.CreateTable(ctx, identifier, icebergSchema,
		catalog.WithLocation(c.TableLocation(schema.Name)),
		catalog.WithProperties(iceberg.Properties{"format-version": "2"}))
	if err != nil && reuse && errors.Is(err, catalog.ErrTableAlreadyExists) {
		// Without reset, reuse tables an earlier run created instead of
		// failing because create_tables was not selected.
		tbl, err = c.ReuseTable(ctx, cat, schema.Name)
	}

	if err != nil {
		return Table{}, fmt.Errorf("create %s: %w", schema.Name, err)
	}

	if !schemaMatches(tbl.Schema(), icebergSchema) {
		return Table{}, fmt.Errorf("%w: existing table %s.%s schema does not match the workload schema",
			ErrConfiguration, c.Namespace, schema.Name)
	}

	return Table{Schema: schema, Iceberg: icebergSchema, Tbl: tbl}, nil
}

// ReuseTable loads an existing catalog table after verifying its location.
func (c *Config) ReuseTable(ctx context.Context, cat *rest.Catalog, name string) (*table.Table, error) {
	tbl, err := cat.LoadTable(ctx, table.Identifier{c.Namespace, name})
	if err != nil {
		return nil, err
	}

	if err := c.ValidateTableLocation(name, tbl.Location()); err != nil {
		return nil, err
	}

	return tbl, nil
}

// TableIdentity identifies one catalog table instance and snapshot.
type TableIdentity struct {
	UUID       string
	SnapshotID int64
}

func (i TableIdentity) String() string { return fmt.Sprintf("%s@%d", i.UUID, i.SnapshotID) }

// IdentityOf returns the catalog table UUID and current snapshot ID.
func IdentityOf(tbl *table.Table) TableIdentity {
	if tbl == nil {
		return TableIdentity{}
	}

	identity := TableIdentity{UUID: tbl.Metadata().TableUUID().String()}
	if snapshot := tbl.CurrentSnapshot(); snapshot != nil {
		identity.SnapshotID = snapshot.SnapshotID
	}

	return identity
}

// ReopenTable loads an existing catalog table without provisioning and refuses
// to reuse it when another run replaced or modified the provisioned instance.
func (c *Config) ReopenTable(
	ctx context.Context, cat *rest.Catalog, schema Schema, expected TableIdentity,
) (Table, error) {
	tbl, err := c.ReuseTable(ctx, cat, schema.Name)
	if err != nil {
		return Table{}, err
	}

	actual := IdentityOf(tbl)
	if actual != expected {
		return Table{}, fmt.Errorf("%w: catalog table %s.%s changed from %s to %s; refusing to reuse it",
			ErrConfiguration, c.Namespace, schema.Name, expected, actual)
	}

	icebergSchema, err := table.ArrowSchemaToIcebergWithFreshIDs(schema.ArrowSchema(), false)
	if err != nil {
		return Table{}, fmt.Errorf("convert %s schema: %w", schema.Name, err)
	}

	if !schemaMatches(tbl.Schema(), icebergSchema) {
		return Table{}, fmt.Errorf("%w: existing table %s.%s schema does not match the workload schema",
			ErrConfiguration, c.Namespace, schema.Name)
	}

	return Table{Schema: schema, Iceberg: icebergSchema, Tbl: tbl}, nil
}

// VerifyTable scans every row of the entry's current committed snapshot.
func (c *Config) VerifyTable(ctx context.Context, entry *Table) (int64, error) {
	if entry == nil || entry.Tbl == nil {
		return 0, fmt.Errorf("%w: no tables loaded; include create_tables and load_data", ErrConfiguration)
	}

	scan := entry.Tbl.Scan(table.WithMaxConcurrency(1))

	_, records, err := scan.ToArrowRecords(ctx)
	if err != nil {
		scan.Close()

		return 0, fmt.Errorf("scan %s: %w", entry.Schema.Name, err)
	}

	var rows int64

	for record, readErr := range records {
		if readErr != nil {
			scan.Close()

			return 0, fmt.Errorf("read %s: %w", entry.Schema.Name, readErr)
		}

		rows += record.NumRows()
		record.Release()
	}

	scan.Close()

	if rows == 0 {
		return 0, fmt.Errorf("%w: table %s is empty", ErrConfiguration, entry.Schema.Name)
	}

	return rows, nil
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

// LoadOptions configures one table load attempt loop.
type LoadOptions struct {
	Workers      int
	FileRows     int
	RowGroupRows int
	Retries      int
	Reset        bool
	Source       func() (gen.BatchSource, error)
	Convert      func(*arrow.Schema) s3.RowConverter
	OnRetry      func(attempt int, table string)
}

// LoadTable writes one generated table into Parquet files and commits them as
// a new Iceberg snapshot, retrying transient S3 insert failures when reset is
// enabled. The entry's Tbl is updated after a successful commit.
func (c *Config) LoadTable(
	ctx context.Context, entry *Table, opts LoadOptions,
) (*s3.InsertResult, error) {
	location := c.DataLocation(entry.Schema.Name)
	attempts := opts.Retries + 1

	var lastErr error

	for attempt := range attempts {
		if attempt > 0 {
			if err := c.prepareRetry(ctx, entry.Schema.Name, attempt, opts); err != nil {
				return nil, errors.Join(lastErr, err)
			}
		}

		result, err := c.tryLoadTable(ctx, entry, location, opts)
		if err == nil {
			return result, nil
		}

		stageErr := &tableLoadError{}
		if !errors.As(err, &stageErr) {
			return nil, err
		}

		if stageErr.stage == loadStageCatalog {
			// The commit may have succeeded; its files must not be purged.
			return nil, err
		}

		if purgeErr := PurgeAttempt(ctx, c.Properties(), resultPaths(result)); purgeErr != nil {
			return nil, errors.Join(err, purgeErr)
		}

		if opts.Reset && stageErr.stage == loadStageInsert && attempt+1 < attempts && s3.IsTransient(stageErr.err) {
			lastErr = err

			continue
		}

		return nil, err
	}

	return nil, fmt.Errorf("%w: table load attempts exhausted", ErrConfiguration)
}

func resultPaths(result *s3.InsertResult) []string {
	if result == nil {
		return nil
	}

	return result.Paths
}

func (c *Config) prepareRetry(
	ctx context.Context, name string, attempt int, opts LoadOptions,
) error {
	if !opts.Reset {
		return fmt.Errorf("%w: retrying %s would require purging existing data",
			ErrConfiguration, name)
	}

	if err := sleepContext(ctx, retryDelay(attempt)); err != nil {
		return err
	}

	if opts.OnRetry != nil {
		opts.OnRetry(attempt, name)
	}

	return nil
}

func (c *Config) tryLoadTable(
	ctx context.Context, entry *Table, location string, opts LoadOptions,
) (*s3.InsertResult, error) {
	schema := entry.Schema.ArrowSchema()

	source, err := opts.Source()
	if err != nil {
		return nil, err
	}

	var convert s3.RowConverter
	if opts.Convert != nil {
		convert = opts.Convert(schema)
	}

	result, err := s3.InsertTyped(ctx, c.Properties(), location, schema, source,
		s3.InsertOptions{
			Workers: opts.Workers, FileRows: opts.FileRows, RowGroupRows: opts.RowGroupRows,
			Convert: convert,
		})
	if err != nil {
		return result, &tableLoadError{
			stage: loadStageInsert, err: fmt.Errorf("load %s: %w", entry.Schema.Name, err),
		}
	}

	txn := entry.Tbl.NewTransaction()
	if err := txn.AddFiles(ctx, result.Paths, nil, false); err != nil {
		return result, &tableLoadError{
			stage: loadStageAppend, err: fmt.Errorf("add %s files: %w", entry.Schema.Name, err),
		}
	}

	entry.Tbl, err = txn.Commit(ctx)
	if err != nil {
		return result, &tableLoadError{
			stage: loadStageCatalog, err: fmt.Errorf("commit %s: %w", entry.Schema.Name, err),
		}
	}

	return result, nil
}

func retryDelay(attempt int) time.Duration {
	delay := retryBaseDelay << min(attempt, retryMaxShift)
	if delay > retryMaxDelay {
		return retryMaxDelay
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
