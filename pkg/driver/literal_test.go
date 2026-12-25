package driver

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestLiteralSQLContext(t *testing.T) {
	require.False(t, LiteralSQL(context.Background()))
	require.True(t, LiteralSQL(WithLiteralSQL(context.Background())))
}
