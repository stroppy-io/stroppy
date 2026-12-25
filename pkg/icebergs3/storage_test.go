package icebergs3

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/apache/iceberg-go"
	"github.com/apache/iceberg-go/catalog"
	"github.com/apache/iceberg-go/table"
	"github.com/stretchr/testify/require"
)

func TestPrepareRetryCallsOnRetryWithoutTouchingStorage(t *testing.T) {
	cfg := &Config{}
	attempts := 0

	err := cfg.prepareRetry(context.Background(), "lineitem", 0, LoadOptions{
		Reset: true,
		OnRetry: func(attempt int, table string) {
			require.Equal(t, 0, attempt)
			require.Equal(t, "lineitem", table)

			attempts++
		},
	})
	require.NoError(t, err)
	require.Equal(t, 1, attempts)

	err = cfg.prepareRetry(context.Background(), "lineitem", 0, LoadOptions{Reset: false})
	require.ErrorIs(t, err, ErrConfiguration)
}

func TestPurgePathsRemovesOnlyGivenFiles(t *testing.T) {
	root := t.TempDir()
	remove := filepath.Join(root, "remove.parquet")
	keep := filepath.Join(root, "keep.parquet")

	require.NoError(t, os.WriteFile(remove, []byte("remove"), 0o600))
	require.NoError(t, os.WriteFile(keep, []byte("keep"), 0o600))

	require.NoError(t, PurgePaths(context.Background(), nil, []string{remove}))
	require.NoFileExists(t, remove)
	require.FileExists(t, keep)
}

func TestIdentityOfNilTable(t *testing.T) {
	require.Equal(t, TableIdentity{}, IdentityOf(nil))
}

func TestResetTempNamesAreUniqueAndMatchOnlyTheirTable(t *testing.T) {
	first, err := newResetTempToken()
	require.NoError(t, err)
	second, err := newResetTempToken()
	require.NoError(t, err)
	require.NotEqual(t, first, second)
	require.Len(t, first, resetTempTokenLen)

	firstTemp := resetTempName("lineitem", first)
	secondTemp := resetTempName("lineitem", second)
	require.NotEqual(t, firstTemp, secondTemp)
	require.True(t, isResetTempName(firstTemp, "lineitem"))
	require.True(t, isResetTempName(secondTemp, "lineitem"))
	require.False(t, isResetTempName(firstTemp, "orders"))
	require.False(t, isResetTempName(resetTempName("orders", first), "lineitem"))
	require.True(t, isResetTempName(resetTempPrefix+"lineitem", "lineitem"))
	require.False(t, isResetTempName(resetTempPrefix+"lineitem_short", "lineitem"))
	require.False(t, isResetTempName(resetTempPrefix+"lineitem_"+strings.Repeat("z", resetTempTokenLen), "lineitem"))
}

func TestSchemaMatchesComparesNamesTypesAndRequired(t *testing.T) {
	existing := iceberg.NewSchema(0,
		iceberg.NestedField{ID: 10, Name: "id", Type: iceberg.Int32Type{}, Required: true},
		iceberg.NestedField{ID: 11, Name: "name", Type: iceberg.StringType{}},
	)
	sameShape := iceberg.NewSchema(0,
		iceberg.NestedField{ID: 1, Name: "id", Type: iceberg.Int32Type{}, Required: true},
		iceberg.NestedField{ID: 2, Name: "name", Type: iceberg.StringType{}},
	)
	require.True(t, schemaMatches(existing, sameShape))

	changedType := iceberg.NewSchema(0,
		iceberg.NestedField{ID: 1, Name: "id", Type: iceberg.Int64Type{}, Required: true},
		iceberg.NestedField{ID: 2, Name: "name", Type: iceberg.StringType{}},
	)
	require.False(t, schemaMatches(existing, changedType))

	changedRequired := iceberg.NewSchema(0,
		iceberg.NestedField{ID: 1, Name: "id", Type: iceberg.Int32Type{}},
		iceberg.NestedField{ID: 2, Name: "name", Type: iceberg.StringType{}},
	)
	require.False(t, schemaMatches(existing, changedRequired))

	changedName := iceberg.NewSchema(0,
		iceberg.NestedField{ID: 1, Name: "key", Type: iceberg.Int32Type{}, Required: true},
		iceberg.NestedField{ID: 2, Name: "name", Type: iceberg.StringType{}},
	)
	require.False(t, schemaMatches(existing, changedName))

	identified := iceberg.NewSchemaWithIdentifiers(0, []int{1},
		iceberg.NestedField{ID: 1, Name: "id", Type: iceberg.Int32Type{}, Required: true},
		iceberg.NestedField{ID: 2, Name: "name", Type: iceberg.StringType{}},
	)
	require.False(t, schemaMatches(existing, identified))

	documented := iceberg.NewSchema(0,
		iceberg.NestedField{ID: 1, Name: "id", Type: iceberg.Int32Type{}, Required: true, Doc: "identifier"},
		iceberg.NestedField{ID: 2, Name: "name", Type: iceberg.StringType{}},
	)
	require.False(t, schemaMatches(existing, documented))
	require.False(t, schemaMatches(nil, sameShape))
	require.False(t, schemaMatches(existing, nil))
}

