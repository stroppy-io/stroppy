package impala

import (
	"context"
	"database/sql/driver"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/apache/thrift/lib/go/thrift"
	"github.com/beltran/gohive/v2"
	"github.com/beltran/gohive/v2/hiveserver"
	"github.com/stretchr/testify/require"
)

type statementClient struct {
	hs2Client
	states                     []hiveserver.TOperationState
	polls, submissions, closes int
	poll                       func(ctx context.Context) error
	cancels, sessions          int
	closeError                 error
	modified                   int64
	fetches                    []*hiveserver.TFetchResultsResp
	calls                      []string
}

func successStatus() *hiveserver.TStatus {
	return &hiveserver.TStatus{StatusCode: hiveserver.TStatusCode_SUCCESS_STATUS}
}

func (c *statementClient) ExecuteStatement(
	_ context.Context, _ *hiveserver.TExecuteStatementReq,
) (*hiveserver.TExecuteStatementResp, error) {
	c.submissions++

	return &hiveserver.TExecuteStatementResp{
		Status:          successStatus(),
		OperationHandle: &hiveserver.TOperationHandle{},
	}, nil
}

func (c *statementClient) GetOperationStatus(
	ctx context.Context, _ *hiveserver.TGetOperationStatusReq,
) (*hiveserver.TGetOperationStatusResp, error) {
	if c.poll != nil {
		if err := c.poll(ctx); err != nil {
			return nil, err
		}
	}

	state := c.states[c.polls]
	c.polls++
	message := "write failed after submission"

	return &hiveserver.TGetOperationStatusResp{
		Status:         successStatus(),
		OperationState: &state, ErrorMessage: &message, NumModifiedRows: &c.modified,
	}, nil
}

func (c *statementClient) CloseOperation(
	_ context.Context, _ *hiveserver.TCloseOperationReq,
) (*hiveserver.TCloseOperationResp, error) {
	c.closes++
	c.calls = append(c.calls, "close")

	return &hiveserver.TCloseOperationResp{Status: successStatus()}, c.closeError
}

func (c *statementClient) CancelOperation(
	ctx context.Context, _ *hiveserver.TCancelOperationReq,
) (*hiveserver.TCancelOperationResp, error) {
	c.cancels++
	c.calls = append(c.calls, "cancel")

	return &hiveserver.TCancelOperationResp{Status: successStatus()}, ctx.Err()
}

func (c *statementClient) CloseSession(
	ctx context.Context, _ *hiveserver.TCloseSessionReq,
) (*hiveserver.TCloseSessionResp, error) {
	c.sessions++
	c.calls = append(c.calls, "session")

	return &hiveserver.TCloseSessionResp{Status: successStatus()}, ctx.Err()
}

func (c *statementClient) FetchResults(
	_ context.Context, _ *hiveserver.TFetchResultsReq,
) (*hiveserver.TFetchResultsResp, error) {
	response := c.fetches[0]
	c.fetches = c.fetches[1:]

	return response, nil
}

func TestStatementWaitsForTerminalState(t *testing.T) {
	for _, terminal := range []hiveserver.TOperationState{
		hiveserver.TOperationState_FINISHED_STATE, hiveserver.TOperationState_ERROR_STATE,
	} {
		t.Run(terminal.String(), func(t *testing.T) {
			client := &statementClient{states: []hiveserver.TOperationState{
				hiveserver.TOperationState_RUNNING_STATE, terminal,
			}}
			conn := &hs2Conn{client: client, transport: thrift.NewTMemoryBuffer()}

			_, err := conn.ExecContext(t.Context(), "INSERT INTO t VALUES (1)", nil)
			if terminal == hiveserver.TOperationState_FINISHED_STATE {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, "write failed after submission")
			}

			require.Equal(t, 2, client.polls)
			require.Equal(t, 1, client.submissions)
			require.Equal(t, 1, client.closes)
		})
	}
}

func TestStatementCancellationDoesNotReplay(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond)
	client := &statementClient{
		states: []hiveserver.TOperationState{hiveserver.TOperationState_RUNNING_STATE},
	}
	conn := &hs2Conn{client: client, transport: thrift.NewTMemoryBuffer()}

	defer cancel()

	_, err := conn.ExecContext(ctx, "INSERT INTO t VALUES (1)", nil)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.ErrorIs(t, err, errHS2Connection)
	require.Equal(t, 1, client.submissions)
	require.Equal(t, []string{"cancel", "close", "session"}, client.calls)
	require.False(t, conn.IsValid())
}

func TestFinishedStatementSurvivesCleanupError(t *testing.T) {
	client := &statementClient{
		states:     []hiveserver.TOperationState{hiveserver.TOperationState_FINISHED_STATE},
		closeError: errors.New("close failed"), modified: 17,
	}
	conn := &hs2Conn{client: client, transport: thrift.NewTMemoryBuffer()}
	result, err := conn.ExecContext(t.Context(), "INSERT INTO t VALUES (1)", nil)
	require.NoError(t, err)
	count, err := result.RowsAffected()
	require.NoError(t, err)
	require.Equal(t, int64(17), count)
	require.Equal(t, 1, client.submissions)
	require.False(t, conn.IsValid())
}

