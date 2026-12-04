package impala

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/stroppy-io/stroppy/v6/pkg/config"
	"github.com/stroppy-io/stroppy/v6/pkg/driver"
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

func TestReturnsRows(t *testing.T) {
	cases := map[string]bool{
		"select 1":                                  true,
		"SELECT\n 1":                                true,
		"-- comment\nselect 1":                      true,
		"/* diagnostic */ SELECT 1":                 true,
		"/* a */ -- b\n /* c */SELECT 1":            true,
		"/* diagnostic */ INSERT INTO t VALUES (1)": false,
		"/* unfinished":                             false,
		"with x as (select 1) select 1":             true,
		"values (1)":                                true,
		"values(1,2)":                               true,
		"select(1)":                                 true,
		"(SELECT 1) UNION ALL (SELECT 2)":           true,
		"(/* comment */ SELECT 1)":                  true,
		"show tables":                               true,
		"INSERT INTO t VALUES (1)":                  false,
		"create table t (a int)":                    false,
		"":                                          false,
	}

	for sql, want := range cases {
		require.Equal(t, want, returnsRows(sql), sql)
	}
}

func TestSessionRejectsTransactionIsolation(t *testing.T) {
	session := &sqlSession{}
	for _, level := range []config.TxIsolationLevel{
		config.TxIsolationLevelReadCommitted, config.TxIsolationLevelSerializable, config.TxIsolationLevelUnspecified,
	} {
		_, err := session.Begin(t.Context(), level)
		require.ErrorIs(t, err, driver.ErrSessionUnsupported)
	}

	for _, level := range []config.TxIsolationLevel{
		config.TxIsolationLevelConnectionOnly, config.TxIsolationLevelNone,
	} {
		tx, err := session.Begin(t.Context(), level)
		require.NoError(t, err)
		require.Equal(t, level, tx.Isolation())
	}
}

func TestSessionTransportLossIsDetectable(t *testing.T) {
	require.ErrorIs(t, sessionError(errHS2Connection), driver.ErrSessionInvalidated)
	require.ErrorIs(t, sessionError(errHS2Connection), errHS2Connection)
	require.NotErrorIs(t, sessionError(errHS2), driver.ErrSessionInvalidated)
}

func TestTxPassThrough(t *testing.T) {
	d := &Driver{}
	_, err := d.Begin(t.Context(), config.TxIsolationLevelSerializable)
	require.ErrorIs(t, err, driver.ErrSessionUnsupported)
	tx, err := d.Begin(context.Background(), config.TxIsolationLevelConnectionOnly)
	require.NoError(t, err)
	require.NoError(t, tx.Commit(context.Background()))
	require.NoError(t, tx.Rollback(context.Background()))
	require.Equal(t, config.TxIsolationLevelConnectionOnly, tx.Isolation())
}
