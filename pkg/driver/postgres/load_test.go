package postgres

import (
	"errors"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
)

func TestDuplicateLoadDDLCodes(t *testing.T) {
	for _, code := range []string{"42P07", "23505"} {
		require.True(t, duplicateLoadDDL(&pgconn.PgError{Code: code}), code)
		require.True(t, duplicateLoadDDL(fmt.Errorf("finalize: %w", &pgconn.PgError{Code: code})), code)
	}

	for _, code := range []string{"42710", "42P01", "23503"} {
		require.False(t, duplicateLoadDDL(&pgconn.PgError{Code: code}), code)
	}

	require.False(t, duplicateLoadDDL(nil))
	require.False(t, duplicateLoadDDL(errors.New("ordinary error")))
}
