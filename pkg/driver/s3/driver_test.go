package s3

import (
	"context"
	"errors"
	"io"
	"path/filepath"
	"testing"
	"time"

	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"
	parquetfile "github.com/apache/arrow-go/v18/parquet/file"
	"github.com/apache/arrow-go/v18/parquet/pqarrow"
	iceio "github.com/apache/iceberg-go/io"
	"github.com/aws/smithy-go"
	"github.com/stretchr/testify/require"

	"github.com/stroppy-io/stroppy/v6/pkg/config"
	"github.com/stroppy-io/stroppy/v6/pkg/driver"
	"github.com/stroppy-io/stroppy/v6/pkg/gen"
)

func TestParquetRoundTrip(t *testing.T) {
	builder := gen.NewSchemaBuilder()
	id := builder.Int64("id")
	label := builder.Bytes("label", 8)
	value := builder.Float64("value")
	active := builder.Bool("active")
	created := builder.Time("created")
	schema := builder.Build()
	timestamp := time.Date(2026, time.January, 2, 3, 4, 5, 123456000, time.UTC)
	source := gen.NewIndexedSource(schema, gen.New(1), "test", 7, 2,
		func(row gen.Row, entity uint64) error {
			row.SetInt64(id, int64(entity)+1)

			text, err := row.Bytes(label, 5)
			if err != nil {
				return err
			}

			copy(text, "hello")
			row.SetFloat64(value, 1.25)
			row.SetBool(active, true)
			row.SetTime(created, timestamp)

			if entity == 3 {
				row.SetNull(label)
			}

			return nil
		})
	cursor, err := source.Prepare(0, source.Units(), 2)
	require.NoError(t, err)
	prefix := t.TempDir()
	paths, result, err := writeParquetFiles(t.Context(), iceio.LocalFS{}, prefix, 0,
		ArrowSchema(schema), cursor, nil, 7, 0, false)
	require.NoError(t, err)
	require.Len(t, paths, 1)
	require.Equal(t, int64(7), result.rows)
	require.Positive(t, result.bytes)
	require.GreaterOrEqual(t, result.generate, time.Duration(0))
	require.GreaterOrEqual(t, result.write, time.Duration(0))

	file, err := (iceio.LocalFS{}).Open(paths[0])
	require.NoError(t, err)

	defer file.Close()

	stored, err := pqarrow.ReadTable(t.Context(), file, nil, pqarrow.ArrowReadProperties{}, memory.DefaultAllocator)
	require.NoError(t, err)

	defer stored.Release()

	require.Equal(t, int64(7), stored.NumRows())

	reader := array.NewTableReader(stored, 2)
	defer reader.Release()

	var count int64

	for reader.Next() {
		record := reader.RecordBatch()
		for row := range int(record.NumRows()) {
			require.Equal(t, count+1, record.Column(0).(*array.Int64).Value(row))
			require.Equal(t, count == 3, record.Column(1).IsNull(row))

			if count != 3 {
				require.Equal(t, "hello", record.Column(1).(*array.String).Value(row))
			}

			require.InEpsilon(t, 1.25, record.Column(2).(*array.Float64).Value(row), 1e-12)
			require.True(t, record.Column(3).(*array.Boolean).Value(row))
			require.Equal(t, timestamp.UnixMicro(), int64(record.Column(4).(*array.Timestamp).Value(row)))

			count++
		}
	}

	require.NoError(t, reader.Err())
	require.Equal(t, int64(7), count)
}

func TestValidateInsertLocationAcceptsS3Schemes(t *testing.T) {
	for _, location := range []string{"s3://bucket/prefix", "s3a://bucket/prefix"} {
		require.NoError(t, validateInsertLocation(location))
	}

	for _, location := range []string{
		"file:///tmp/test", "s3n://bucket/prefix", "s3://",
		"s3://bucket/prefix?x=1", "s3://bucket/prefix#f",
		"s3a://bucket/prefix?", "s3a://bucket/prefix#",
	} {
		require.ErrorIs(t, validateInsertLocation(location), errLocation)
	}
}

