package impala

import (
	"context"
	"crypto/tls"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/apache/thrift/lib/go/thrift"
	"github.com/beltran/gohive/v2"
	"github.com/beltran/gohive/v2/hiveserver"
)

var errHS2 = errors.New("impala: HS2 operation failed")

const (
	hs2CleanupTimeout = 5 * time.Second
	hs2BufferSize     = 4096
	hs2MaxMessageSize = 0x7fffffff
	hs2PollInterval   = 100 * time.Millisecond
	hs2FetchRows      = 1024
	hs2NullBits       = 8
)

type hs2Client interface {
	ExecuteStatement(ctx context.Context, req *hiveserver.TExecuteStatementReq) (*hiveserver.TExecuteStatementResp, error)
	GetOperationStatus(
		ctx context.Context, req *hiveserver.TGetOperationStatusReq,
	) (*hiveserver.TGetOperationStatusResp, error)
	GetResultSetMetadata(
		ctx context.Context, req *hiveserver.TGetResultSetMetadataReq,
	) (*hiveserver.TGetResultSetMetadataResp, error)
	FetchResults(ctx context.Context, req *hiveserver.TFetchResultsReq) (*hiveserver.TFetchResultsResp, error)
	CloseOperation(ctx context.Context, req *hiveserver.TCloseOperationReq) (*hiveserver.TCloseOperationResp, error)
	CloseSession(ctx context.Context, req *hiveserver.TCloseSessionReq) (*hiveserver.TCloseSessionResp, error)
}

type hs2Connector struct{ dsn string }

func (c hs2Connector) Driver() driver.Driver { return &gohive.Driver{} }

// gohive v2.1.0 hides operation handles and does not wait for Impala's
// asynchronous statements. Own the HS2 lifecycle so success means completion.
func (c hs2Connector) Connect(ctx context.Context) (driver.Conn, error) {
	dsn, err := gohive.ParseDSN(c.dsn)
	if err != nil {
		return nil, err
	}

	transport, err := hs2Transport(ctx, dsn)
	if err != nil {
		return nil, err
	}

	client := hiveserver.NewTCLIServiceClientFactory(transport, thrift.NewTBinaryProtocolFactoryConf(nil))

	stop := context.AfterFunc(ctx, func() { _ = transport.Close() })
	defer stop()

	configuration := make(map[string]string, len(dsn.HiveConfiguration)+1)
	for key, value := range dsn.HiveConfiguration {
		configuration[key] = value
	}

	configuration["use:database"] = dsn.Database

	response, err := client.OpenSession(ctx, &hiveserver.TOpenSessionReq{
		ClientProtocol: hiveserver.TProtocolVersion_HIVE_CLI_SERVICE_PROTOCOL_V6,
		Username:       &dsn.Username, Password: &dsn.Password, Configuration: configuration,
	})
	if err == nil {
		err = hs2Status(response.GetStatus())
	}

	if err != nil {
		return nil, errors.Join(err, transport.Close())
	}

	return &hs2Conn{client: client, transport: transport, session: response.SessionHandle}, nil
}

//nolint:gocognit // transport setup preserves the URL's TLS and SASL choices.
func hs2Transport(ctx context.Context, dsn *gohive.DSN) (thrift.TTransport, error) {
	var tlsConfig *tls.Config

	if dsn.SSLCertFile != "" || dsn.SSLKeyFile != "" {
		certificate, err := tls.LoadX509KeyPair(dsn.SSLCertFile, dsn.SSLKeyFile)
		if err != nil {
			return nil, err
		}

		tlsConfig = &tls.Config{
			MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{certificate},
			InsecureSkipVerify: dsn.SSLInsecureSkip, //nolint:gosec // explicitly selected by the connection URL.
		}
	}

	address := net.JoinHostPort(dsn.Host, strconv.Itoa(dsn.Port))
	if dsn.TransportMode == "http" {
		if dsn.Auth != "NONE" {
			return nil, fmt.Errorf("%w: HTTP transport requires auth=NONE", errHS2)
		}

		scheme := "http"
		if tlsConfig != nil {
			scheme = "https"
		}

		endpoint := &url.URL{
			Scheme: scheme, Host: address, Path: "/cliservice",
			User: url.UserPassword(dsn.Username, dsn.Password),
		}

		return thrift.NewTHttpClientWithOptions(endpoint.String(), thrift.THttpClientOptions{
			Client: &http.Client{Transport: &http.Transport{TLSClientConfig: tlsConfig}},
		})
	}

	if dsn.TransportMode != "binary" {
		return nil, fmt.Errorf("%w: unknown transport %q", errHS2, dsn.TransportMode)
	}

	var dialer net.Dialer

	connection, err := dialer.DialContext(ctx, "tcp", address)
	if err != nil {
		return nil, err
	}

	if tlsConfig != nil {
		tlsConfig.ServerName = dsn.Host

		secured := tls.Client(connection, tlsConfig)
		if err := secured.HandshakeContext(ctx); err != nil {
			return nil, errors.Join(err, connection.Close())
		}

		connection = secured
	}

	socket := thrift.NewTSocketFromConnConf(connection, &thrift.TConfiguration{})
	if dsn.Auth == "NOSASL" {
		return thrift.NewTBufferedTransport(socket, hs2BufferSize), nil
	}

	mechanism := "PLAIN"
	if dsn.Auth == "KERBEROS" {
		mechanism = "GSSAPI"
	} else if dsn.Auth != "NONE" && dsn.Auth != "LDAP" && dsn.Auth != "CUSTOM" {
		return nil, errors.Join(fmt.Errorf("%w: unknown auth %q", errHS2, dsn.Auth), socket.Close())
	}

	transport, err := gohive.NewTSaslTransport(socket, dsn.Host, mechanism, map[string]string{
		"username": dsn.Username, "password": dsn.Password, "service": dsn.Service,
	}, hs2MaxMessageSize)
	if err == nil && !transport.IsOpen() {
		err = transport.Open()
	}

	if err != nil {
		return nil, errors.Join(err, socket.Close())
	}

	return transport, nil
}

