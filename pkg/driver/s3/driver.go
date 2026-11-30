package s3

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/decimal128"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/apache/arrow-go/v18/parquet"
	"github.com/apache/arrow-go/v18/parquet/compress"
	"github.com/apache/arrow-go/v18/parquet/pqarrow"
	iceio "github.com/apache/iceberg-go/io"
	"github.com/aws/smithy-go"
	"github.com/google/uuid"

	"github.com/stroppy-io/stroppy/v6/pkg/config"
	"github.com/stroppy-io/stroppy/v6/pkg/driver"
	"github.com/stroppy-io/stroppy/v6/pkg/driver/common"
	"github.com/stroppy-io/stroppy/v6/pkg/driver/insertprogress"
	"github.com/stroppy-io/stroppy/v6/pkg/driver/stats"
	"github.com/stroppy-io/stroppy/v6/pkg/gen"

	_ "github.com/apache/iceberg-go/io/gocloud/s3"
)

// Larger default chunks give lakehouse readers fewer, more useful Parquet files.
const defaultFileRows = 1 << 16

var (
	errUnsupported = errors.New("s3: SQL queries and transactions are not supported")
	errLocation    = errors.New("s3: insert table must be an s3://bucket/prefix location")
	errValue       = errors.New("s3: generated value does not match Parquet column type")
)

type Driver struct{ properties map[string]string }

func init() { driver.RegisterDriver(config.DriverTypeS3, NewDriver) }

func NewDriver(_ context.Context, opts driver.Options) (driver.Driver, error) {
	properties := map[string]string{}

	if opts.Config != nil {
		if opts.Config.URL != "" && opts.Config.URL != "s3://" {
			endpoint, err := url.Parse(opts.Config.URL)
			if err != nil || (endpoint.Scheme != "http" && endpoint.Scheme != "https") || endpoint.Host == "" {
				return nil, fmt.Errorf("%w: endpoint must be an HTTP or HTTPS URL", errLocation)
			}

			properties[iceio.S3EndpointURL] = opts.Config.URL
		}

		if user := opts.Config.GetAuthUser(); user != "" {
			properties[iceio.S3AccessKeyID] = user
			properties[iceio.S3SecretAccessKey] = opts.Config.GetAuthPassword()
		}
	}

	return &Driver{properties: properties}, nil
}

func ArrowSchema(schema gen.Schema) *arrow.Schema {
	names, kinds := schema.ColumnNames(), schema.ColumnKinds()

	fields := make([]arrow.Field, len(names))
	for i, name := range names {
		var dataType arrow.DataType

		switch kinds[i] {
		case gen.KindInt64:
			dataType = arrow.PrimitiveTypes.Int64
		case gen.KindFloat64:
			dataType = arrow.PrimitiveTypes.Float64
		case gen.KindBool:
			dataType = arrow.FixedWidthTypes.Boolean
		case gen.KindBytes:
			dataType = arrow.BinaryTypes.String
		case gen.KindTime:
			dataType = &arrow.TimestampType{Unit: arrow.Microsecond, TimeZone: "UTC"}
		}

		fields[i] = arrow.Field{Name: name, Type: dataType, Nullable: true}
	}

	return arrow.NewSchema(fields, nil)
}

// RowConverter rewrites a materialized row in place into the Go values the
// Parquet builders accept. A nil converter keeps the source row unchanged.
type RowConverter func(row []any) error

// TextRowConverter parses canonical text cells into the Go values matching the
// Arrow schema. It is the bridge for TPC-style generators whose batch sources
// emit one canonical string per column rather than typed values.
func TextRowConverter(schema *arrow.Schema) RowConverter {
	return func(row []any) error {
		if len(row) != schema.NumFields() {
			return fmt.Errorf("%w: row has %d cells, schema has %d", errValue, len(row), schema.NumFields())
		}

		for i, value := range row {
			if value == nil {
				continue
			}

			text, ok := value.(string)
			if !ok {
				return fmt.Errorf("%w: column %d is %T, want string", errValue, i, value)
			}

			field := schema.Field(i)

			converted, err := convertTextCell(&field, text)
			if err != nil {
				return fmt.Errorf("%w: column %d %q: %w", errValue, i, text, err)
			}

			row[i] = converted
		}

		return nil
	}
}

func convertTextCell(field *arrow.Field, text string) (any, error) {
	switch typ := field.Type.(type) {
	case *arrow.StringType, *arrow.LargeStringType:
		return text, nil
	case *arrow.Int32Type:
		parsed, err := strconv.ParseInt(strings.TrimSpace(text), 10, 32)
		if err != nil {
			return nil, err
		}

		return int32(parsed), nil
	case *arrow.Int64Type:
		parsed, err := strconv.ParseInt(strings.TrimSpace(text), 10, 64)
		if err != nil {
			return nil, err
		}

		return parsed, nil
	case *arrow.Float64Type:
		parsed, err := strconv.ParseFloat(strings.TrimSpace(text), 64)
		if err != nil {
			return nil, err
		}

		return parsed, nil
	case *arrow.Date32Type:
		parsed, err := time.Parse("2006-01-02", strings.TrimSpace(text))
		if err != nil {
			return nil, err
		}

		return arrow.Date32FromTime(parsed), nil
	case *arrow.Decimal128Type:
		parsed, err := decimal128.FromString(strings.TrimSpace(text), typ.Precision, typ.Scale)
		if err != nil {
			return nil, err
		}

		return parsed, nil
	default:
		return nil, fmt.Errorf("%w: unsupported Arrow type %s", errValue, field.Type)
	}
}