func TestInsertRejectsUnsupportedInputs(t *testing.T) {
	d := &Driver{}
	source := gen.FromRows(1, func(uint64) (struct{ ID int64 }, error) {
		return struct{ ID int64 }{1}, nil
	})
	_, err := d.Insert(t.Context(), nil)
	require.ErrorIs(t, err, driver.ErrNilInsertRequest)
	_, err = d.Insert(t.Context(), &driver.InsertRequest{Source: source, Method: driver.InsertPlainBulk})
	require.ErrorIs(t, err, driver.ErrInsertMethodNotSupported)
	_, err = d.Insert(t.Context(), &driver.InsertRequest{
		Source: source, Method: driver.InsertNative, Table: "file:///tmp/test",
	})
	require.ErrorIs(t, err, errLocation)
	_, err = d.RunQuery(t.Context(), "SELECT 1", nil)
	require.ErrorIs(t, err, errUnsupported)
	_, err = d.Begin(t.Context(), config.TxIsolationLevelNone)
	require.ErrorIs(t, err, errUnsupported)
}

func TestWriterPropagatesErrors(t *testing.T) {
	source := gen.FromRows(1, func(uint64) (struct{ ID int64 }, error) { return struct{ ID int64 }{1}, nil })
	failure := errors.New("source failed")
	prefix := filepath.Join(t.TempDir(), "failed")

	_, _, err := writeParquetFiles(t.Context(), iceio.LocalFS{}, prefix, 0,
		ArrowSchema(source.Schema()), failingCursor{failure}, nil, 1, 0, false)
	require.ErrorIs(t, err, failure)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	_, _, err = writeParquetFiles(ctx, iceio.LocalFS{}, prefix, 0,
		ArrowSchema(source.Schema()), failingCursor{io.EOF}, nil, 1, 0, false)
	require.ErrorIs(t, err, context.Canceled)

	cursor, err := source.Prepare(0, source.Units(), 1)
	require.NoError(t, err)
	_, _, err = writeParquetFiles(t.Context(), closingFS{failure}, "ignored", 0,
		ArrowSchema(source.Schema()), cursor, nil, 10, 0, false)
	require.ErrorIs(t, err, failure)
}

func TestWriteParquetFilesHonorFileRows(t *testing.T) {
	source := gen.FromRows(7, func(entity uint64) (struct{ ID int64 }, error) {
		return struct{ ID int64 }{int64(entity) + 1}, nil
	})
	cursor, err := source.Prepare(0, source.Units(), 3)
	require.NoError(t, err)

	prefix := t.TempDir()
	schema := ArrowSchema(source.Schema())
	paths, result, err := writeParquetFiles(t.Context(), iceio.LocalFS{}, prefix, 0, schema, cursor, nil, 3, 0, false)
	require.NoError(t, err)
	require.Len(t, paths, 3)
	require.Equal(t, int64(7), result.rows)

	var rows int64

	for _, path := range paths {
		file, err := (iceio.LocalFS{}).Open(path)
		require.NoError(t, err)

		table, err := pqarrow.ReadTable(t.Context(), file, nil, pqarrow.ArrowReadProperties{}, memory.DefaultAllocator)
		require.NoError(t, err)

		require.LessOrEqual(t, table.NumRows(), int64(3))
		rows += table.NumRows()
		table.Release()
		require.NoError(t, file.Close())
	}

	require.Equal(t, int64(7), rows)
}

