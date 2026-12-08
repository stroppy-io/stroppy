package mysql

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestLoadFilename(t *testing.T) {
	for name, want := range map[string]string{
		"plain_name": "plain_name", "my-db": "my@002ddb", "aux": "aux@@@",
		"LPT9": "LPT9@@@", "clock$": "clock@0024", "part@name": "part@0040name",
	} {
		got, err := loadFilename(name)
		require.NoError(t, err)
		require.Equal(t, want, got)
	}

	_, err := loadFilename("café")
	require.Error(t, err)
}