type resetRegisterCall struct {
	identifier       table.Identifier
	metadataLocation string
	ctx              context.Context
	ctxErrAtCall     error
}

type fakeResetCatalog struct {
	tables        map[string]*table.Table
	dropErr       map[string]error
	dropKeep      map[string]bool
	loadErr       map[string]error
	onDrop        func(table.Identifier)
	registerCalls []resetRegisterCall
	registerDelay time.Duration
	droppedTables []*table.Table
	renameCalls   int
}

func resetKey(identifier table.Identifier) string {
	return strings.Join(identifier, ".")
}

func (f *fakeResetCatalog) LoadTable(ctx context.Context, identifier table.Identifier) (*table.Table, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	if err := f.loadErr[resetKey(identifier)]; err != nil {
		return nil, err
	}

	tbl, ok := f.tables[resetKey(identifier)]
	if !ok {
		return nil, catalog.ErrNoSuchTable
	}

	return tbl, nil
}

func (f *fakeResetCatalog) DropTable(ctx context.Context, identifier table.Identifier) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	if !f.dropKeep[resetKey(identifier)] {
		if tbl := f.tables[resetKey(identifier)]; tbl != nil {
			f.droppedTables = append(f.droppedTables, tbl)
		}

		delete(f.tables, resetKey(identifier))
	}

	if f.onDrop != nil {
		f.onDrop(identifier)
	}

	return f.dropErr[resetKey(identifier)]
}

func (f *fakeResetCatalog) RenameTable(ctx context.Context, from, to table.Identifier) (*table.Table, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	f.renameCalls++

	tbl, ok := f.tables[resetKey(from)]
	if !ok {
		return nil, catalog.ErrNoSuchTable
	}

	delete(f.tables, resetKey(from))
	f.tables[resetKey(to)] = tbl

	return tbl, nil
}

func (f *fakeResetCatalog) RegisterTable(
	ctx context.Context, identifier table.Identifier, metadataLocation string,
) (*table.Table, error) {
	call := resetRegisterCall{
		identifier:       identifier,
		metadataLocation: metadataLocation,
		ctx:              ctx,
		ctxErrAtCall:     ctx.Err(),
	}
	f.registerCalls = append(f.registerCalls, call)

	if call.ctxErrAtCall != nil {
		return nil, call.ctxErrAtCall
	}

	if f.registerDelay > 0 {
		time.Sleep(f.registerDelay)
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}

	for _, tbl := range f.droppedTables {
		if tbl.MetadataLocation() == metadataLocation {
			f.tables[resetKey(identifier)] = tbl

			return tbl, nil
		}
	}

	return nil, fmt.Errorf("unknown metadata location %s", metadataLocation)
}

func fakeResetTable(t *testing.T, name, uuid string) *table.Table {
	t.Helper()

	metadata := fmt.Sprintf(`{
		"format-version": 1,
		"table-uuid": %q,
		"location": "s3://warehouse/tpch/%s",
		"last-updated-ms": 1,
		"last-column-id": 1,
		"schema": {"type":"struct","schema-id":0,"fields":[{"id":1,"name":"id","required":false,"type":"int"}]},
		"current-schema-id": 0,
		"schemas": [{"type":"struct","schema-id":0,"fields":[{"id":1,"name":"id","required":false,"type":"int"}]}],
		"partition-spec": [],
		"default-spec-id": 0,
		"partition-specs": [{"spec-id":0,"fields":[]}],
		"last-partition-id": 999,
		"default-sort-order-id": 0,
		"sort-orders": [{"order-id":0,"fields":[]}],
		"properties": {},
		"current-snapshot-id": 42,
		"snapshots": [{
			"snapshot-id": 42,
			"timestamp-ms": 1,
			"summary": {"operation": "append"},
			"manifest-list": "s3://warehouse/tpch/%s/metadata/snap.avro",
			"schema-id": 0
		}],
		"snapshot-log": [{"timestamp-ms":1,"snapshot-id":42}],
		"metadata-log": []
	}`, uuid, name, name)

	parsed, err := table.ParseMetadataString(metadata)
	require.NoError(t, err)

	return table.New(table.Identifier{"tpch", name}, parsed,
		fmt.Sprintf("s3://warehouse/tpch/%s/metadata/00000.json", name), nil, nil)
}

