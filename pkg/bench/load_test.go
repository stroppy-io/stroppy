package bench

import (
	"context"
	"errors"
	"io"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/stroppy-io/stroppy/v6/pkg/config"
	"github.com/stroppy-io/stroppy/v6/pkg/driver"
	"github.com/stroppy-io/stroppy/v6/pkg/driver/stats"
	"github.com/stroppy-io/stroppy/v6/pkg/gen"
)

type canceledLoadRows struct{ driver.Rows }

func (*canceledLoadRows) Next() bool    { return true }
func (*canceledLoadRows) Values() []any { return nil }
func (*canceledLoadRows) Err() error    { return context.Canceled }
func (*canceledLoadRows) Close() error  { return nil }

type canceledLoadTx struct{ driver.Tx }

func (*canceledLoadTx) RunQuery(context.Context, string, map[string]any) (*driver.QueryResult, error) {
	return &driver.QueryResult{Rows: &canceledLoadRows{}}, nil
}

func TestLoadReadReturnsCursorError(t *testing.T) {
	_, _, err := loadReadLocked(t.Context(), &canceledLoadTx{}, "scope", "state", " FOR SHARE")
	require.ErrorIs(t, err, context.Canceled)
}

func TestSharedLoadOwnership(t *testing.T) {
	load := &Load{spec: LoadSpec{Workload: "tpcc", RangeStart: 2, RangeEnd: 2}}
	owner := loadOwner{Workload: "tpcc", Start: 1, End: 1}
	require.True(t, load.ownerConflicts(owner, LoadTable{Shared: true}))
	require.False(t, load.ownerConflicts(owner, LoadTable{Shared: true, Skip: true}))
	require.False(t, load.ownerConflicts(owner, LoadTable{}))
}

func TestLoadScopeIsByteExact(t *testing.T) {
	require.NotEqual(t, loadScope("tpcc", "Population-A"), loadScope("tpcc", "population-a"))
}

func TestLoadChunkCountDoesNotOverflow(t *testing.T) {
	const maximum = int64(1<<63 - 1)
	require.Equal(t, int64(1), loadChunks(100, maximum))
	require.Zero(t, loadChunks(0, maximum))
}

func TestLoadOptionsValidate(t *testing.T) {
	for _, options := range []LoadOptions{
		{Resume: true},
		{Disabled: true, ID: "test"},
		{Disabled: true, Resume: true},
		{ID: "unsafe/name", ChunkUnits: 1, MaxAttempts: 1},
		{ID: "test", ChunkUnits: 0, MaxAttempts: 1},
		{ID: "test", ChunkUnits: 1, MaxAttempts: 0},
	} {
		require.Error(t, options.Validate())
	}

	require.NoError(t, (LoadOptions{}).Validate())
	require.NoError(t, (LoadOptions{Disabled: true}).Validate())
	require.NoError(t, (LoadOptions{ID: "test-1", ChunkUnits: 1, MaxAttempts: 1}).Validate())
}

func TestLoadRecoveryParameterOptOut(t *testing.T) {
	defaultDef := newDef(ParamInputs{}, false)
	defaultDef.environment = map[string]string{}
	require.False(t, LoadParameters(&defaultDef.Param).Disabled)

	disabledDef := newDef(ParamInputs{CLI: map[string]string{"load-recovery": "false"}}, false)
	disabledDef.environment = map[string]string{}
	disabled := LoadParameters(&disabledDef.Param)
	require.True(t, disabled.Disabled)
	require.NoError(t, disabled.Validate())

	conflictDef := newDef(ParamInputs{CLI: map[string]string{"load-recovery": "false", "load-id": "test"}}, false)
	conflictDef.environment = map[string]string{}
	require.ErrorContains(t, LoadParameters(&conflictDef.Param).Validate(), "load-recovery=false")
}

func TestRecoverLoadRejectsDisabledRecoveryWithID(t *testing.T) {
	options := LoadOptions{ID: "test", Disabled: true, ChunkUnits: 1, MaxAttempts: 1}
	_, err := (&Bench{}).RecoverLoad(t.Context(), options, &LoadSpec{Workload: "tpcc", Generator: "v1"})
	require.ErrorContains(t, err, "load-recovery=false")
}

type fabricatedLoadRows struct{ consumed bool }

func (r *fabricatedLoadRows) Columns() []string { return []string{"value"} }
func (r *fabricatedLoadRows) Next() bool {
	if r.consumed {
		return false
	}

	r.consumed = true

	return true
}
func (r *fabricatedLoadRows) Values() []any       { return []any{int64(1)} }
func (r *fabricatedLoadRows) ReadAll(int) [][]any { return [][]any{{int64(1)}} }
func (r *fabricatedLoadRows) Err() error          { return nil }
func (r *fabricatedLoadRows) Close() error        { return nil }

