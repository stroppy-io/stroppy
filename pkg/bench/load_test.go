package bench

import (
	"context"
	"errors"
	"io"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/stroppy-io/stroppy/v6/pkg/driver"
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
		{ID: "unsafe/name", ChunkUnits: 1, MaxAttempts: 1},
		{ID: "test", ChunkUnits: 0, MaxAttempts: 1},
		{ID: "test", ChunkUnits: 1, MaxAttempts: 0},
	} {
		require.Error(t, options.Validate())
	}

	require.NoError(t, (LoadOptions{}).Validate())
	require.NoError(t, (LoadOptions{ID: "test-1", ChunkUnits: 1, MaxAttempts: 1}).Validate())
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
