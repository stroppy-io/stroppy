package impala

import (
	"context"
	"crypto/tls"
	"database/sql/driver"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strconv"
	"time"

	"github.com/apache/thrift/lib/go/thrift"
	"github.com/beltran/gohive/v2"
	"github.com/beltran/gohive/v2/hiveserver"
	"github.com/beltran/gosasl"
	"go.uber.org/zap"
)

var (
	errHS2           = errors.New("impala: HS2 operation failed")
	errHS2Connection = errors.New("impala: HS2 connection invalidated")
)

const (
	hs2CleanupTimeout  = 5 * time.Second
	hs2HTTPIdleTimeout = 90 * time.Second
	hs2BufferSize      = 4096
	hs2MaxMessageSize  = 0x7fffffff
	hs2PollInterval    = 100 * time.Millisecond
	hs2FetchRows       = 1024
	hs2NullBits        = 8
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
	CancelOperation(ctx context.Context, req *hiveserver.TCancelOperationReq) (*hiveserver.TCancelOperationResp, error)
	CloseOperation(ctx context.Context, req *hiveserver.TCloseOperationReq) (*hiveserver.TCloseOperationResp, error)
	CloseSession(ctx context.Context, req *hiveserver.TCloseSessionReq) (*hiveserver.TCloseSessionResp, error)
}

type hs2Connector struct {
	dsn    string
	logger *zap.Logger
}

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

	stop := hs2Interrupt(ctx, transport)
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

	return &hs2Conn{
		client: client, transport: transport, session: response.SessionHandle,
		logger: c.logger, dsn: c.dsn,
	}, nil
}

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
		return hs2HTTP(dsn, address, tlsConfig)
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

	stop := context.AfterFunc(ctx, func() { _ = socket.Close() })
	defer stop()

	if dsn.Auth == "NOSASL" {
		return thrift.NewTBufferedTransport(socket, hs2BufferSize), nil
	}

	mechanism := "PLAIN"

	switch dsn.Auth {
	case "KERBEROS":
		mechanism = "GSSAPI"
	case "DIGEST-MD5":
		mechanism = "DIGEST-MD5"
	case "NONE", "LDAP", "CUSTOM":
	default:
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

func hs2HTTP(dsn *gohive.DSN, address string, tlsConfig *tls.Config) (thrift.TTransport, error) {
	if dsn.Auth != "NONE" && dsn.Auth != "KERBEROS" {
		return nil, fmt.Errorf("%w: HTTP transport requires auth=NONE or KERBEROS", errHS2)
	}

	scheme := "http"
	if tlsConfig != nil {
		scheme = "https"
	}

	endpoint := &url.URL{
		Scheme: scheme, Host: address, Path: "/cliservice",
		User: url.UserPassword(dsn.Username, dsn.Password),
	}

	httpTransport := &http.Transport{TLSClientConfig: tlsConfig, IdleConnTimeout: hs2HTTPIdleTimeout}

	jar, err := cookiejar.New(nil)
	if err != nil {
		return nil, err
	}

	transport, err := thrift.NewTHttpClientWithOptions(endpoint.String(), thrift.THttpClientOptions{
		Client: &http.Client{Transport: httpTransport, Jar: jar},
	})
	if err != nil {
		return nil, err
	}

	if dsn.Auth == "KERBEROS" {
		mechanism, err := gosasl.NewGSSAPIMechanism(dsn.Service)
		if err != nil {
			return nil, errors.Join(err, transport.Close())
		}

		token, err := gosasl.NewSaslClient(dsn.Host, mechanism).Start()
		if err != nil {
			return nil, errors.Join(err, transport.Close())
		}

		httpClient, ok := transport.(*thrift.THttpClient)
		if !ok {
			return nil, errors.Join(errHS2, transport.Close())
		}

		httpClient.SetHeader("Authorization", "Negotiate "+base64.StdEncoding.EncodeToString(token))
	}

	return &hs2HTTPTransport{TTransport: transport, http: httpTransport}, nil
}

type hs2HTTPTransport struct {
	thrift.TTransport
	http *http.Transport
}

func (t *hs2HTTPTransport) Close() error {
	defer t.http.CloseIdleConnections()

	return t.TTransport.Close()
}

type hs2Conn struct {
	client    hs2Client
	transport thrift.TTransport
	session   *hiveserver.TSessionHandle
	logger    *zap.Logger
	dsn       string
	broken    bool
}

func (*hs2Conn) Prepare(string) (driver.Stmt, error) { return nil, errBoundArgs }
func (*hs2Conn) Begin() (driver.Tx, error)           { return nil, errUnsupported }
func (c *hs2Conn) IsValid() bool                     { return !c.broken && c.transport.IsOpen() }
func (c *hs2Conn) Close() error {
	ctx, cancel := context.WithTimeout(context.Background(), hs2CleanupTimeout)
	defer cancel()

	stop := hs2Interrupt(ctx, c.transport)
	defer stop()

	_, err := c.client.CloseSession(ctx, &hiveserver.TCloseSessionReq{SessionHandle: c.session})

	return errors.Join(err, c.transport.Close())
}

func hs2Interrupt(ctx context.Context, transport thrift.TTransport) func() {
	if _, ok := transport.(*hs2HTTPTransport); ok {
		return func() {}
	}

	done := make(chan struct{})
	stop := context.AfterFunc(ctx, func() { _ = transport.Close(); close(done) })

	return func() {
		if !stop() {
			<-done
		}
	}
}

func hs2RPC[T any](ctx context.Context, c *hs2Conn, call func() (T, error)) (T, error) {
	stop := hs2Interrupt(ctx, c.transport)
	defer stop()

	result, err := call()
	if err != nil {
		c.broken = true
		_ = c.transport.Close()
		err = errors.Join(errHS2Connection, ctx.Err(), err)
	}

	return result, err
}

func sleepHS2(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(hs2PollInterval):
		return nil
	}
}