func TestEmptyFetchContinuesWhenMoreRowsRemain(t *testing.T) {
	more := true
	client := &statementClient{fetches: []*hiveserver.TFetchResultsResp{
		{Status: &hiveserver.TStatus{StatusCode: hiveserver.TStatusCode_STILL_EXECUTING_STATUS}},
		{Status: successStatus(), HasMoreRows: &more, Results: &hiveserver.TRowSet{}},
		{Status: successStatus(), Results: &hiveserver.TRowSet{Columns: []*hiveserver.TColumn{
			{I64Val: &hiveserver.TI64Column{Values: []int64{42}}},
		}}},
	}}
	rows := &hs2Rows{
		conn: &hs2Conn{client: client, transport: thrift.NewTMemoryBuffer()},
		ctx:  t.Context(), handle: &hiveserver.TOperationHandle{HasResultSet: true},
	}
	values := make([]driver.Value, 1)
	require.NoError(t, rows.Next(values))
	require.Equal(t, int64(42), values[0])
	require.Empty(t, client.fetches)
}

func TestTransportFailureInvalidatesConnection(t *testing.T) {
	conn := &hs2Conn{transport: thrift.NewTMemoryBuffer()}
	_, err := hs2RPC(t.Context(), conn, func() (int, error) { return 0, io.EOF })
	require.ErrorIs(t, err, io.EOF)
	require.False(t, conn.IsValid())
}

func TestSASLConnectionCancellation(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	defer listener.Close()

	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()

	dsn, err := gohive.ParseDSN("hive://" + listener.Addr().String() + "/default?auth=NONE")
	require.NoError(t, err)
	_, err = hs2Transport(ctx, dsn)
	require.Error(t, err)
}

func TestCancelledRowsCancelServerOperation(t *testing.T) {
	client := &statementClient{}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	rows := &hs2Rows{
		conn: &hs2Conn{client: client, transport: thrift.NewTMemoryBuffer()},
		ctx:  ctx, handle: &hiveserver.TOperationHandle{HasResultSet: true},
	}
	err := rows.Close()
	require.ErrorIs(t, err, context.Canceled)
	require.ErrorIs(t, err, errHS2Connection)
	require.Equal(t, []string{"cancel", "close", "session"}, client.calls)
}

func TestHTTPSessionCookiePersists(t *testing.T) {
	requests := 0

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		if requests == 1 {
			http.SetCookie(w, &http.Cookie{Name: "impala.auth", Value: "session", Path: "/"})
		} else {
			cookie, err := r.Cookie("impala.auth")
			if err != nil || cookie.Value != "session" {
				t.Errorf("missing session cookie: %v", err)
			}
		}

		_, _ = w.Write([]byte("reply"))
	}))
	defer server.Close()

	endpoint, err := url.Parse(server.URL)
	require.NoError(t, err)
	transport, err := hs2HTTP(&gohive.DSN{Auth: "NONE"}, endpoint.Host, nil)
	require.NoError(t, err)

	defer transport.Close()

	for range 2 {
		_, err := transport.Write([]byte("request"))
		require.NoError(t, err)
		require.NoError(t, transport.Flush(t.Context()))

		response := make([]byte, len("reply"))
		_, err = io.ReadFull(transport, response)
		require.NoError(t, err)
	}
}

func TestHTTPCancellationDoesNotCloseDuringRead(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer server.Close()

	endpoint, err := url.Parse(server.URL)
	require.NoError(t, err)
	transport, err := hs2HTTP(&gohive.DSN{Auth: "NONE"}, endpoint.Host, nil)
	require.NoError(t, err)

	conn := &hs2Conn{transport: transport}

	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()

	_, err = hs2RPC(ctx, conn, func() (int, error) {
		if _, err := transport.Write([]byte("request")); err != nil {
			return 0, err
		}

		if err := transport.Flush(ctx); err != nil {
			return 0, err
		}

		_, err := io.Copy(io.Discard, transport)

		return 0, err
	})
	require.Error(t, err)
	require.True(t, strings.Contains(err.Error(), "context") || errors.Is(err, errHS2Connection))
}

func TestHS2Columns(t *testing.T) {
	columns := []*hiveserver.TColumn{
		{BoolVal: &hiveserver.TBoolColumn{Values: []bool{true}}},
		{I32Val: &hiveserver.TI32Column{Values: []int32{42}}},
		{StringVal: &hiveserver.TStringColumn{Values: []string{"12.34"}}},
		{StringVal: &hiveserver.TStringColumn{Values: []string{"ignored"}, Nulls: []byte{1}}},
	}
	for i, want := range []driver.Value{true, int64(42), "12.34", nil} {
		value, count := hs2Column(columns[i], 0)
		require.Equal(t, 1, count)
		require.Equal(t, want, value)
	}

	require.ErrorIs(t, hs2Status(nil), errHS2)
}