func TestDropAndPurgeResetTablesProbesDroppedTableWithDetachedContext(t *testing.T) {
	cfg := &Config{Warehouse: "s3://warehouse", Namespace: "tpch"}
	original := table.Identifier{"tpch", "region"}
	temp := table.Identifier{"tpch", "__stroppy_reset_region_deadbeef"}
	tbl := fakeResetTable(t, "region", "11111111-1111-1111-1111-111111111111")

	ctx, cancel := context.WithCancel(context.Background())

	cat := &fakeResetCatalog{
		tables: map[string]*table.Table{resetKey(temp): tbl},
		dropErr: map[string]error{
			resetKey(temp): errors.New("drop failed"),
		},
		onDrop: func(table.Identifier) { cancel() },
	}
	plans := []resetPlan{{
		schemaName:       "region",
		identifier:       original,
		tempIdentifier:   temp,
		expected:         IdentityOf(tbl),
		metadataLocation: tbl.MetadataLocation(),
	}}

	err := cfg.dropAndPurgeResetTables(ctx, cat, plans)
	require.ErrorContains(t, err, "drop reset table")
	require.Contains(t, cat.tables, resetKey(original),
		"table dropped despite the error must be re-registered during rollback")
	require.Len(t, cat.registerCalls, 1)
	require.Equal(t, original, cat.registerCalls[0].identifier)
	require.NoError(t, cat.registerCalls[0].ctxErrAtCall,
		"rollback probe and registration must use a detached context")
}

func TestRollbackResetTablesUsesFreshContextPerTable(t *testing.T) {
	cfg := &Config{Warehouse: "s3://warehouse", Namespace: "tpch"}
	firstOriginal := table.Identifier{"tpch", "nation"}
	firstTemp := table.Identifier{"tpch", "__stroppy_reset_nation_deadbeef"}
	secondOriginal := table.Identifier{"tpch", "region"}
	secondTemp := table.Identifier{"tpch", "__stroppy_reset_region_cafebabe"}

	first := fakeResetTable(t, "nation", "11111111-1111-1111-1111-111111111111")
	second := fakeResetTable(t, "region", "22222222-2222-2222-2222-222222222222")

	cat := &fakeResetCatalog{
		tables: map[string]*table.Table{
			resetKey(firstTemp):  first,
			resetKey(secondTemp): second,
		},
		dropErr: map[string]error{
			resetKey(secondTemp): errors.New("drop failed"),
		},
		registerDelay: 25 * time.Millisecond,
	}
	plans := []resetPlan{
		{
			schemaName:       "nation",
			identifier:       firstOriginal,
			tempIdentifier:   firstTemp,
			expected:         IdentityOf(first),
			metadataLocation: first.MetadataLocation(),
		},
		{
			schemaName:       "region",
			identifier:       secondOriginal,
			tempIdentifier:   secondTemp,
			expected:         IdentityOf(second),
			metadataLocation: second.MetadataLocation(),
		},
	}

	err := cfg.dropAndPurgeResetTables(context.Background(), cat, plans)
	require.ErrorContains(t, err, "drop reset table")
	require.Len(t, cat.registerCalls, 2)

	firstDeadline, ok := cat.registerCalls[0].ctx.Deadline()
	require.True(t, ok)
	secondDeadline, ok := cat.registerCalls[1].ctx.Deadline()
	require.True(t, ok)
	require.GreaterOrEqual(t, secondDeadline.Sub(firstDeadline), 10*time.Millisecond,
		"each rollback registration must get its own bounded timeout")
}

