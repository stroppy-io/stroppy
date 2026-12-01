package simple_s3

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/stroppy-io/stroppy/v6/pkg/bench"
)

func TestDescriptionIsOffline(t *testing.T) {
	description, err := bench.DescribeTest(Test)
	require.NoError(t, err)
	require.Equal(t, "simple-s3", description.Name)
	require.Equal(t, []bench.DriverDescription{{Name: "default", Kind: bench.DriverS3}}, description.Drivers)
}

func TestRowsSource(t *testing.T) {
	source := rowsSource(7)
	require.Equal(t, []string{"id", "label", "value"}, source.Schema().ColumnNames())
	cursor, err := source.Prepare(3, 2, 1)
	require.NoError(t, err)

	row := make([]any, 3)

	for _, id := range []int64{4, 5} {
		batch, err := cursor.Next()
		require.NoError(t, err)
		batch.MaterializeRow(0, row)
		require.Equal(t, id, row[0])
		require.Equal(t, valueField().Int64(uint64(id-1), 0, valueMax), row[2])
	}
}

func TestRejectsInvalidWarehouse(t *testing.T) {
	for _, warehouse := range []string{"file:///tmp/data", "s3://", "s3://bucket/path?query=1"} {
		w := workload{warehouse: warehouse, namespace: "stroppy"}
		require.ErrorIs(t, w.validate(), errConfiguration)
	}
}