func (d *Driver) Insert(ctx context.Context, req *driver.InsertRequest) (*stats.Query, error) {
	if err := driver.ValidateInsert(req); err != nil {
		return nil, err
	}

	if req.Method != driver.InsertNative {
		return nil, driver.ErrInsertMethodNotSupported
	}

	start := time.Now()

	result, err := InsertTyped(ctx, d.properties, req.Table,
		ArrowSchema(req.Source.Schema()), req.Source, InsertOptions{Workers: req.Workers})
	if err != nil {
		return nil, err
	}

	return &stats.Query{Rows: result.Rows, Elapsed: time.Since(start)}, nil
}

// InsertOptions controls a typed Parquet load. FileRows is the number of rows
// per Parquet file; zero uses defaultFileRows.
type InsertOptions struct {
	Workers  int
	FileRows int
	Convert  RowConverter
}

// InsertResult reports the uploaded files and the split between generation and
// writing. The writer may buffer, so Bytes counts what the Parquet writer emitted.
type InsertResult struct {
	Paths           []string
	Rows            int64
	Bytes           int64
	GenerateSeconds float64
	WriteSeconds    float64
}

// InsertTyped streams source batches as Parquet files under location and returns
// the uploaded paths. It exists for workloads that need the files themselves
// (Iceberg snapshot commits) or that emit canonical text rows rather than typed
// generator batches.
func InsertTyped(
	ctx context.Context,
	properties map[string]string,
	location string,
	schema *arrow.Schema,
	source gen.BatchSource,
	options InsertOptions,
) (*InsertResult, error) {
	parsed, err := url.Parse(location)
	if err != nil || parsed.Scheme != "s3" || parsed.Host == "" || parsed.RawQuery != "" || parsed.Fragment != "" {
		return nil, errLocation
	}

	workers := options.Workers
	if workers < 1 {
		workers = 1
	}

	fileRows := options.FileRows
	if fileRows < 1 {
		fileRows = defaultFileRows
	}

	fs, err := iceio.LoadFS(ctx, properties, location)
	if err != nil {
		return nil, err
	}

	writer, ok := fs.(iceio.WriteFileIO)
	if !ok {
		return nil, errLocation
	}

	if closer, canClose := fs.(io.Closer); canClose {
		defer closer.Close()
	}

	prefix := strings.TrimRight(location, "/") + "/" + uuid.NewString()

	var (
		paths   []string
		result  InsertResult
		statsMu sync.Mutex
	)

	rows, err := common.RunParallelBatch(ctx, source, workers, fileRows,
		func(workerCtx context.Context, chunk common.Chunk, cursor gen.Cursor) error {
			path := fmt.Sprintf("%s-%05d.parquet", prefix, chunk.Index)
			fileStart := time.Now()

			chunkStats, err := writeParquet(workerCtx, writer, path, schema, cursor, options.Convert)
			if err != nil {
				return err
			}

			insertprogress.AddConfirmed(workerCtx, chunkStats.rows)
			insertprogress.AddBatch(workerCtx, chunkStats.rows, time.Since(fileStart))

			statsMu.Lock()

			paths = append(paths, path)
			result.Bytes += chunkStats.bytes
			result.GenerateSeconds += chunkStats.generate.Seconds()
			result.WriteSeconds += chunkStats.write.Seconds()
			statsMu.Unlock()

			return nil
		})
	if err != nil {
		return nil, err
	}

	result.Paths = paths
	result.Rows = rows

	return &result, nil
}

type chunkStats struct {
	rows     int64
	bytes    int64
	generate time.Duration
	write    time.Duration
}

// countingFileWriter measures the Parquet bytes written to the backing object
// store writer, including bytes emitted while closing its trailer.
type countingFileWriter struct {
	writer iceio.FileWriter
	bytes  int64
}

func (c *countingFileWriter) Write(p []byte) (int, error) {
	n, err := c.writer.Write(p)
	c.bytes += int64(n)

	return n, err
}

func (c *countingFileWriter) ReadFrom(reader io.Reader) (int64, error) {
	n, err := c.writer.ReadFrom(reader)
	c.bytes += n

	return n, err
}

func (c *countingFileWriter) Close() error { return c.writer.Close() }

