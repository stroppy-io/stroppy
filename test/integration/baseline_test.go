//go:build integration && integration_optional

package integration

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/stroppy-io/stroppy/v6/pkg/report"
)

func TestBaselinePrimaryKey(t *testing.T) {
	for _, tc := range []struct{ driver, url string }{
		{"picodata", envOr(envPicoAllURL, defaultPicoAllURL)},
		{"ydb", envOr(envYDBAllURL, defaultYDBAllURL)},
	} {
		t.Run(tc.driver, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "baseline.json")
			runStroppy(t, time.Minute, "run", "baseline", "-d", tc.driver, "-D", "url="+tc.url,
				"--rows", "100", "--load-workers", "1", "--executor", "shared-iterations",
				"--vus", "1", "--iterations", "5", "--report-file", path)
			data, err := os.ReadFile(path)
			require.NoError(t, err)
			var run report.Run
			require.NoError(t, json.Unmarshal(data, &run))
			require.Equal(t, report.StatusCompleted, run.Status)
			require.Zero(t, run.Errors.TerminalErrors)
			require.NotNil(t, run.Metrics["insert_rows_total"].Total)
			require.InDelta(t, 100, *run.Metrics["insert_rows_total"].Total, 0)
			require.NotNil(t, run.Metrics["successful_transactions_total"].Total)
			require.InDelta(t, 5, *run.Metrics["successful_transactions_total"].Total, 0)
			queries := run.Metrics["tx_queries_per_tx"]
			require.NotNil(t, queries.Count)
			require.Equal(t, uint64(5), *queries.Count)
			require.NotNil(t, queries.Sum)
			require.InDelta(t, 20, *queries.Sum, 0)
			var completed []string
			for _, step := range run.Steps {
				if step.Status == "completed" {
					completed = append(completed, step.Name)
				}
			}
			require.Equal(t, []string{"drop_schema", "create_schema", "load_data", "workload", "cleanup"}, completed)
		})
	}
}
