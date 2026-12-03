package impala

import (
	"context"
	"database/sql/driver"
	"testing"
	"time"

	"github.com/apache/thrift/lib/go/thrift"
	"github.com/beltran/gohive/v2/hiveserver"
	"github.com/stretchr/testify/require"
)

type statementClient struct {
	hs2Client
	states                     []hiveserver.TOperationState
	polls, submissions, closes int
	poll                       func(ctx context.Context) error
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
		OperationState: &state, ErrorMessage: &message,
	}, nil
}

func (c *statementClient) CloseOperation(
	_ context.Context, _ *hiveserver.TCloseOperationReq,
) (*hiveserver.TCloseOperationResp, error) {
	c.closes++

	return &hiveserver.TCloseOperationResp{Status: successStatus()}, nil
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
	client := &statementClient{poll: func(ctx context.Context) error {
		<-ctx.Done()

		return ctx.Err()
	}}
	conn := &hs2Conn{client: client, transport: thrift.NewTMemoryBuffer()}

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond)
	defer cancel()

	_, err := conn.ExecContext(ctx, "INSERT INTO t VALUES (1)", nil)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Equal(t, 1, client.submissions)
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