type hs2Conn struct {
	client    hs2Client
	transport thrift.TTransport
	session   *hiveserver.TSessionHandle
}

func (*hs2Conn) Prepare(string) (driver.Stmt, error) { return nil, errBoundArgs }
func (*hs2Conn) Begin() (driver.Tx, error)           { return nil, errUnsupported }
func (c *hs2Conn) IsValid() bool                     { return c.transport.IsOpen() }
func (c *hs2Conn) Close() error {
	ctx, cancel := context.WithTimeout(context.Background(), hs2CleanupTimeout)
	defer cancel()

	stop := context.AfterFunc(ctx, func() { _ = c.transport.Close() })
	defer stop()

	_, err := c.client.CloseSession(ctx, &hiveserver.TCloseSessionReq{SessionHandle: c.session})

	return errors.Join(err, c.transport.Close())
}

func hs2Status(status *hiveserver.TStatus) error {
	if status == nil {
		return fmt.Errorf("%w: missing status", errHS2)
	}

	switch status.StatusCode {
	case hiveserver.TStatusCode_SUCCESS_STATUS, hiveserver.TStatusCode_SUCCESS_WITH_INFO_STATUS:
		return nil
	default:
		return fmt.Errorf("%w: %s", errHS2, status.GetErrorMessage())
	}
}

func (c *hs2Conn) execute(
	ctx context.Context, query string, args []driver.NamedValue,
) (*hiveserver.TOperationHandle, error) {
	if len(args) > 0 {
		return nil, errBoundArgs
	}

	stop := context.AfterFunc(ctx, func() { _ = c.transport.Close() })
	defer stop()

	response, err := c.client.ExecuteStatement(ctx, &hiveserver.TExecuteStatementReq{
		SessionHandle: c.session, Statement: query, RunAsync: true,
	})
	if err != nil {
		return nil, err
	}

	if err := hs2Status(response.GetStatus()); err != nil {
		return nil, err
	}

	handle := response.OperationHandle
	if handle == nil {
		return nil, fmt.Errorf("%w: missing operation handle", errHS2)
	}

	if err := c.wait(ctx, handle); err != nil {
		return nil, errors.Join(err, c.closeOperation(handle))
	}

	return handle, nil
}

func (c *hs2Conn) wait(ctx context.Context, handle *hiveserver.TOperationHandle) error {
	for {
		response, err := c.client.GetOperationStatus(ctx, &hiveserver.TGetOperationStatusReq{OperationHandle: handle})
		if err != nil {
			return err
		}

		if err := hs2Status(response.GetStatus()); err != nil {
			return err
		}

		if response.OperationState == nil {
			return fmt.Errorf("%w: missing operation state", errHS2)
		}

		switch *response.OperationState {
		case hiveserver.TOperationState_FINISHED_STATE:
			return nil
		case hiveserver.TOperationState_INITIALIZED_STATE, hiveserver.TOperationState_RUNNING_STATE,
			hiveserver.TOperationState_PENDING_STATE:
		default:
			return fmt.Errorf("%w: %s: %s", errHS2, response.OperationState.String(), response.GetErrorMessage())
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(hs2PollInterval):
		}
	}
}

func (c *hs2Conn) closeOperation(handle *hiveserver.TOperationHandle) error {
	ctx, cancel := context.WithTimeout(context.Background(), hs2CleanupTimeout)
	defer cancel()

	stop := context.AfterFunc(ctx, func() { _ = c.transport.Close() })
	defer stop()

	response, err := c.client.CloseOperation(ctx, &hiveserver.TCloseOperationReq{OperationHandle: handle})
	if err != nil {
		return err
	}

	return hs2Status(response.GetStatus())
}

