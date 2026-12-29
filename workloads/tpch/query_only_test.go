package tpch

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/stroppy-io/stroppy/v6/pkg/bench"
)

func TestIcebergBenchmarkModes(t *testing.T) {
	catalog, err := bench.NewCatalog(Test)
	require.NoError(t, err)

	for _, driver := range []bench.DriverTypeName{bench.DriverTrino, bench.DriverImpala} {
		resolve := func(params map[string]string) error {
			_, err := catalog.ResolveRun("tpch/tx", bench.RunOptions{
				Params:  bench.ParamInputs{CLI: params},
				Drivers: map[string]bench.DriverConfig{"default": {Kind: driver}},
			})

			return err
		}
		require.Error(t, resolve(map[string]string{"mode": "qualification"}))

		for _, mode := range []string{"power", "throughput", "full"} {
			require.NoError(t, resolve(map[string]string{"mode": mode}), string(driver)+"/"+mode)
			require.NoError(t, resolve(map[string]string{"mode": mode, "load-report": "load.json"}))
			require.Error(t, resolve(map[string]string{"mode": mode, "load-report": "load.json", "iceberg-reset": "true"}))
		}
	}
}

func TestQueryOnlyEnginesRejectRefreshFunctions(t *testing.T) {
	catalog, err := bench.NewCatalog(Test)
	require.NoError(t, err)

	for _, driver := range []bench.DriverTypeName{bench.DriverTrino, bench.DriverImpala} {
		_, resolveErr := catalog.ResolveRun("tpch/tx", bench.RunOptions{
			Params: bench.ParamInputs{CLI: map[string]string{
				"scale-factor": "0.01", "query-seed": "19620718", "refresh-functions": "true",
			}},
			Drivers: map[string]bench.DriverConfig{"default": {Kind: driver}},
		})
		require.ErrorIs(t, resolveErr, errRefreshDriver, driver)
	}
}

func TestQueryOnlyEnginesRequireExplicitSeed(t *testing.T) {
	catalog, err := bench.NewCatalog(Test)
	require.NoError(t, err)

	for _, driver := range []bench.DriverTypeName{bench.DriverTrino, bench.DriverImpala} {
		_, resolveErr := catalog.ResolveRun("tpch/tx", bench.RunOptions{
			Params:  bench.ParamInputs{CLI: map[string]string{"mode": "power-query-only", "scale-factor": "0.01"}},
			Drivers: map[string]bench.DriverConfig{"default": {Kind: driver}},
		})
		require.ErrorContains(t, resolveErr, "existing data needs an explicit query-seed", string(driver))
	}
}

func TestQueryOnlyEnginesRejectNonFiniteScale(t *testing.T) {
	catalog, err := bench.NewCatalog(Test)
	require.NoError(t, err)

	for _, driver := range []bench.DriverTypeName{bench.DriverTrino, bench.DriverImpala} {
		for _, scale := range []string{"NaN", "+Inf", "-Inf"} {
			_, resolveErr := catalog.ResolveRun("tpch/tx", bench.RunOptions{
				Params: bench.ParamInputs{CLI: map[string]string{
					"mode": "power-query-only", "scale-factor": scale, "query-seed": "19620718",
				}},
				Drivers: map[string]bench.DriverConfig{"default": {Kind: driver}},
			})
			require.ErrorContains(t, resolveErr, "must be finite", string(driver)+"/"+scale)
		}
	}
}