func TestWriteParquetFilesHonorRowGroupRows(t *testing.T) {
	tests := []struct {
		name         string
		rows         int
		batchRows    int
		fileRows     int
		rowGroupRows int
		want         [][]int64
	}{
		{"fills across batches", 10, 3, 10, 4, [][]int64{{4, 4, 2}}},
		{"exact row group boundary", 8, 4, 8, 4, [][]int64{{4, 4}}},
		{"caps row group at file rows", 12, 5, 5, 10, [][]int64{{5}, {5}, {2}}},
		{"default row group capped at file rows", 9, 4, 4, 0, [][]int64{{4}, {4}, {1}}},
		{"multiple row groups per file", 11, 4, 8, 3, [][]int64{{3, 3, 2}, {3}}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			source := gen.FromRows(int64(tt.rows), func(entity uint64) (struct{ ID int64 }, error) {
				return struct{ ID int64 }{int64(entity) + 1}, nil
			})
			cursor, err := source.Prepare(0, source.Units(), tt.batchRows)
			require.NoError(t, err)

			paths, result, err := writeParquetFiles(t.Context(), iceio.LocalFS{}, t.TempDir(), 0,
				ArrowSchema(source.Schema()), cursor, nil, tt.fileRows, tt.rowGroupRows, false)
			require.NoError(t, err)
			require.Equal(t, int64(tt.rows), result.rows)
			require.Len(t, paths, len(tt.want))

			for index, path := range paths {
				require.Equal(t, tt.want[index], parquetRowGroupRows(t, path))
			}
		})
	}
}

func TestEffectiveRowGroupRows(t *testing.T) {
	tests := []struct {
		name         string
		fileRows     int
		rowGroupRows int
		want         int
	}{
		{"default capped by default file", defaultFileRows, 0, defaultFileRows},
		{"default uncapped by large file", 2_000_000, 0, defaultRowGroupRows},
		{"explicit capped by file", 65536, 1_000_000, 65536},
		{"explicit below file", 2_000_000, 500_000, 500_000},
		{"negative uses default capped by file", 100, -1, 100},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, effectiveRowGroupRows(tt.fileRows, tt.rowGroupRows))
		})
	}
}

func parquetRowGroupRows(t *testing.T, path string) []int64 {
	t.Helper()

	reader, err := parquetfile.OpenParquetFile(path, false)
	require.NoError(t, err)

	defer func() { require.NoError(t, reader.Close()) }()

	rows := make([]int64, reader.NumRowGroups())
	for index := range rows {
		rows[index] = reader.RowGroup(index).NumRows()
	}

	return rows
}

type failingCursor struct{ err error }

func (c failingCursor) Next() (*gen.Batch, error) { return nil, c.err }

type closingFS struct{ err error }

func (f closingFS) Open(string) (iceio.File, error)         { return nil, f.err }
func (f closingFS) Remove(string) error                     { return nil }
func (f closingFS) Create(string) (iceio.FileWriter, error) { return closingWriter(f), nil }
func (f closingFS) WriteFile(string, []byte) error          { return f.err }

type closingWriter struct{ err error }

func (closingWriter) Write(p []byte) (int, error)           { return len(p), nil }
func (f closingWriter) Close() error                        { return f.err }
func (f closingWriter) ReadFrom(r io.Reader) (int64, error) { return io.Copy(io.Discard, r) }

func TestClassifyS3ErrorMarksRetriableErrors(t *testing.T) {
	cases := []struct {
		name string
		err  error
	}{
		{"slow down", apiError{code: "SlowDown"}},
		{"service unavailable code", apiError{code: "ServiceUnavailable"}},
		{"http 503", statusError{status: 503}},
		{"http 429", statusError{status: 429}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			facts := (&Driver{}).ClassifyError(tc.err)
			require.Equal(t, driver.ErrorKindTransient, facts.Kind)
			require.True(t, facts.Backoff)
			require.True(t, IsTransient(tc.err))
		})
	}

	require.False(t, IsTransient(context.Canceled))
	require.Equal(t, driver.ErrorKindCanceled, (&Driver{}).ClassifyError(context.Canceled).Kind)
}

type apiError struct{ code string }

func (e apiError) Error() string                 { return e.code }
func (e apiError) ErrorCode() string             { return e.code }
func (e apiError) ErrorMessage() string          { return e.code }
func (e apiError) ErrorFault() smithy.ErrorFault { return smithy.FaultServer }

type statusError struct{ status int }

func (e statusError) Error() string       { return "status" }
func (e statusError) HTTPStatusCode() int { return e.status }