type fabricatedLoadTx struct{}

func (*fabricatedLoadTx) RunQuery(context.Context, string, map[string]any) (*driver.QueryResult, error) {
	return &driver.QueryResult{Rows: &fabricatedLoadRows{}}, nil
}
func (*fabricatedLoadTx) Commit(context.Context) error   { return nil }
func (*fabricatedLoadTx) Rollback(context.Context) error { return nil }
func (*fabricatedLoadTx) Isolation() config.TxIsolationLevel {
	return config.TxIsolationLevelReadCommitted
}

func (*fabricatedLoadTx) Insert(context.Context, *driver.InsertRequest) (*stats.Query, error) {
	return nil, errors.New("unused")
}

func (*fabricatedLoadTx) InspectLoadTable(context.Context, string) (string, error) {
	return "", errors.New("unused")
}

type fabricatedLoadDriver struct {
	metadata   bool
	hasCalls   atomic.Int64
	beginCalls atomic.Int64
}

func (*fabricatedLoadDriver) Insert(context.Context, *driver.InsertRequest) (*stats.Query, error) {
	return nil, errors.New("unused")
}

func (*fabricatedLoadDriver) RunQuery(context.Context, string, map[string]any) (*driver.QueryResult, error) {
	return nil, errors.New("unused")
}

func (*fabricatedLoadDriver) Begin(context.Context, config.TxIsolationLevel) (driver.Tx, error) {
	return nil, errors.New("unused")
}

func (*fabricatedLoadDriver) ClassifyError(err error) driver.ErrorFacts {
	return driver.DefaultErrorFacts(err)
}
func (*fabricatedLoadDriver) Teardown(context.Context) error { return nil }
func (*fabricatedLoadDriver) EnsureLoadMetadata(context.Context) error {
	return nil
}

func (d *fabricatedLoadDriver) HasLoadMetadata(context.Context) (bool, error) {
	d.hasCalls.Add(1)

	return d.metadata, nil
}

func (d *fabricatedLoadDriver) BeginLoad(context.Context) (driver.LoadTx, error) {
	d.beginCalls.Add(1)

	return &fabricatedLoadTx{}, nil
}
func (*fabricatedLoadDriver) FinalizeLoadDDL(context.Context, string) error { return nil }

func newLoadTestBench(t *testing.T, drv *fabricatedLoadDriver) *Bench {
	t.Helper()
	root := newRuntimeTestRoot(t)

	return &Bench{
		root: root,
		vu:   &VU{root: root, vuid: 1, ctx: t.Context()},
		drv:  drv,
		cfg:  &config.DriverConfig{DriverType: config.DriverTypePostgres},
		lg:   zap.NewNop(),
	}
}

func TestActivateLoadsOptOutSkipsMetadataFence(t *testing.T) {
	driverWithMetadata := &fabricatedLoadDriver{metadata: true}
	b := newLoadTestBench(t, driverWithMetadata)
	err := b.ActivateLoads(t.Context(), "tpcc", 1, 1)
	require.ErrorContains(t, err, "invalid load metadata value")
	require.Equal(t, int64(1), driverWithMetadata.hasCalls.Load())
	require.Equal(t, int64(1), driverWithMetadata.beginCalls.Load())

	driverWithoutFence := &fabricatedLoadDriver{metadata: true}
	b = newLoadTestBench(t, driverWithoutFence)
	require.NoError(t, b.ActivateLoads(t.Context(), "tpcc", 1, 1, LoadOptions{Disabled: true}))
	require.Zero(t, driverWithoutFence.hasCalls.Load())
	require.Zero(t, driverWithoutFence.beginCalls.Load())
}

func TestLoadRangePreservesSourceCoordinates(t *testing.T) {
	builder := gen.NewSchemaBuilder()
	id := builder.Int64("id")
	source := gen.NewIndexedSource(builder.Build(), gen.Root{}, "load-range", 20, 2,
		func(row gen.Row, entity uint64) error {
			row.SetInt64(id, int64(entity))

			return nil
		})
	bounded := loadRange{source, 7, 5}
	require.Equal(t, int64(5), bounded.Units())
	cursor, err := bounded.Prepare(1, 3, 2)
	require.NoError(t, err)

	var got []any

	for {
		batch, err := cursor.Next()
		if errors.Is(err, io.EOF) {
			break
		}

		require.NoError(t, err)

		for index := range batch.Len() {
			row := make([]any, 1)
			batch.MaterializeRow(index, row)
			got = append(got, row[0])
		}
	}

	require.Equal(t, []any{int64(8), int64(9), int64(10)}, got)

	_, err = bounded.Prepare(0, 6, 2)
	require.ErrorIs(t, err, gen.ErrPrepareRange)
	_, err = bounded.Prepare(-1, 1, 2)
	require.ErrorIs(t, err, gen.ErrPrepareRange)
}
