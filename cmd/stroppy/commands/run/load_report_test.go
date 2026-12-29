package run

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/stroppy-io/stroppy/v6/pkg/bench"
)

func TestLoadReportOutputCollision(t *testing.T) {
	t.Setenv("LOAD_REPORT", "")
	require.NoError(t, os.Unsetenv("LOAD_REPORT"))

	catalog, err := bench.NewCatalog(bench.Test{Name: "tpcds", Define: func(d *bench.Def) error {
		d.Param.String("load-report", "", "")

		return nil
	}})
	require.NoError(t, err)

	dir := t.TempDir()
	load := filepath.Join(dir, "load.json")
	require.NoError(t, os.WriteFile(load, []byte("{}"), 0o600))
	alias := filepath.Join(t.TempDir(), "alias")
	require.NoError(t, os.Symlink(dir, alias))

	path, err := json.Marshal(load)
	require.NoError(t, err)

	options := bench.RunOptions{Params: bench.ParamInputs{WorkloadConfig: map[string]json.RawMessage{"loadReport": path}}}
	out := reportOutput{file: filepath.Join(alias, "load.json")}
	require.ErrorIs(t, out.checkLoadReport(catalog, "tpcds", &options), errLoadReportCollision)

	out.file = filepath.Join(dir, "result.json")
	require.NoError(t, out.checkLoadReport(catalog, "tpcds", &options))
	t.Setenv("LOAD_REPORT", out.file)
	require.ErrorIs(t, out.checkLoadReport(catalog, "tpcds", &options), errLoadReportCollision)

	options.Params.CLI = map[string]string{"load-report": load}
	out.html = load
	require.ErrorIs(t, out.checkLoadReport(catalog, "tpcds", &options), errLoadReportCollision)
}
