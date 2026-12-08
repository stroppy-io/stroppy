package driver

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestLoadDDLRejectsUnverifiableStatements(t *testing.T) {
	for _, query := range []string{
		"CREATE INDEX extra ON customer (c_id DESC)",
		"CREATE INDEX extra ON customer (c_id ASC)",
		"ANALYZE; CREATE INDEX extra ON customer (c_id)",
		"ANALYZE nonsense WHERE true",
	} {
		_, _, _, _, err := LoadDDL(query)
		require.ErrorIs(t, err, ErrLoadRecoveryUnsupported)
	}

	for _, query := range []string{
		"CREATE INDEX extra ON customer (c_id,c_last)",
		"CREATE INDEX extra ON customer ( c_id , c_last )",
		"ANALYZE", "ANALYZE;", "ANALYZE TABLE warehouse, district", "ANALYZE customer;",
	} {
		_, _, _, _, err := LoadDDL(query)
		require.NoError(t, err)
	}
}