func (c *hs2Conn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	handle, err := c.execute(ctx, query, args)
	if err != nil {
		return nil, err
	}

	if err := c.closeOperation(handle); err != nil {
		return nil, err
	}

	return driver.RowsAffected(handle.GetModifiedRowCount()), nil
}

func (c *hs2Conn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	handle, err := c.execute(ctx, query, args)
	if err != nil {
		return nil, err
	}

	if !handle.HasResultSet {
		return &hs2Rows{conn: c, handle: handle, ctx: ctx}, nil
	}

	stop := context.AfterFunc(ctx, func() { _ = c.transport.Close() })
	defer stop()

	response, err := c.client.GetResultSetMetadata(ctx, &hiveserver.TGetResultSetMetadataReq{OperationHandle: handle})
	if err == nil {
		err = hs2Status(response.GetStatus())
	}

	if err != nil {
		return nil, errors.Join(err, c.closeOperation(handle))
	}

	columns := make([]string, len(response.Schema.Columns))
	for i, column := range response.Schema.Columns {
		columns[i] = column.ColumnName
	}

	return &hs2Rows{conn: c, handle: handle, ctx: ctx, columns: columns}, nil
}

type hs2Rows struct {
	conn         *hs2Conn
	handle       *hiveserver.TOperationHandle
	ctx          context.Context //nolint:containedctx // database/sql.Rows.Next has no context argument.
	columns      []string
	data         []*hiveserver.TColumn
	index, count int
}

func (r *hs2Rows) Columns() []string { return r.columns }
func (r *hs2Rows) Close() error {
	if r.handle == nil {
		return nil
	}

	handle := r.handle
	r.handle = nil

	return r.conn.closeOperation(handle)
}

func (r *hs2Rows) Next(dest []driver.Value) error {
	if r.handle == nil || !r.handle.HasResultSet {
		return io.EOF
	}

	if r.index == r.count {
		stop := context.AfterFunc(r.ctx, func() { _ = r.conn.transport.Close() })
		defer stop()

		response, err := r.conn.client.FetchResults(r.ctx, &hiveserver.TFetchResultsReq{
			OperationHandle: r.handle, Orientation: hiveserver.TFetchOrientation_FETCH_NEXT, MaxRows: hs2FetchRows,
		})
		if err != nil {
			return err
		}

		if err := hs2Status(response.GetStatus()); err != nil {
			return err
		}

		r.data, r.index = response.Results.GetColumns(), 0
		if len(r.data) == 0 {
			return io.EOF
		}

		_, r.count = hs2Column(r.data[0], 0)
		if r.count == 0 {
			return io.EOF
		}
	}

	if len(r.data) != len(dest) {
		return fmt.Errorf("%w: result column count mismatch", errHS2)
	}

	for i, column := range r.data {
		dest[i], _ = hs2Column(column, r.index)
	}

	r.index++

	return nil
}

func hs2Value[T any](values []T, nulls []byte, index int) (value any, count int) {
	isNull := index/hs2NullBits < len(nulls) && nulls[index/hs2NullBits]&(1<<uint(index%hs2NullBits)) != 0
	if index >= len(values) || isNull {
		return nil, len(values)
	}

	return values[index], len(values)
}

func hs2Column(column *hiveserver.TColumn, index int) (value driver.Value, count int) {
	switch {
	case column.BoolVal != nil:
		value, count = hs2Value(column.BoolVal.Values, column.BoolVal.Nulls, index)
	case column.ByteVal != nil:
		value, count = hs2Value(column.ByteVal.Values, column.ByteVal.Nulls, index)
	case column.I16Val != nil:
		value, count = hs2Value(column.I16Val.Values, column.I16Val.Nulls, index)
	case column.I32Val != nil:
		value, count = hs2Value(column.I32Val.Values, column.I32Val.Nulls, index)
	case column.I64Val != nil:
		value, count = hs2Value(column.I64Val.Values, column.I64Val.Nulls, index)
	case column.DoubleVal != nil:
		value, count = hs2Value(column.DoubleVal.Values, column.DoubleVal.Nulls, index)
	case column.StringVal != nil:
		value, count = hs2Value(column.StringVal.Values, column.StringVal.Nulls, index)
	case column.BinaryVal != nil:
		value, count = hs2Value(column.BinaryVal.Values, column.BinaryVal.Nulls, index)
	}

	switch number := value.(type) {
	case int8:
		value = int64(number)
	case int16:
		value = int64(number)
	case int32:
		value = int64(number)
	}

	return value, count
}
