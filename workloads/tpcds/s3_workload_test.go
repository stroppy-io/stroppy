package tpcds

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestS3VerifyRequiresLoadedTables(t *testing.T) {
	w := &s3Workload{}
	require.ErrorIs(t, w.verify(context.Background(), nil), s3ErrConfiguration)
}

func TestS3PropertiesCarryNoCredentials(t *testing.T) {
	w := &s3Workload{endpoint: "https://s3.example.com", region: "eu-west-1"}
	props := w.properties()

	require.Equal(t, "https://s3.example.com", props["s3.endpoint"])
	require.Equal(t, "eu-west-1", props["s3.region"])
	require.NotContains(t, props, "s3.access-key-id")
	require.NotContains(t, props, "s3.secret-access-key")
}