func TestDropAndPurgeResetTablesReportsMetadataOnInconclusiveProbe(t *testing.T) {
	cfg := &Config{Warehouse: "s3://warehouse", Namespace: "tpch"}
	original := table.Identifier{"tpch", "region"}
	temp := table.Identifier{"tpch", "__stroppy_reset_region_deadbeef"}
	tbl := fakeResetTable(t, "region", "11111111-1111-1111-1111-111111111111")

	var cat *fakeResetCatalog

	cat = &fakeResetCatalog{
		tables: map[string]*table.Table{resetKey(temp): tbl},
		dropErr: map[string]error{
			resetKey(temp): errors.New("drop failed"),
		},
		loadErr: map[string]error{},
		onDrop: func(table.Identifier) {
			cat.loadErr[resetKey(temp)] = errors.New("catalog unavailable")
		},
	}
	plans := []resetPlan{{
		schemaName:       "region",
		identifier:       original,
		tempIdentifier:   temp,
		expected:         IdentityOf(tbl),
		metadataLocation: tbl.MetadataLocation(),
	}}

	err := cfg.dropAndPurgeResetTables(context.Background(), cat, plans)
	require.ErrorContains(t, err, "catalog unavailable")
	require.ErrorContains(t, err, tbl.MetadataLocation())
	require.ErrorContains(t, err, "re-register it")
	require.ErrorContains(t, err, "instead of deleting")
}

func TestDropAndPurgeResetTablesSkipsReregisterGuidanceWhenRollbackRestores(t *testing.T) {
	cfg := &Config{Warehouse: "s3://warehouse", Namespace: "tpch"}
	original := table.Identifier{"tpch", "region"}
	temp := table.Identifier{"tpch", "__stroppy_reset_region_deadbeef"}
	tbl := fakeResetTable(t, "region", "11111111-1111-1111-1111-111111111111")

	var cat *fakeResetCatalog

	cat = &fakeResetCatalog{
		tables: map[string]*table.Table{resetKey(temp): tbl},
		dropErr: map[string]error{
			resetKey(temp): errors.New("drop failed"),
		},
		dropKeep: map[string]bool{resetKey(temp): true},
		loadErr:  map[string]error{},
		onDrop: func(table.Identifier) {
			cat.loadErr[resetKey(temp)] = errors.New("transient catalog error")
		},
	}
	plans := []resetPlan{{
		schemaName:       "region",
		identifier:       original,
		tempIdentifier:   temp,
		expected:         IdentityOf(tbl),
		metadataLocation: tbl.MetadataLocation(),
	}}

	err := cfg.dropAndPurgeResetTables(context.Background(), cat, plans)
	require.ErrorContains(t, err, "transient catalog error")
	require.NotContains(t, err.Error(), "re-register")
	require.Contains(t, cat.tables, resetKey(original),
		"rollback must restore the public table before omitting re-register guidance")
}

func TestDropAndPurgeResetTablesDoesNotAdviseReregisterWhenOnlyOtherTableFailsRollback(t *testing.T) {
	cfg := &Config{Warehouse: "s3://warehouse", Namespace: "tpch"}
	regionOriginal := table.Identifier{"tpch", "region"}
	regionTemp := table.Identifier{"tpch", "__stroppy_reset_region_deadbeef"}
	nationOriginal := table.Identifier{"tpch", "nation"}
	nationTemp := table.Identifier{"tpch", "__stroppy_reset_nation_cafebabe"}

	region := fakeResetTable(t, "region", "11111111-1111-1111-1111-111111111111")
	nation := fakeResetTable(t, "nation", "22222222-2222-2222-2222-222222222222")

	var cat *fakeResetCatalog

	cat = &fakeResetCatalog{
		tables: map[string]*table.Table{resetKey(regionTemp): region},
		dropErr: map[string]error{
			resetKey(regionTemp): errors.New("drop failed"),
		},
		dropKeep: map[string]bool{resetKey(regionTemp): true},
		loadErr:  map[string]error{},
		onDrop: func(table.Identifier) {
			cat.loadErr[resetKey(regionTemp)] = errors.New("transient catalog error")
		},
	}
	plans := []resetPlan{
		{
			schemaName:       "region",
			identifier:       regionOriginal,
			tempIdentifier:   regionTemp,
			expected:         IdentityOf(region),
			metadataLocation: region.MetadataLocation(),
		},
		{
			schemaName:       "nation",
			identifier:       nationOriginal,
			tempIdentifier:   nationTemp,
			expected:         IdentityOf(nation),
			metadataLocation: nation.MetadataLocation(),
		},
	}

	err := cfg.dropAndPurgeResetTables(context.Background(), cat, plans)
	require.ErrorContains(t, err, "transient catalog error")
	require.ErrorContains(t, err, "restore nation")
	require.ErrorContains(t, err, nation.MetadataLocation())
	require.NotContains(t, err.Error(), "re-register it",
		"region was restored; only the later failed table should require recovery")
	require.Contains(t, cat.tables, resetKey(regionOriginal))
}
