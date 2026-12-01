package trino

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/stroppy-io/stroppy/v6/pkg/config"
)

func TestValidateTrinoURL(t *testing.T) {
	for _, raw := range []string{
		"http://trino@localhost:8080?catalog=iceberg&schema=tpcds",
		"https://trino.example.com/catalog",
	} {
		require.NoError(t, validateTrinoURL(raw), raw)
	}

	for _, raw := range []string{
		"",
		"postgres://localhost:5432",
		"http://",
		"ftp://trino:8080",
	} {
		require.ErrorIs(t, validateTrinoURL(raw), errUnsupported, raw)
	}
}

func TestTrimStatement(t *testing.T) {
	require.Equal(t, "select 1", trimStatement("  select 1;  "))
	require.Equal(t, "select 1", trimStatement("select 1"))
	require.Empty(t, trimStatement(";"))
}

func TestTxPassThrough(t *testing.T) {
	d := &Driver{}
	tx, err := d.Begin(context.Background(), config.TxIsolationLevelConnectionOnly)
	require.NoError(t, err)
	require.NoError(t, tx.Commit(context.Background()))
	require.NoError(t, tx.Rollback(context.Background()))
	require.Equal(t, config.TxIsolationLevelConnectionOnly, tx.Isolation())
}

func TestTrinoRejectsManagedTransactions(t *testing.T) {
	d := &Driver{}
	for _, level := range []config.TxIsolationLevel{
		config.TxIsolationLevelUnspecified,
		config.TxIsolationLevelReadCommitted,
		config.TxIsolationLevelRepeatableRead,
		config.TxIsolationLevelSerializable,
	} {
		_, err := d.Begin(context.Background(), level)
		require.ErrorIs(t, err, errManagedTransaction)
	}
}

func TestValidateTrinoURLErrorHidesCredentials(t *testing.T) {
	err := validateTrinoURL("https://user:sekret@localhost:8080/%zz")
	require.Error(t, err)
	require.NotContains(t, err.Error(), "sekret")
}