func writeParquet(
	ctx context.Context,
	fs iceio.WriteFileIO,
	path string,
	schema *arrow.Schema,
	cursor gen.Cursor,
	convert RowConverter,
) (output chunkStats, retErr error) {
	file, err := fs.Create(path)
	if err != nil {
		return output, err
	}

	counter := &countingFileWriter{writer: file}

	writer, err := pqarrow.NewFileWriter(schema, counter,
		parquet.NewWriterProperties(parquet.WithCompression(compress.Codecs.Snappy)),
		pqarrow.DefaultWriterProps())
	if err != nil {
		return output, errors.Join(err, file.Close())
	}
	// Parquet closes the object writer after its footer, completing the S3 upload.
	defer func() {
		started := time.Now()
		retErr = errors.Join(retErr, writer.Close())
		output.write += time.Since(started)
		output.bytes = counter.bytes
	}()

	builder := array.NewRecordBuilder(memory.DefaultAllocator, schema)
	defer builder.Release()

	generated := insertprogress.NewGeneratedRowCounter(ctx)
	defer generated.Flush()

	for {
		if err := ctx.Err(); err != nil {
			return output, err
		}

		nextStarted := time.Now()
		batch, err := cursor.Next()
		output.generate += time.Since(nextStarted)

		if errors.Is(err, io.EOF) {
			break
		}

		if err != nil {
			return output, err
		}

		if err := appendBatch(builder, batch, convert); err != nil {
			return output, err
		}

		generated.Add(int64(batch.Len()))

		writeStarted := time.Now()
		record := builder.NewRecordBatch()
		err = writer.Write(record)
		record.Release()

		output.write += time.Since(writeStarted)

		if err != nil {
			return output, err
		}

		output.rows += int64(batch.Len())
	}

	return output, ctx.Err()
}

func appendBatch(builder *array.RecordBuilder, batch *gen.Batch, convert RowConverter) error {
	values := make([]any, len(builder.Fields()))
	for row := range batch.Len() {
		batch.MaterializeRow(row, values)

		if convert != nil {
			if err := convert(values); err != nil {
				return err
			}
		}

		for col, value := range values {
			if value == nil {
				builder.Field(col).AppendNull()

				continue
			}

			if err := appendValue(builder.Field(col), value); err != nil {
				return err
			}
		}
	}

	return nil
}

func appendValue(builder array.Builder, value any) error {
	switch b := builder.(type) {
	case *array.Int32Builder:
		v, ok := value.(int32)
		if ok {
			b.Append(v)

			return nil
		}
	case *array.Int64Builder:
		v, ok := value.(int64)
		if ok {
			b.Append(v)

			return nil
		}
	case *array.Float64Builder:
		v, ok := value.(float64)
		if ok {
			b.Append(v)

			return nil
		}
	case *array.BooleanBuilder:
		v, ok := value.(bool)
		if ok {
			b.Append(v)

			return nil
		}
	case *array.StringBuilder:
		v, ok := value.(string)
		if ok {
			b.Append(v)

			return nil
		}
	case *array.Date32Builder:
		v, ok := value.(arrow.Date32)
		if ok {
			b.Append(v)

			return nil
		}
	case *array.Decimal128Builder:
		v, ok := value.(decimal128.Num)
		if ok {
			b.Append(v)

			return nil
		}
	case *array.TimestampBuilder:
		v, ok := value.(time.Time)
		if ok {
			b.Append(arrow.Timestamp(v.UnixMicro()))

			return nil
		}
	}

	return errValue
}

func (*Driver) RunQuery(context.Context, string, map[string]any) (*driver.QueryResult, error) {
	return nil, errUnsupported
}

func (*Driver) Begin(context.Context, config.TxIsolationLevel) (driver.Tx, error) {
	return nil, errUnsupported
}

func (*Driver) ClassifyError(err error) driver.ErrorFacts { return classifyS3Error(err) }

// IsTransient reports whether an S3 error is worth retrying from a fresh source.
func IsTransient(err error) bool {
	return classifyS3Error(err).Kind == driver.ErrorKindTransient
}

func classifyS3Error(err error) driver.ErrorFacts {
	if err == nil {
		return driver.ErrorFacts{}
	}

	facts := driver.DefaultErrorFacts(err)
	if facts.Kind != driver.ErrorKindUnknown {
		return facts
	}

	var apiErr smithy.APIError
	if errors.As(err, &apiErr) {
		switch apiErr.ErrorCode() {
		case "SlowDown", "ServiceUnavailable", "InternalError", "RequestTimeout",
			"Throttling", "ThrottlingException", "TooManyRequestsException":
			return driver.ErrorFacts{Kind: driver.ErrorKindTransient, Backoff: true}
		}
	}

	var statusErr interface{ HTTPStatusCode() int }
	if errors.As(err, &statusErr) {
		switch statusErr.HTTPStatusCode() {
		case http.StatusRequestTimeout, http.StatusTooManyRequests, http.StatusInternalServerError,
			http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
			return driver.ErrorFacts{Kind: driver.ErrorKindTransient, Backoff: true}
		}
	}

	return facts
}

func (*Driver) Teardown(context.Context) error { return nil }
