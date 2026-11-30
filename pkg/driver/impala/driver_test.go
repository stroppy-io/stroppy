package impala

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/stroppy-io/stroppy/v6/pkg/config"
)

func TestHiveDSN(t *testing.T) {
	cases := map[string]string{
		"impala://localhost:21050?auth=NOSASL":   "hive://localhost:21050/default?auth=NOSASL",
		"impala://localhost:21050":               "hive://localhost:21050/default?auth=NOSASL",
		"hive://localhost:21050/default":         "hive://localhost:21050/default?auth=NOSASL",
		"impala://impala.example.com:21050/?x=1": "hive://impala.example.com:21050/default?auth=NOSASL&x=1",
	}

	for raw, want := range cases {
		got, err := hiveDSN(raw)
		require.NoError(t, err, raw)
		require.Equal(t, want, got, raw)
	}
}

func TestHiveDSNRejectsUnknownScheme(t *testing.T) {
	for _, raw := range []string{"postgres://localhost:5432", "impala://", "http://localhost"} {
		_, err := hiveDSN(raw)
		require.ErrorIs(t, err, errUnsupported, raw)
	}
}

func TestTrimStatement(t *testing.T) {
	require.Equal(t, "select 1", trimStatement("  select 1;  "))
	require.Equal(t, "select 1", trimStatement("select 1"))
}

func TestTxPassThrough(t *testing.T) {
	d := &Driver{}
	tx, err := d.Begin(context.Background(), config.TxIsolationLevelUnspecified)
	require.NoError(t, err)
	require.NoError(t, tx.Commit(context.Background()))
	require.NoError(t, tx.Rollback(context.Background()))
	require.Equal(t, config.TxIsolationLevelUnspecified, tx.Isolation())
}
