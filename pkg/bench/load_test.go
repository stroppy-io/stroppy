package bench

import (
	"errors"
	"io"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/stroppy-io/stroppy/v6/pkg/gen"
)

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