func (c *hs2Conn) cancelOperation(handle *hiveserver.TOperationHandle) error {
	ctx, cancel := context.WithTimeout(context.Background(), hs2CleanupTimeout)
	defer cancel()

	client, transport := c.client, c.transport
	if c.broken {
		dsn, err := gohive.ParseDSN(c.dsn)
		if err != nil {
			return err
		}

		transport, err = hs2Transport(ctx, dsn)
		if err != nil {
			return err
		}

		client = hiveserver.NewTCLIServiceClientFactory(transport, thrift.NewTBinaryProtocolFactoryConf(nil))
	}

	defer func() { c.broken = true; _ = c.transport.Close(); _ = transport.Close() }()

	stop := hs2Interrupt(ctx, transport)
	defer stop()

	response, err := client.CancelOperation(ctx, &hiveserver.TCancelOperationReq{OperationHandle: handle})
	if err == nil {
		err = hs2Status(response.GetStatus())
	}

	closed, closeErr := client.CloseOperation(ctx, &hiveserver.TCloseOperationReq{OperationHandle: handle})
	if closeErr == nil {
		closeErr = hs2Status(closed.GetStatus())
	}

	_, sessionErr := client.CloseSession(ctx, &hiveserver.TCloseSessionReq{SessionHandle: c.session})

	return errors.Join(err, closeErr, sessionErr)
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

	response, err := hs2RPC(ctx, c, func() (*hiveserver.TExecuteStatementResp, error) {
		return c.client.ExecuteStatement(ctx, &hiveserver.TExecuteStatementReq{
			SessionHandle: c.session, Statement: query, RunAsync: true,
		})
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
		if ctx.Err() != nil || c.broken {
			return nil, errors.Join(errHS2Connection, err, c.cancelOperation(handle))
		}

		return nil, errors.Join(err, c.closeOperation(handle))
	}

	return handle, nil
}

func (c *hs2Conn) wait(ctx context.Context, handle *hiveserver.TOperationHandle) error {
	for {
		response, err := hs2RPC(ctx, c, func() (*hiveserver.TGetOperationStatusResp, error) {
			return c.client.GetOperationStatus(ctx, &hiveserver.TGetOperationStatusReq{OperationHandle: handle})
		})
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
			if response.NumModifiedRows != nil {
				handle.ModifiedRowCount = new(float64(*response.NumModifiedRows))
			}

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

	stop := hs2Interrupt(ctx, c.transport)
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
		c.broken = true

		_ = c.transport.Close()
		if c.logger != nil {
			c.logger.Warn("finished Impala statement cleanup failed", zap.Error(err))
		}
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

	response, err := hs2RPC(ctx, c, func() (*hiveserver.TGetResultSetMetadataResp, error) {
		return c.client.GetResultSetMetadata(ctx, &hiveserver.TGetResultSetMetadataReq{OperationHandle: handle})
	})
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

	if r.ctx.Err() != nil || r.conn.broken {
		return errors.Join(errHS2Connection, r.ctx.Err(), r.conn.cancelOperation(handle))
	}

	return r.conn.closeOperation(handle)
}

func (r *hs2Rows) Next(dest []driver.Value) error {
	if r.handle == nil || !r.handle.HasResultSet {
		return io.EOF
	}

	if r.index == r.count {
		if err := r.fetch(); err != nil {
			return err
		}
	}

	if len(r.data) != len(dest) {
		return fmt.Errorf("%w: result column count mismatch", errHS2)
	}

	for i := range dest {
		dest[i], _ = hs2Column(r.data[i], r.index)
	}

	r.index++

	return nil
}

func (r *hs2Rows) fetch() error {
	for {
		response, err := hs2RPC(r.ctx, r.conn, func() (*hiveserver.TFetchResultsResp, error) {
			return r.conn.client.FetchResults(r.ctx, &hiveserver.TFetchResultsReq{
				OperationHandle: r.handle, Orientation: hiveserver.TFetchOrientation_FETCH_NEXT, MaxRows: hs2FetchRows,
			})
		})
		if err != nil {
			return err
		}

		if response.GetStatus().GetStatusCode() == hiveserver.TStatusCode_STILL_EXECUTING_STATUS {
			if err := sleepHS2(r.ctx); err != nil {
				return err
			}

			continue
		}

		if err := hs2Status(response.GetStatus()); err != nil {
			return err
		}

		r.data, r.index, r.count = response.Results.GetColumns(), 0, 0
		if len(r.data) != 0 {
			_, r.count = hs2Column(r.data[0], 0)
		}

		if r.count > 0 {
			return nil
		}

		if !response.GetHasMoreRows() {
			return io.EOF
		}

		if err := sleepHS2(r.ctx); err != nil {
			return err
		}
	}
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