func TestQueryOnlyEnginesDeclareQueryOnlySetup(t *testing.T) {
	for _, driver := range []bench.DriverTypeName{bench.DriverTrino, bench.DriverImpala} {
		t.Run(string(driver), func(t *testing.T) {
			graphs, err := bench.DescribeGraphs(Test, bench.RunOptions{
				Params: bench.ParamInputs{CLI: map[string]string{
					"mode": "power-query-only", "scale-factor": "0.01", "query-seed": "19620718",
				}},
				Drivers: map[string]bench.DriverConfig{"default": {Kind: driver}},
			})
			require.NoError(t, err)
			require.Len(t, graphs, 1)

			nodes := make(map[string]bench.NodeDescription)
			for _, node := range graphs[0].Nodes {
				nodes[strings.TrimPrefix(node.Name, "power-query-only/")] = node
			}

			for _, absent := range []string{"drop_schema", "load_data", "create_indexes", "analyze"} {
				require.NotContains(t, nodes, absent, driver)
			}

			require.True(t, nodes["prepare_streams"].Selected, driver)
			require.True(t, nodes["run_1/power_queries"].Selected, driver)
			require.False(t, hasMode(graphs[0].Modes, "qualification"), driver)

			if driver == bench.DriverImpala {
				require.True(t, nodes["create_schema"].Selected, driver)
				require.True(t, nodes["refresh_schema"].Selected, driver)
			} else {
				require.NotContains(t, nodes, "create_schema", driver)
				require.NotContains(t, nodes, "refresh_schema", driver)
			}
		})
	}
}

func TestLegacyQueryOnlyEnginesSkipLoadSetup(t *testing.T) {
	for _, driver := range []bench.DriverTypeName{bench.DriverTrino, bench.DriverImpala} {
		t.Run(string(driver), func(t *testing.T) {
			graphs, err := bench.DescribeGraphs(Test, bench.RunOptions{
				Params:  bench.ParamInputs{CLI: map[string]string{"scale-factor": "0.01"}},
				Drivers: map[string]bench.DriverConfig{"default": {Kind: driver}},
			})
			require.NoError(t, err)
			require.Len(t, graphs, 1)

			nodes := make(map[string]bench.NodeDescription)
			for _, node := range graphs[0].Nodes {
				nodes[node.Name] = node
			}

			for _, absent := range []string{"drop_schema", "load_data", "create_indexes", "analyze"} {
				require.NotContains(t, nodes, absent, driver)
			}

			require.True(t, nodes["workload"].Selected, driver)
			require.False(t, hasMode(graphs[0].Modes, "qualification"), driver)
			require.NotContains(t, nodes, "validate_answers", driver)

			if driver == bench.DriverImpala {
				require.True(t, nodes["create_schema"].Selected, driver)
				require.True(t, nodes["refresh_schema"].Selected, driver)
			}
		})
	}
}

func hasMode(modes []bench.ModeDescription, name string) bool {
	for _, mode := range modes {
		if mode.Name == name {
			return true
		}
	}

	return false
}

func TestIcebergProbeOnlyAdvertisesCompatibleSetup(t *testing.T) {
	for _, tc := range []struct {
		driver             bench.DriverTypeName
		mode, incompatible string
	}{
		{bench.DriverTrino, "power-query-only", "power"},
		{bench.DriverImpala, "power", "power-query-only"},
	} {
		graphs, err := bench.DescribeGraphs(Test, bench.RunOptions{
			Params:  bench.ParamInputs{CLI: map[string]string{"mode": tc.mode, "query-seed": "42"}},
			Drivers: map[string]bench.DriverConfig{"default": {Kind: tc.driver}},
		})
		require.NoError(t, err)
		require.True(t, hasMode(graphs[0].Modes, tc.mode))
		require.False(t, hasMode(graphs[0].Modes, tc.incompatible))
	}
}

func TestIcebergQueryOnlyIgnoresLoaderReset(t *testing.T) {
	t.Setenv("RESET", "true")

	catalog, err := bench.NewCatalog(Test)
	require.NoError(t, err)
	_, err = catalog.ResolveRun(Test.Name, bench.RunOptions{
		Params:  bench.ParamInputs{CLI: map[string]string{"mode": "power-query-only", "query-seed": "42"}},
		Drivers: map[string]bench.DriverConfig{"default": {Kind: bench.DriverTrino}},
	})
	require.NoError(t, err)
}
