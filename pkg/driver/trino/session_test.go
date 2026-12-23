package trino

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/stroppy-io/stroppy/v6/pkg/config"
	"github.com/stroppy-io/stroppy/v6/pkg/driver"
)

func TestSessionRejectsManagedTransactionsAndPreparedStatements(t *testing.T) {
	session := &sqlSession{}

	_, err := session.Prepare(context.Background(), "q", "SELECT 1")
	require.ErrorIs(t, err, driver.ErrSessionUnsupported)

	for _, level := range []config.TxIsolationLevel{
		config.TxIsolationLevelUnspecified,
		config.TxIsolationLevelReadCommitted,
		config.TxIsolationLevelRepeatableRead,
		config.TxIsolationLevelSerializable,
	} {
		_, err := session.Begin(context.Background(), level)
		require.ErrorIs(t, err, errManagedTransaction)
	}

	for _, level := range []config.TxIsolationLevel{
		config.TxIsolationLevelConnectionOnly,
		config.TxIsolationLevelNone,
	} {
		tx, err := session.Begin(context.Background(), level)
		require.NoError(t, err)
		require.Equal(t, level, tx.Isolation())
		require.NoError(t, tx.Commit(context.Background()))
		require.NoError(t, tx.Rollback(context.Background()))

		_, err = tx.RunPrepared(context.Background(), nil, nil)
		require.ErrorIs(t, err, driver.ErrSessionUnsupported)
	}
}
