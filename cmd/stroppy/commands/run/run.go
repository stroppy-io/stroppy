package run

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"go.uber.org/zap"

	"github.com/stroppy-io/stroppy/v6/internal/profilecmd"
	"github.com/stroppy-io/stroppy/v6/internal/runner"
	"github.com/stroppy-io/stroppy/v6/internal/version"
	"github.com/stroppy-io/stroppy/v6/pkg/bench"
	"github.com/stroppy-io/stroppy/v6/pkg/common/logger"
	"github.com/stroppy-io/stroppy/v6/pkg/config"
	"github.com/stroppy-io/stroppy/v6/pkg/driver"
	"github.com/stroppy-io/stroppy/v6/pkg/report"
	"github.com/stroppy-io/stroppy/v6/pkg/report/view"
)

const (
	consumedPairFlag = 2 // number of tokens consumed for a two-token flag (e.g. "-d pg")
	flagSteps        = "--steps"
	flagNoSteps      = "--no-steps"
	flagDriverOpt    = "--driver-opt"
	flagReportFormat = "--report-format"
	flagReportFile   = "--report-file"
	flagReportHTML   = "--report-html"
	flagNoReport     = "--no-report"
	flagNoSaveReport = "--no-save-report"
)

const (
	loggerLevelParam = "log-level"
	loggerModeParam  = "log-mode"
	envLogLevel      = "LOG_LEVEL"
	envLogMode       = "LOG_MODE"
	defaultLogLevel  = "debug"
	defaultLogMode   = "development"
)

var (
	errNoScript           = errors.New("script argument is required")
	errFlagRequiresValue  = errors.New("flag requires a value")
	errStepsMutExclusive  = errors.New("--steps and --no-steps are mutually exclusive")
	errBadKeyValue        = errors.New("expected key=value format")
	errUnknownRunFlag     = errors.New("unknown run flag")
	errPositionalAfterOpt = errors.New("unexpected positional argument after options")
	errKeyValuePositional = errors.New("unexpected key=value positional argument")
	errSQLFilePositional  = errors.New("workload does not accept sql_file positional")
	errTooManyPositionals = errors.New(
		"too many positional arguments; expected script and optional sql_file before --",
	)
	errArgsAfterDash = errors.New(
		"arguments after '--' are not supported; inspect 'stroppy run <workload> --help' and pass supported flags directly",
	)
	errUnknownWorkload = errors.New(
		"unknown workload; expected a registered Go workload, a .sql file, or inline SQL",
	)
	errInvalidConfigLogLevel = errors.New("invalid config log level")
	errInvalidConfigLogMode  = errors.New("invalid config log mode")
	errInvalidReportFormat   = errors.New("report format must be json")
	errReportDisabledOutput  = errors.New("--no-report cannot be combined with report output options")
	errReportOutputCollision = errors.New("JSON and HTML report paths must differ")
	errLoadReportCollision   = errors.New("report output must not overwrite --load-report")
)

var Cmd = NewCommand(bench.RegisteredCatalog(), "")

const buildDigestAnnotation = "stroppy.build_digest"

// SetBuildDigest attaches generated-artifact identity to reports from command.
func SetBuildDigest(command *cobra.Command, digest string) {
	if command == nil || digest == "" {
		return
	}

	if command.Annotations == nil {
		command.Annotations = map[string]string{}
	}

	command.Annotations[buildDigestAnnotation] = digest
}

// NewCommand builds a run command over an explicit workload catalog. A non-empty
// default workload accepts flags without a workload positional.
func NewCommand(catalog *bench.Catalog, defaultWorkload string) *cobra.Command {
	return NewCommandWithResolver(catalog, defaultWorkload, nil)
}

// NewCommandWithResolver builds a run command that may delegate custom names.
// Resolver may handle a workload name outside the in-process catalog.
type Resolver func(context.Context, *cobra.Command, string, []string) (bool, error)

// Command wiring keeps parsing, precedence, and dispatch order visible.
//
//nolint:gocognit,cyclop,funlen,gocyclo,maintidx // command wiring stays explicit
func NewCommandWithResolver(
	catalog *bench.Catalog,
	defaultWorkload string,
	resolve Resolver,
) *cobra.Command {
	cmd := &cobra.Command{
		Use: "run [<workload>] [sql_file] [-f config.json] [-d driver] [-D key=value] " +
			"[--steps step1,step2]",
		Short: "Run a benchmark workload",
		Long: `Run a Go-native benchmark workload. The first positional selects the mode:

  <name>       → registered workload   stroppy run tpcc/tx
  <name>.sql   → SQL file              stroppy run queries.sql
  "..."        → inline SQL            stroppy run "select 1"

SQL files are searched in: current directory -> ~/.stroppy/ -> built-in workloads.
The workload and optional sql_file positionals must be adjacent.

Logging:
  --log-level VALUE       Minimum level: debug, info, warn, error, or fatal.
  --log-mode VALUE        Output mode: development or production.
                          Each accepts its LOG_LEVEL_*/LOG_MODE_* name or ordinal.
                          Sources: flags > process env > global.logger > defaults.
                          Defaults: debug and development.

Typed parameter flags:
  --name VALUE            Set a run or selected-workload parameter.
  --name=VALUE            Equals form. Boolean values must be explicit.
  Use 'stroppy run <workload> --help' to list available typed parameters.

Driver flags:
  -d, --driver NAME       Use a driver preset (pg, mysql, pico, ydb, noop)
  -D, --driver-opt K=V    Override a driver field (url, driverType, etc.)

  See 'stroppy help drivers' for all options and presets.

Config file flags:
  -f, --file PATH         Load config from file (default: ./stroppy-config.json if exists)
                          "run" holds scenario params; "params" holds workload params.
                          Config drivers are lower precedence than -d/-D.
                          See 'stroppy help config-file' for details.

Run reports:
  --report-format json    Write one versioned JSON report to stdout.
  --report-file PATH      Write the same JSON document to a file.
  --report-html PATH      Write a self-contained HTML report.
  --no-report             Disable report construction and output.
  --no-save-report        Do not save history; report output remains available.
  --capture-logs          Record run-owned structured logs.
  --capture-metrics       Record timestamped cumulative metrics and gauges.
  --capture-interval D    Metric sampling interval (default 1s).
  --capture-dir PATH      Persistent capture root (UUID subdirectory per run).
  --capture-max-bytes N   Per-stream byte budget (default 67108864).
                          Logs, diagnostics, and human summaries remain on stderr.

Profiling:
  --pprof HOST:PORT        Serve Go profiles on a loopback address (env STROPPY_PPROF).
  --pprof-block-rate N     Block sampling rate in nanoseconds (env STROPPY_PPROF_BLOCK_RATE).
  --pprof-mutex-fraction N Sample one in N mutex events (env STROPPY_PPROF_MUTEX_FRACTION).
                          Disabled by default; profiles contain process-wide sensitive data.

Signals:
  SIGINT and SIGTERM cancel the running workload and trigger graceful teardown.
  A second signal forces immediate exit.
  Exit statuses: nonfatal iteration/query errors are summarized and exit 0;
  130 (SIGINT) or 143 (SIGTERM) after a graceful cancellation, 2 after a forced
  exit, and 1 for setup, validation, teardown, fatal, or other command errors.
`,
		DisableFlagParsing: true,
		SilenceErrors:      false,
		ValidArgsFunction:  completeRunArgs(catalog),
		Example: `
  stroppy run tpcc/tx                           # built-in TPC-C tx workload
  stroppy run tpcb/tx                           # TPC-B tx workload
  stroppy run tpcb/procs                        # TPC-B stored-procedure variant (pg/mysql)
  stroppy run tpch/tx                           # TPC-H load + query suite
  stroppy run tpcds                             # TPC-DS load + query suite
  stroppy run simple --executor constant-vus --duration 10s --vus 4
  stroppy run queries.sql                       # execute a SQL file
  stroppy run "select 1"                        # execute inline SQL
  stroppy run tpcc/tx --steps create_schema,load_data  # only run specified steps
  stroppy run tpcc/tx --no-steps load_data       # run all steps except specified
  stroppy run tpcc/tx -d pg                      # use PostgreSQL driver preset
  stroppy run tpcc/tx -d pg -D url=postgres://prod:5432  # preset with URL override
  stroppy run tpcc/tx --load-workers 8           # typed workload parameter
  stroppy run tpcb/tx -D driverType=csv -D url='/tmp/tpcb-csv?merge=true' \
    --steps drop_schema,create_schema,load_data  # dump generated rows to CSV
`,
		RunE: func(cmd *cobra.Command, args []string) error {
			if defaultWorkload != "" {
				args = append([]string{defaultWorkload}, args...)
			}

			parsed, err := parseRunArgs(args)
			if err != nil {
				return invalidConfig(err)
			}

			if parsed.help && parsed.scriptArg != "" {
				return selectedWorkloadHelp(
					cmd, catalog, resolve, parsed.scriptArg, parsed.sqlArg,
					argsAfterScript(args, parsed.scriptArg),
				)
			}

			// Load configuration without emitting diagnostics. The effective logger is
			// initialized immediately afterward so every following log shares it.
			fileConfig, _, err := runner.LoadRunConfig(parsed.fileArg)
			if err != nil {
				return invalidConfig(fmt.Errorf("failed to load config file: %w", err))
			}

			if err := initializeLogger(parsed.typedParams, fileConfig); err != nil {
				return invalidConfig(err)
			}

			runner.LogConfigFile(fileConfig)

			// Apply effective values: CLI overrides config file.
			scriptArg := runner.EffectiveScript(parsed.scriptArg, fileConfig)
			sqlArg := runner.EffectiveSQL(parsed.sqlArg, fileConfig)
			steps := normalizeStepNames(runner.EffectiveSteps(parsed.steps, fileConfig))
			noSteps := normalizeStepNames(runner.EffectiveNoSteps(parsed.noSteps, fileConfig))

			if parsed.help {
				if scriptArg == "" {
					return cmd.Help()
				}

				return selectedWorkloadHelp(
					cmd, catalog, resolve, scriptArg, sqlArg,
					argsAfterScript(args, parsed.scriptArg),
				)
			}

			if scriptArg == "" {
				return invalidConfig(errNoScript)
			}

			if resolve != nil {
				handled, err := resolve(
					cmd.Context(),
					cmd,
					scriptArg,
					argsAfterScript(args, parsed.scriptArg),
				)
				if err != nil {
					return err
				}

				if handled {
					return nil
				}
			}

			// Mutual exclusion is checked on the merged inputs (CLI over config file),
			// not just CLI-vs-CLI, so `config steps + CLI --no-steps` (and vice versa)
			// is rejected the same way.
			if len(steps) > 0 && len(noSteps) > 0 {
				return invalidConfig(errStepsMutExclusive)
			}

			if len(parsed.afterDash) > 0 {
				return invalidConfig(errArgsAfterDash)
			}

			// Log override decisions when both CLI and file config are present.
			if fileConfig != nil {
				lg := logger.Global().Named("run")

				if parsed.scriptArg != "" && fileConfig.RunConfig.GetScript() != "" {
					lg.Debug("CLI script overrides config file",
						zap.String("cli", parsed.scriptArg),
						zap.String("file", fileConfig.RunConfig.GetScript()),
					)
				}

				if len(parsed.steps) > 0 && len(fileConfig.RunConfig.Steps) > 0 {
					lg.Debug("CLI --steps overrides config file steps",
						zap.Strings("cli", parsed.steps),
						zap.Strings("file", fileConfig.RunConfig.Steps),
					)
				}
			}

			paramInputs := bench.ParamInputs{
				CLI: withoutLoggerParams(parsed.typedParams),
			}

			driverConfigs := runner.DriverCLIConfigs{}

			if fileConfig != nil {
				paramInputs.RunConfig = fileConfig.Run
				paramInputs.WorkloadConfig = fileConfig.Params

				driverConfigs, err = runner.DriverCLIConfigsFromFile(fileConfig.RunConfig.Drivers)
				if err != nil {
					return invalidConfig(err)
				}
			}

			for idx, presetName := range parsed.driverPresets {
				if err := applyDriverPreset(driverConfigs, idx, presetName); err != nil {
					return invalidConfig(err)
				}
			}

			for idx, opts := range parsed.driverOpts {
				for _, kv := range opts {
					if err := applyDriverOpt(driverConfigs, idx, kv[0], kv[1]); err != nil {
						return invalidConfig(err)
					}
				}
			}

			// Go-native execute_sql: a .sql file, inline SQL (contains spaces), or the
			// execute_sql preset routes to the Go runner with its SQL source bound as an
			// explicit typed workload parameter. Checked before the registered-name
			// lookup so the preset's sql arg is honored.
			if name, body, file, ok := executeSQLGoRoute(scriptArg, sqlArg); ok {
				return runGoWorkload(
					cmd,
					catalog,
					name,
					steps,
					noSteps,
					withExecuteSQLSource(paramInputs, body, file),
					driverConfigs,
					metricsConfig(loadedRunConfig(fileConfig)),
					reportOptions(cmd, loadedRunConfig(fileConfig)),
					parsed.report,
				)
			}

			// Go-native workload: if a Go workload is registered under the bare
			// script name, dispatch to bench.Run.
			if _, ok := catalog.Test(scriptArg); ok {
				workloadParamInputs, err := withEffectiveSQLFile(catalog, scriptArg, paramInputs, sqlArg)
				if err != nil {
					return invalidConfig(err)
				}

				return runGoWorkload(
					cmd,
					catalog,
					scriptArg,
					steps,
					noSteps,
					workloadParamInputs,
					driverConfigs,
					metricsConfig(loadedRunConfig(fileConfig)),
					reportOptions(cmd, loadedRunConfig(fileConfig)),
					parsed.report,
				)
			}

			return invalidConfig(fmt.Errorf("%w: %q", errUnknownWorkload, scriptArg))
		},
	}

	return cmd
}

func argsAfterScript(args []string, script string) []string {
	if script == "" {
		return args
	}

	for index, argument := range args {
		if argument == script {
			return append([]string(nil), args[index+1:]...)
		}
	}

	return nil
}

func withEffectiveSQLFile(
	catalog *bench.Catalog,
	name string,
	inputs bench.ParamInputs,
	sqlFile string,
) (bench.ParamInputs, error) {
	if sqlFile == "" {
		return inputs, nil
	}

	description, err := catalog.Describe(name)
	if err != nil {
		return inputs, err
	}

	if !acceptsSQLFile(&description) {
		return inputs, fmt.Errorf("%w for workload %q", errSQLFilePositional, name)
	}

	inputs.CLI = cloneStringMap(inputs.CLI)
	if _, explicit := inputs.CLI["sql-file"]; !explicit {
		inputs.CLI["sql-file"] = sqlFile
	}

	return inputs, nil
}

func cloneStringMap(values map[string]string) map[string]string {
	cloned := make(map[string]string, len(values))
	maps.Copy(cloned, values)

	return cloned
}

func withExecuteSQLSource(inputs bench.ParamInputs, body, file string) bench.ParamInputs {
	if _, hasSQLFile := inputs.CLI["sql-file"]; hasSQLFile {
		inputs.CLI = cloneStringMap(inputs.CLI)
		inputs.CLI["sql-body"] = ""

		return inputs
	}

	if _, hasSQLBody := inputs.CLI["sql-body"]; hasSQLBody {
		inputs.CLI = cloneStringMap(inputs.CLI)
		inputs.CLI["sql-file"] = ""

		return inputs
	}

	if body == "" && file == "" {
		return inputs
	}

	inputs.CLI = cloneStringMap(inputs.CLI)
	inputs.CLI["sql-body"] = body
	inputs.CLI["sql-file"] = file

	return inputs
}

func loadedRunConfig(loaded *runner.LoadedConfig) *config.RunConfig {
	if loaded == nil {
		return nil
	}

	return loaded.RunConfig
}

func initializeLogger(
	cli map[string]string,
	loaded *runner.LoadedConfig,
) error {
	var fileLogger *config.LoggerConfig
	if loaded != nil && loaded.RunConfig != nil && loaded.RunConfig.Global != nil {
		fileLogger = loaded.RunConfig.Global.Logger
	}

	level, err := resolveLogLevel(cli, fileLogger)
	if err != nil {
		return err
	}

	mode, err := resolveLogMode(cli, fileLogger)
	if err != nil {
		return err
	}

	return logger.Init(level, mode)
}

func resolveLogLevel(cli map[string]string, fileLogger *config.LoggerConfig) (string, error) {
	if value, ok := cli[loggerLevelParam]; ok {
		return parseLogLevel(value)
	}

	if value, ok := os.LookupEnv(envLogLevel); ok {
		return parseLogLevel(value)
	}

	if fileLogger != nil {
		return loggerLevelValue(fileLogger.LogLevel)
	}

	return defaultLogLevel, nil
}

func resolveLogMode(cli map[string]string, fileLogger *config.LoggerConfig) (string, error) {
	if value, ok := cli[loggerModeParam]; ok {
		return parseLogMode(value)
	}

	if value, ok := os.LookupEnv(envLogMode); ok {
		return parseLogMode(value)
	}

	if fileLogger != nil {
		return loggerModeValue(fileLogger.LogMode)
	}

	return defaultLogMode, nil
}

func parseLogLevel(value string) (string, error) {
	level, err := config.ParseLogLevel(value)
	if err != nil {
		return "", err
	}

	return level.Short(), nil
}

func parseLogMode(value string) (string, error) {
	mode, err := config.ParseLogMode(value)
	if err != nil {
		return "", err
	}

	return mode.Short(), nil
}

func loggerLevelValue(value config.LogLevel) (string, error) {
	if short := value.Short(); short != "" {
		return short, nil
	}

	return "", fmt.Errorf("%w: %s", errInvalidConfigLogLevel, value.String())
}

func loggerModeValue(value config.LogMode) (string, error) {
	if short := value.Short(); short != "" {
		return short, nil
	}

	return "", fmt.Errorf("%w: %s", errInvalidConfigLogMode, value.String())
}

func withoutLoggerParams(values map[string]string) map[string]string {
	if _, hasLevel := values[loggerLevelParam]; !hasLevel {
		if _, hasMode := values[loggerModeParam]; !hasMode {
			return values
		}
	}

	without := maps.Clone(values)
	delete(without, loggerLevelParam)
	delete(without, loggerModeParam)

	return without
}

func metricsConfig(cfg *config.RunConfig) *bench.MetricsConfig {
	metrics := &bench.MetricsConfig{ServiceVersion: version.Resolve()}
	if cfg == nil || cfg.Global == nil {
		return metrics
	}

	global := cfg.Global
	metrics.RunID = global.RunID
	metrics.ResourceAttributes = global.Metadata

	if global.Exporter == nil || global.Exporter.OtlpExport == nil {
		return metrics
	}

	export := global.Exporter.OtlpExport
	metrics.GRPCEndpoint = export.GetOtlpGrpcEndpoint()
	metrics.HTTPEndpoint = export.GetOtlpHTTPEndpoint()
	metrics.HTTPPath = export.GetOtlpHTTPExporterURLPath()
	metrics.Headers = export.GetOtlpHeaders()
	metrics.Insecure = export.GetOtlpEndpointInsecure()
	metrics.Prefix = export.GetOtlpMetricsPrefix()

	return metrics
}

//nolint:gocognit // Completion mirrors run parsing and parameter projection.
func completeRunArgs(catalog *bench.Catalog) cobra.CompletionFunc {
	return func(
		_ *cobra.Command,
		args []string,
		toComplete string,
	) ([]string, cobra.ShellCompDirective) {
		if !strings.HasPrefix(toComplete, "--") {
			return nil, cobra.ShellCompDirectiveDefault
		}

		parsed, err := parseRunArgs(args)
		if err != nil || parsed.scriptArg == "" {
			return nil, cobra.ShellCompDirectiveDefault
		}

		describeName := parsed.scriptArg
		if name, _, _, ok := executeSQLGoRoute(parsed.scriptArg, parsed.sqlArg); ok {
			describeName = name
		}

		description, err := catalog.Describe(describeName)
		if err != nil {
			return nil, cobra.ShellCompDirectiveDefault
		}

		completions := make([]string, 0, len(description.Params))
		for idx := range description.Params {
			param := &description.Params[idx]

			candidates := []string{param.Flag}
			if param.Type == bench.ParamTypeBool {
				candidates = []string{param.Flag + "=true", param.Flag + "=false"}
			}

			for _, candidate := range candidates {
				if strings.HasPrefix(candidate, toComplete) {
					completions = append(completions, candidate+"\t"+param.Description)
				}
			}
		}

		return completions, cobra.ShellCompDirectiveNoFileComp
	}
}

// selectedWorkloadHelp prints help for a selected workload. A name the
// in-process catalog cannot describe may still be registered in the managed
// catalog, so it is delegated to the runtime that owns that workload's
// descriptor; an unhandled name falls back to the local unknown-workload error.
func selectedWorkloadHelp(
	cmd *cobra.Command,
	catalog *bench.Catalog,
	resolve Resolver,
	scriptArg, sqlArg string,
	extra []string,
) error {
	if _, err := describeSelectedWorkload(catalog, scriptArg, sqlArg); err == nil {
		return printSelectedWorkloadHelp(cmd, catalog, scriptArg, sqlArg)
	}

	if resolve != nil {
		delegated := append([]string(nil), extra...)
		if !slices.Contains(delegated, "--help") && !slices.Contains(delegated, "-h") {
			delegated = append(delegated, "--help")
		}

		handled, err := resolve(cmd.Context(), cmd, scriptArg, delegated)
		if err != nil {
			return err
		}

		if handled {
			return nil
		}
	}

	return printSelectedWorkloadHelp(cmd, catalog, scriptArg, sqlArg)
}

func describeSelectedWorkload(
	catalog *bench.Catalog,
	scriptArg, sqlArg string,
) (bench.Description, error) {
	describeName := scriptArg
	if name, _, _, ok := executeSQLGoRoute(scriptArg, sqlArg); ok {
		describeName = name
	}

	return catalog.Describe(describeName)
}

func printSelectedWorkloadHelp(
	cmd *cobra.Command,
	catalog *bench.Catalog,
	scriptArg, sqlArg string,
) error {
	description, err := describeSelectedWorkload(catalog, scriptArg, sqlArg)
	if err != nil {
		return invalidConfig(fmt.Errorf("%w: %q", errUnknownWorkload, scriptArg))
	}

	if err := printWorkloadHelp(cmd, &description); err != nil {
		return err
	}

	graphs, err := catalog.Graphs(description.Name)
	if err != nil {
		return err
	}

	for _, graph := range graphs {
		if _, err := fmt.Fprintf(cmd.OutOrStdout(), "\nExecution graph %s (default mode %q):\n",
			graph.Name, graph.Mode); err != nil {
			return err
		}

		for _, mode := range graph.Modes {
			availability := "available"
			if !mode.Available {
				availability = mode.Reason
			}

			if _, err := fmt.Fprintf(cmd.OutOrStdout(), "  %s: %s [%s]\n",
				mode.Name, mode.Description, availability); err != nil {
				return err
			}
		}
	}

	return nil
}

func printWorkloadHelp(cmd *cobra.Command, description *bench.Description) error {
	var output strings.Builder

	sqlFile := ""
	if acceptsSQLFile(description) {
		sqlFile = " [sql_file]"
	}

	fmt.Fprintf(
		&output,
		"Usage:\n  stroppy run %s%s [flags]\n\n",
		description.Name,
		sqlFile,
	)
	output.WriteString("Static flags:\n")
	output.WriteString("  -f, --file PATH          Load a config file\n")
	output.WriteString("  -d, --driver NAME        Use a driver preset\n")
	output.WriteString("  -D, --driver-opt K=V     Override a driver field\n")
	output.WriteString("  -dNAME / -DNAME          Configure an explicitly named driver\n")
	output.WriteString("      --log-level VALUE     Set global log level\n")
	output.WriteString("      --log-mode VALUE      Set global log output mode\n")
	output.WriteString("      --steps NAMES        Run only named steps\n")
	output.WriteString("      --no-steps NAMES     Skip named steps\n")
	output.WriteString("      --report-format json Write JSON report to stdout\n")
	output.WriteString("      --report-file PATH   Write JSON report to file\n")
	output.WriteString("      --report-html PATH   Write standalone HTML report\n")
	output.WriteString("      --no-report          Disable report construction\n")
	output.WriteString("      --no-save-report     Disable automatic report history\n")
	output.WriteString("      --capture-logs       Record structured run logs\n")
	output.WriteString("      --capture-metrics    Record metric samples\n")
	output.WriteString("      --capture-interval D Sampling interval (default 1s)\n")
	output.WriteString("      --capture-dir PATH  Persistent recording root\n")
	output.WriteString("      --capture-max-bytes N Per-stream byte budget\n")
	output.WriteString("      --pprof HOST:PORT     Serve process-wide profiles on loopback (env STROPPY_PPROF)\n")
	output.WriteString("      --pprof-block-rate N  Block sampling rate in nanoseconds\n")
	output.WriteString("      --pprof-mutex-fraction N Sample one in N mutex events\n")
	output.WriteString("  -h, --help               Show this help\n")
	output.WriteString("\nBoolean parameters require an explicit value: --flag=true or --flag=false.\n")
	output.WriteString("\nProgress is a best-effort work estimate with equal selected phase weights, not an ETA.\n")

	for _, step := range description.Steps {
		fmt.Fprintf(&output, "  %s: %s\n", step.Name, step.Progress)
	}

	writeParamHelpSection(
		&output,
		"Run parameters",
		description.Params,
		bench.ParamScopeRun,
	)
	writeParamHelpSection(
		&output,
		"Workload parameters",
		description.Params,
		bench.ParamScopeWorkload,
	)

	_, err := fmt.Fprint(cmd.OutOrStdout(), output.String())

	return err
}

func writeParamHelpSection(
	output *strings.Builder,
	title string,
	params []bench.ParamSchema,
	scope bench.ParamScope,
) {
	selected := make([]*bench.ParamSchema, 0, len(params))

	for idx := range params {
		if params[idx].Scope == scope {
			selected = append(selected, &params[idx])
		}
	}

	if len(selected) == 0 {
		return
	}

	output.WriteByte('\n')
	output.WriteString(title)
	output.WriteString(":\n")

	for _, param := range selected {
		flag := param.Flag
		if param.Type == bench.ParamTypeBool {
			flag += "=true|false"
		}

		defaultValue := param.Default
		if param.DefaultDescription != "" {
			defaultValue = param.DefaultDescription
		}

		fmt.Fprintf(
			output,
			"  %-22s %-8s default=%v\n      %s (env %s, config %s)\n",
			flag,
			param.Type,
			defaultValue,
			param.Description,
			param.Env,
			param.Config,
		)

		if len(param.Aliases) > 0 {
			fmt.Fprintf(output, "      aliases: --%s (same environment/config projections)\n",
				strings.Join(param.Aliases, ", --"))
		}

		for _, constraint := range param.Constraints {
			fmt.Fprintf(output, "      %s: %v\n", constraint.Kind, constraint.Value)
		}
	}
}

func invalidConfig(err error) error {
	return fmt.Errorf("invalid config: %w", err)
}

// acceptsSQLFile reports whether a workload binds the optional positional SQL
// override, which the run command accepts only when the workload declares it.
func acceptsSQLFile(description *bench.Description) bool {
	return slices.ContainsFunc(description.Params, func(param bench.ParamSchema) bool {
		return param.Scope == bench.ParamScopeWorkload && param.Name == "sql-file"
	})
}

// executeSQLGoRoute detects the execute_sql cases that have no registered Go workload
// name: inline SQL (the arg contains spaces), a .sql file (the arg is the path), and the
// execute_sql preset. It returns the workload name plus the inline body / file path to run.
// ok is false for ordinary registered workload names.
func executeSQLGoRoute(scriptArg, sqlArg string) (name, body, file string, ok bool) {
	switch {
	case strings.Contains(scriptArg, " "):
		// Inline SQL is wrapped in one `--= query` marker, matching resolveInlineSQL.
		return "execute_sql", fmt.Sprintf("--= query\n%s;\n", strings.TrimSuffix(strings.TrimSpace(scriptArg), ";")), "", true
	case strings.HasSuffix(scriptArg, ".sql"):
		return "execute_sql", "", scriptArg, true
	case scriptArg == "execute_sql":
		// Preset: SQL comes from typed inputs or the sql positional.
		if sqlArg != "" {
			return "execute_sql", "", sqlArg, true
		}

		return "execute_sql", "", "", true
	}

	return "", "", "", false
}

// runGoWorkload adapts command inputs to the public execution boundary.
//
//nolint:gocritic,nestif // output options and independent reporting destinations share one lifecycle.
func runGoWorkload(
	cmd *cobra.Command,
	catalog *bench.Catalog,
	name string,
	steps, noSteps []string,
	paramInputs bench.ParamInputs,
	driverConfigs runner.DriverCLIConfigs,
	metrics *bench.MetricsConfig,
	reportConfig bench.ReportOptions,
	output reportOutput,
) error {
	drivers := map[string]bench.DriverConfig{}

	for driverName, cfg := range driverConfigs {
		dc, err := buildDriverConfig(driverName, cfg)
		if err != nil {
			return err
		}

		drivers[driverName] = bench.DriverConfiguration(dc)
	}

	metrics.SummaryWriter = cmd.ErrOrStderr()

	var options *bench.ReportOptions
	if !output.disabled {
		options = &reportConfig
	}

	captureOptions, err := output.captureOptions()
	if err != nil {
		return err
	}

	runOptions := bench.RunOptions{
		Drivers: drivers,
		Params:  paramInputs,
		Steps:   steps,
		NoSteps: noSteps,
		Logger:  bench.LoggerFromBackend(logger.Global()),
		Metrics: metrics,
		Report:  options,
		Capture: captureOptions,
	}
	if err := output.checkLoadReport(catalog, name, &runOptions); err != nil {
		return invalidConfig(err)
	}

	if err := profilecmd.Activate(cmd); err != nil {
		return err
	}

	runReport, runErr := bench.RunCatalog(cmd.Context(), catalog, name, runOptions)

	var outputErr error

	if runReport != nil {
		if runReport.Capture != nil && runReport.Capture.State != "complete" {
			fmt.Fprintf(cmd.ErrOrStderr(), "warning: capture %s; inspect manifest at %s\n",
				runReport.Capture.State, runReport.Capture.Directory)
		}

		retained := output.noSave
		if !output.noSave {
			if _, err := report.Save(runReport); err != nil {
				fmt.Fprintf(cmd.ErrOrStderr(), "warning: save report history: %v\n", err)
			} else {
				retained = true
			}
		}

		if output.requested() {
			outputErr = writeRunReport(cmd.OutOrStdout(), output, runReport)
		}

		output.cleanupCapture(cmd.ErrOrStderr(), runReport, retained)
	}

	if runErr != nil {
		runErr = fmt.Errorf("failed to run go workload: %w", runErr)
	}

	return errors.Join(runErr, outputErr)
}

func reportOptions(cmd *cobra.Command, cfg *config.RunConfig) bench.ReportOptions {
	options := bench.ReportOptions{StroppyVersion: version.Resolve()}
	if cmd != nil {
		options.BuildDigest = cmd.Annotations[buildDigestAnnotation]
	}

	if cfg != nil && cfg.Global != nil {
		options.RunID = cfg.Global.RunID
		options.Metadata = cfg.Global.Metadata
	}

	return options
}

//nolint:gocritic // independent destination options are copied for output publication.
func writeRunReport(stdout io.Writer, output reportOutput, runReport *report.Run) error {
	data, err := json.MarshalIndent(runReport, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal run report: %w", err)
	}

	data = append(data, '\n')

	if output.file != "" && output.html != "" {
		same, err := report.SameOutput(output.file, output.html)
		if err != nil {
			return err
		}

		if same {
			return errReportOutputCollision
		}
	}

	var outputErr error

	if output.format == "json" {
		if _, err := stdout.Write(data); err != nil {
			outputErr = fmt.Errorf("write run report to stdout: %w", err)
		}
	}

	if output.file != "" {
		same, err := report.OutputOverwritesCapture(output.file, ".", runReport.Capture)
		if err == nil && same {
			err = errReportOutputCollision
		}

		if err == nil {
			err = writeReportFile(output.file, data)
		}

		outputErr = errors.Join(outputErr, err)
	}

	if output.html != "" {
		outputErr = errors.Join(outputErr, view.WriteFile(output.html, data, runReport.ID))
	}

	return outputErr
}

func writeReportFile(path string, data []byte) (retErr error) {
	dir := filepath.Dir(path)

	file, err := os.CreateTemp(dir, ".stroppy-report-*.tmp")
	if err != nil {
		return fmt.Errorf("create report file: %w", err)
	}

	tempPath := file.Name()

	defer func() {
		if retErr != nil {
			retErr = errors.Join(retErr, file.Close(), os.Remove(tempPath))
		}
	}()

	if _, err := file.Write(data); err != nil {
		return fmt.Errorf("write report file: %w", err)
	}

	if err := file.Sync(); err != nil {
		return fmt.Errorf("sync report file: %w", err)
	}

	if err := file.Close(); err != nil {
		return fmt.Errorf("close report file: %w", err)
	}

	if err := os.Rename(tempPath, path); err != nil {
		return fmt.Errorf("publish report file: %w", err)
	}

	return nil
}

// buildDriverConfig translates one parsed -d/-D driver entry into the runtime
// DriverConfig the bench layer expects. driverType arrives as a preset short
// name ("noop"). Retained -D entries undergo strict decoding before their
// nested driver fields merge with config-file values.
func buildDriverConfig(idx string, cfg *runner.DriverCLIConfig) (*config.DriverConfig, error) {
	// Validate original keys before collapsing pool aliases so duplicate options still fail.
	overrides, err := cfg.DecodeOverrides()
	if err != nil {
		return nil, invalidConfig(fmt.Errorf("driver %s: %w", idx, err))
	}

	driverType := cfg.DriverType
	url := cfg.URL
	defaultInsertMethod := cfg.DefaultInsertMethod
	hasDefaultInsertMethod := cfg.HasDefaultInsertMethod()

	if overrides != nil {
		if overrides.DriverType != nil {
			driverType = overrides.GetDriverType()
		}

		if overrides.URL != nil {
			url = overrides.GetURL()
		}

		if overrides.DefaultInsertMethod != nil {
			defaultInsertMethod = overrides.GetDefaultInsertMethod()
			hasDefaultInsertMethod = true
		}
	}

	dc := &config.DriverConfig{URL: url}

	if driverType != "" {
		t, err := bench.ParseDriverType(driverType)
		if err != nil {
			return nil, invalidConfig(fmt.Errorf("driver %s: %w", idx, err))
		}

		dc.DriverType = t
	}

	if hasDefaultInsertMethod {
		method, err := driver.ResolveInsertMethod(dc.DriverType, defaultInsertMethod)
		if err != nil {
			return nil, invalidConfig(fmt.Errorf("driver %s: %w", idx, err))
		}

		dc.DefaultInsertMethod = method.String()
	}

	if err := applyDriverExtras(idx, dc, cfg.Extra); err != nil {
		return nil, invalidConfig(err)
	}

	if overrides != nil {
		cli := &runner.DriverCLIConfig{Overrides: driverPoolOverrides(dc.DriverType.String(), cfg.Overrides)}

		overrides, err = cli.DecodeOverrides()
		if err != nil {
			return nil, invalidConfig(fmt.Errorf("driver %s: %w", idx, err))
		}

		if err := applyDriverRunConfigExtras(idx, dc, overrides); err != nil {
			return nil, invalidConfig(err)
		}
	}

	return dc, nil
}

func applyDriverExtras(idx string, driverConfig *config.DriverConfig, extras map[string]any) error {
	if len(extras) == 0 {
		return nil
	}

	data, err := json.Marshal(extras)
	if err != nil {
		return fmt.Errorf("driver %s extra config: %w", idx, err)
	}

	fileConfig := &config.DriverRunConfig{}
	if err := runner.UnmarshalStrict(data, fileConfig); err != nil {
		return fmt.Errorf("driver %s extra config: %w", idx, err)
	}

	return applyDriverRunConfigExtras(idx, driverConfig, fileConfig)
}

func applyDriverRunConfigExtras(
	idx string,
	driverConfig *config.DriverConfig,
	fileConfig *config.DriverRunConfig,
) error {
	if fileConfig == nil {
		return nil
	}

	pool := applicableDriverPool(idx, driverConfig.DriverType, fileConfig)

	if fileConfig.BulkSize != nil {
		driverConfig.BulkSize = fileConfig.BulkSize
	}

	if fileConfig.Postgres != nil {
		driverConfig.Postgres = runner.MergePostgresConfig(driverConfig.Postgres, fileConfig.Postgres)
	}

	if fileConfig.SQL != nil {
		driverConfig.SQL = runner.MergeSQLConfig(driverConfig.SQL, fileConfig.SQL)
	}

	if fileConfig.CaCertFile != nil {
		driverConfig.CaCertFile = fileConfig.CaCertFile
	}

	if fileConfig.AuthToken != nil {
		driverConfig.AuthToken = fileConfig.AuthToken
	}

	if fileConfig.ServiceAccountKeyFile != nil {
		driverConfig.ServiceAccountKeyFile = fileConfig.ServiceAccountKeyFile
	}

	if fileConfig.AuthUser != nil {
		driverConfig.AuthUser = fileConfig.AuthUser
	}

	if fileConfig.AuthPassword != nil {
		driverConfig.AuthPassword = fileConfig.AuthPassword
	}

	if fileConfig.TLSInsecureSkipVerify != nil {
		driverConfig.TLSInsecureSkipVerify = fileConfig.TLSInsecureSkipVerify
	}

	if fileConfig.Transactions != nil {
		if driverConfig.Transactions == nil {
			driverConfig.Transactions = &config.TransactionConfig{}
		}

		if fileConfig.Transactions.DefaultIsolation != nil {
			driverConfig.Transactions.DefaultIsolation = fileConfig.Transactions.DefaultIsolation
		}

		if fileConfig.Transactions.FoldBegin != nil {
			driverConfig.Transactions.FoldBegin = fileConfig.Transactions.FoldBegin
		}
	}

	if fileConfig.InsertProgress != nil {
		driverConfig.InsertProgress = fileConfig.InsertProgress
	}

	if pool != nil {
		mergePoolDriverSpecific(driverConfig.DriverType, pool, driverConfig)
	}

	return nil
}

func warnIgnoredDriverExtra(idx, field, reason string) {
	logger.Global().Named("run").Warn(
		"ignoring driver option",
		zap.String("driver", idx),
		zap.String("field", field),
		zap.String("reason", reason),
	)
}

func applicableDriverPool(
	idx string,
	driverType config.DriverType,
	fileConfig *config.DriverRunConfig,
) *config.PoolConfig {
	if driverUsesPGXPool(driverType) {
		if fileConfig.SQL != nil {
			warnIgnoredDriverExtra(
				idx,
				"sql",
				"selected driver uses pgx pool settings",
			)

			fileConfig.SQL = nil
		}
	} else if fileConfig.Postgres != nil {
		warnIgnoredDriverExtra(
			idx,
			"postgres",
			"selected driver does not use pgx pool settings",
		)

		fileConfig.Postgres = nil
	}

	if fileConfig.Pool != nil && !driverSupportsPool(driverType) {
		warnIgnoredDriverExtra(
			idx,
			"pool",
			"selected driver has no connection pool",
		)

		return nil
	}

	return fileConfig.Pool
}

func driverUsesPGXPool(driverType config.DriverType) bool {
	switch driverType {
	case config.DriverTypePostgres, config.DriverTypePicodata, config.DriverTypeCRDB, config.DriverTypeYugabyte:
		return true
	default:
		return false
	}
}

func driverSupportsPool(driverType config.DriverType) bool {
	return driverUsesPGXPool(driverType) || driverType == config.DriverTypeMySQL ||
		driverType == config.DriverTypeTiDB || driverType == config.DriverTypeYDB
}

func mergePoolDriverSpecific(
	driverType config.DriverType,
	pool *config.PoolConfig,
	driverConfig *config.DriverConfig,
) {
	if driverUsesPGXPool(driverType) {
		postgres := poolPostgresConfig(pool)
		if specific := driverConfig.Postgres; specific != nil {
			postgres = runner.MergePostgresConfig(postgres, specific)
		}

		driverConfig.Postgres = postgres

		return
	}

	sqlConfig := poolSQLConfig(pool)
	if specific := driverConfig.SQL; specific != nil {
		sqlConfig = runner.MergeSQLConfig(sqlConfig, specific)
	}

	driverConfig.SQL = sqlConfig
}

func poolPostgresConfig(pool *config.PoolConfig) *config.PostgresConfig {
	return &config.PostgresConfig{
		TraceLogLevel:            pool.TraceLogLevel,
		MaxConnLifetime:          pool.MaxConnLifetime,
		MaxConnIdleTime:          pool.MaxConnIdleTime,
		MaxConns:                 pool.MaxConns,
		MinConns:                 pool.MinConns,
		MinIdleConns:             pool.MinIdleConns,
		DefaultQueryExecMode:     pool.DefaultQueryExecMode,
		DescriptionCacheCapacity: pool.DescriptionCacheCapacity,
		StatementCacheCapacity:   pool.StatementCacheCapacity,
	}
}

func poolSQLConfig(pool *config.PoolConfig) *config.SQLConfig {
	return &config.SQLConfig{
		MaxOpenConns:    pool.MaxOpenConns,
		MaxIdleConns:    pool.MaxIdleConns,
		ConnMaxLifetime: pool.ConnMaxLifetime,
		ConnMaxIdleTime: pool.ConnMaxIdleTime,
	}
}

type reportOutput struct {
	format           string
	file             string
	html             string
	disabled         bool
	noSave           bool
	captureLogs      bool
	captureMetrics   bool
	captureDirectory string
	captureInterval  time.Duration
	captureMaxBytes  int64
}

// A failed run can still publish both reports. Compare the effective input
// before any work rather than waiting until after a benchmark mutates data.
func (o *reportOutput) checkLoadReport(catalog *bench.Catalog, name string, options *bench.RunOptions) error {
	if name != "tpcds" || (o.file == "" && o.html == "") {
		return nil
	}

	description, err := catalog.ResolveRun(name, *options)
	if err != nil {
		return err
	}

	input, _ := description.Values["load-report"].Value.(string)
	for _, path := range []string{o.file, o.html} {
		if input == "" || path == "" {
			continue
		}

		same, err := report.SameOutput(input, path)
		if err != nil {
			return err
		}

		if same {
			return errLoadReportCollision
		}
	}

	return nil
}

func (o *reportOutput) requested() bool { return o.format != "" || o.file != "" || o.html != "" }

// runArgs holds the result of parseRunArgs.
type runArgs struct {
	scriptArg     string
	sqlArg        string
	fileArg       string // -f/--file: path to stroppy config file
	steps         []string
	noSteps       []string
	afterDash     []string
	typedParams   map[string]string // provisional --name=value workload/run params
	help          bool
	report        reportOutput
	driverPresets map[string]string      // driver index → preset name
	driverOpts    map[string][][2]string // driver index → list of [key, value] pairs
}

// flagParser is a function that attempts to parse a flag at position i.
// Returns the number of tokens consumed, or 0 if the arg is not this flag.
type flagParser func(args []string, i int, parsed *runArgs) (int, error)

type positionalState int

const (
	beforePositionals positionalState = iota
	inPositionals
	afterPositionals
)

// parseRunArgs parses the raw CLI args (after cobra hands them to RunE) and
// returns the structured result without performing any file or preset resolution.
func parseRunArgs(args []string) (runArgs, error) {
	var parsed runArgs

	var positional []string

	if dashIdx := slices.Index(args, "--"); dashIdx != -1 {
		positional = args[:dashIdx]
		parsed.afterDash = args[dashIdx+1:]
	} else {
		positional = args
	}

	parsers := []flagParser{
		parseHelpFlag,
		parseReportFlags,
		parseCaptureFlags,
		parseStepsFlag,
		parseFileFlag,
		parseDriverFlags,
		parseTypedParamFlag,
	}

	if err := parseRunArgsBeforeDash(positional, parsers, &parsed); err != nil {
		return runArgs{}, err
	}

	steps := normalizeStepNames(parsed.steps)
	noSteps := normalizeStepNames(parsed.noSteps)

	if len(steps) > 0 && len(noSteps) > 0 {
		return runArgs{}, errStepsMutExclusive
	}

	if parsed.report.disabled && parsed.report.requested() {
		return runArgs{}, errReportDisabledOutput
	}

	if parsed.report.file != "" && parsed.report.html != "" {
		same, err := report.SameOutput(parsed.report.file, parsed.report.html)
		if err != nil {
			return runArgs{}, err
		}

		if same {
			return runArgs{}, errReportOutputCollision
		}
	}

	if _, err := parsed.report.captureOptions(); err != nil {
		return runArgs{}, err
	}

	return parsed, nil
}

func normalizeStepNames(names []string) []string {
	normalized := make([]string, 0, len(names))
	for _, group := range names {
		for name := range strings.SplitSeq(group, ",") {
			if name = strings.TrimSpace(name); name != "" {
				normalized = append(normalized, name)
			}
		}
	}

	return normalized
}

func parseRunArgsBeforeDash(positional []string, parsers []flagParser, parsed *runArgs) error {
	state := beforePositionals

	for i := 0; i < len(positional); i++ {
		consumed, err := dispatchFlag(parsers, positional, i, parsed)
		if err != nil {
			return err
		}

		if consumed > 0 {
			if state == inPositionals {
				state = afterPositionals
			}

			i += consumed - 1

			continue
		}

		state, err = applyPositionalArg(positional[i], state, parsed)
		if err != nil {
			return err
		}
	}

	return nil
}

func applyPositionalArg(arg string, state positionalState, parsed *runArgs) (positionalState, error) {
	if strings.HasPrefix(arg, "-") && arg != "-" {
		return state, fmt.Errorf(
			"%w %q; inspect 'stroppy run <workload> --help' and pass supported typed flags directly",
			errUnknownRunFlag,
			arg,
		)
	}

	if state == afterPositionals {
		return state, positionalAfterOptionsError(arg)
	}

	if isKeyValuePositional(arg) {
		return state, keyValuePositionalError(arg)
	}

	switch {
	case parsed.scriptArg == "":
		parsed.scriptArg = arg
	case parsed.sqlArg == "":
		parsed.sqlArg = arg
	default:
		return state, fmt.Errorf("%w: %q", errTooManyPositionals, arg)
	}

	return inPositionals, nil
}

// dispatchFlag tries each parser in order until one consumes the arg at
// positional[i]. Returns tokens consumed (0 if no parser matched).
func dispatchFlag(parsers []flagParser, positional []string, i int, parsed *runArgs) (int, error) {
	for _, p := range parsers {
		consumed, err := p(positional, i, parsed)
		if err != nil {
			return 0, err
		}

		if consumed > 0 {
			return consumed, nil
		}
	}

	return 0, nil
}

func parseHelpFlag(args []string, i int, parsed *runArgs) (int, error) {
	if args[i] != "--help" && args[i] != "-h" {
		return 0, nil
	}

	parsed.help = true

	return 1, nil
}

func parseReportFlags(args []string, i int, parsed *runArgs) (int, error) {
	arg := args[i]
	switch arg {
	case flagNoReport:
		parsed.report.disabled = true

		return 1, nil
	case flagNoSaveReport:
		parsed.report.noSave = true

		return 1, nil
	}

	for flag, destination := range map[string]*string{
		flagReportFormat: &parsed.report.format,
		flagReportFile:   &parsed.report.file,
		flagReportHTML:   &parsed.report.html,
	} {
		if arg == flag {
			value, err := nextFlagValue(args, i)
			if err != nil {
				return 0, err
			}

			if err := validateReportFlagValue(flag, value); err != nil {
				return 0, err
			}

			*destination = value

			return consumedPairFlag, nil
		}

		if value, ok := strings.CutPrefix(arg, flag+"="); ok {
			if err := validateReportFlagValue(flag, value); err != nil {
				return 0, err
			}

			*destination = value

			return 1, nil
		}
	}

	return 0, nil
}

func validateReportFlagValue(flag, value string) error {
	if value == "" {
		return fmt.Errorf("%s: %w", flag, errFlagRequiresValue)
	}

	if flag == flagReportFormat && value != "json" {
		return fmt.Errorf("%w, got %q", errInvalidReportFormat, value)
	}

	return nil
}

func parseTypedParamFlag(args []string, i int, parsed *runArgs) (int, error) {
	arg := args[i]
	if !strings.HasPrefix(arg, "--") {
		return 0, nil
	}

	nameValue := strings.TrimPrefix(arg, "--")

	name, value, hasEquals := strings.Cut(nameValue, "=")
	if name == "" {
		return 0, fmt.Errorf("%w %q", errUnknownRunFlag, arg)
	}

	consumed := 1

	if !hasEquals {
		var err error

		value, err = nextTypedFlagValue(args, i)
		if err != nil {
			return 0, err
		}

		consumed = consumedPairFlag
	}

	if parsed.typedParams == nil {
		parsed.typedParams = make(map[string]string)
	}

	parsed.typedParams[name] = value

	return consumed, nil
}

func nextTypedFlagValue(args []string, i int) (string, error) {
	flag := args[i]
	if i+1 >= len(args) {
		return "", typedFlagRequiresValueError(flag)
	}

	next := args[i+1]
	if !strings.HasPrefix(next, "--=") &&
		(strings.HasPrefix(next, "--") || next == "-h" ||
			(strings.HasPrefix(next, "-") && (len(next) < 2 || next[1] < '0' || next[1] > '9'))) {
		return "", typedFlagRequiresValueError(flag)
	}

	return next, nil
}

func typedFlagRequiresValueError(flag string) error {
	return fmt.Errorf(
		"%s: %w; inspect 'stroppy run <workload> --help' and pass supported typed flags directly",
		flag,
		errFlagRequiresValue,
	)
}

// parseStepsFlag handles --steps and --no-steps in both space and equals forms.
// Returns the number of tokens consumed (0 if the arg is not a steps flag).
func parseStepsFlag(args []string, i int, parsed *runArgs) (int, error) {
	arg := args[i]

	switch {
	case arg == flagSteps || arg == flagNoSteps:
		value, err := nextFlagValue(args, i)
		if err != nil {
			return 0, err
		}

		vals := strings.Split(value, ",")
		if arg == flagSteps {
			parsed.steps = append(parsed.steps, vals...)
		} else {
			parsed.noSteps = append(parsed.noSteps, vals...)
		}

		return consumedPairFlag, nil

	case strings.HasPrefix(arg, flagSteps+"="):
		parsed.steps = append(parsed.steps, strings.Split(strings.TrimPrefix(arg, flagSteps+"="), ",")...)

		return 1, nil

	case strings.HasPrefix(arg, flagNoSteps+"="):
		parsed.noSteps = append(parsed.noSteps, strings.Split(strings.TrimPrefix(arg, flagNoSteps+"="), ",")...)

		return 1, nil
	}

	return 0, nil
}

// parseFileFlag handles -f and --file flags.
// Returns the number of tokens consumed (0 if the arg is not a file flag).
func parseFileFlag(args []string, i int, parsed *runArgs) (int, error) {
	arg := args[i]

	switch {
	case arg == "-f" || arg == "--file":
		value, err := nextFlagValue(args, i)
		if err != nil {
			return 0, err
		}

		parsed.fileArg = value

		return consumedPairFlag, nil

	case strings.HasPrefix(arg, "-f="):
		parsed.fileArg = strings.TrimPrefix(arg, "-f=")

		return 1, nil

	case strings.HasPrefix(arg, "--file="):
		parsed.fileArg = strings.TrimPrefix(arg, "--file=")

		return 1, nil
	}

	return 0, nil
}

// Named short forms use -d<name> and -D<name>; default is -d/-D.
func parseDriverFlags(args []string, i int, parsed *runArgs) (int, error) {
	arg := args[i]
	flag, value, equals := strings.Cut(arg, "=")
	name := ""
	option := false
	matched := false

	switch {
	case flag == "--driver":
		matched = true
	case flag == "--driver-opt":
		matched = true
		option = true
	case strings.HasPrefix(flag, "-D") && !strings.HasPrefix(flag, "--"):
		name = strings.TrimPrefix(flag, "-D")
		option = true
		matched = true
	case strings.HasPrefix(flag, "-d") && !strings.HasPrefix(flag, "--"):
		name = strings.TrimPrefix(flag, "-d")
		matched = true
	}

	if !matched {
		return 0, nil
	}

	if name != "" && (!validDriverName(name)) {
		return 0, fmt.Errorf("%w: driver name %q", errUnknownRunFlag, name)
	}

	consumed := 1

	if !equals {
		var err error

		value, err = nextFlagValue(args, i)
		if err != nil {
			return 0, err
		}

		consumed = 2
	}

	if option {
		key, val, err := splitKeyValue(value)
		if err != nil {
			return 0, err
		}

		if parsed.driverOpts == nil {
			parsed.driverOpts = map[string][][2]string{}
		}

		parsed.driverOpts[name] = append(parsed.driverOpts[name], [2]string{key, val})
	} else {
		if parsed.driverPresets == nil {
			parsed.driverPresets = map[string]string{}
		}

		parsed.driverPresets[name] = value
	}

	return consumed, nil
}

func validDriverName(name string) bool {
	if name == "" {
		return true
	}

	for i, r := range name {
		if i == 0 && (r < 'a' || r > 'z') {
			return false
		}

		if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '-' {
			return false
		}
	}

	return true
}

// splitKeyValue splits "key=value" into (key, value).
func splitKeyValue(s string) (key, val string, err error) {
	key, val, ok := strings.Cut(s, "=")
	if !ok {
		return "", "", fmt.Errorf("%w, got %q", errBadKeyValue, s)
	}

	return key, val, nil
}

func positionalAfterOptionsError(arg string) error {
	message := "script and sql_file must be adjacent before --"
	if strings.Contains(arg, "=") {
		message += "; quote driver values that contain spaces"
	}

	return fmt.Errorf("%w: %q; %s", errPositionalAfterOpt, arg, message)
}

func keyValuePositionalError(arg string) error {
	return fmt.Errorf(
		"%w: %q; key=value arguments must follow -D/--driver-opt ; quote values that contain spaces",
		errKeyValuePositional,
		arg,
	)
}

func isKeyValuePositional(arg string) bool {
	key, _, ok := strings.Cut(arg, "=")
	if !ok || key == "" || strings.ContainsAny(arg, " \t\n") {
		return false
	}

	for _, r := range key {
		if r == '_' || r == '-' || r == '.' || r >= '0' && r <= '9' ||
			r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' {
			continue
		}

		return false
	}

	return true
}

func nextFlagValue(args []string, i int) (string, error) {
	flag := args[i]
	if i+1 >= len(args) {
		return "", fmt.Errorf("%s: %w", flag, errFlagRequiresValue)
	}

	next := args[i+1]
	if strings.HasPrefix(next, "-") && next != "-" {
		return "", fmt.Errorf("%s: %w", flag, errFlagRequiresValue)
	}

	return next, nil
}

// applyDriverPreset loads a preset or parses raw JSON and sets it on the config map.
// If the value starts with '{', it's treated as a JSON driver config; otherwise as a preset name.
func applyDriverPreset(configs runner.DriverCLIConfigs, idx, value string) error {
	value = strings.TrimSpace(value)
	if strings.HasPrefix(value, "{") {
		cfg, err := runner.NewDriverCLIConfigFromJSON(value)
		if err != nil {
			return err
		}

		configs[idx] = &cfg

		return nil
	}

	preset, err := runner.LookupDriverPreset(value)
	if err != nil {
		return err
	}

	cfg := runner.NewDriverCLIConfigFromPreset(preset)
	configs[idx] = &cfg

	return nil
}

// applyDriverOpt applies a -D key=value override to the driver at the given index.
func applyDriverOpt(configs runner.DriverCLIConfigs, idx, key, value string) error {
	cfg, ok := configs[idx]
	if !ok {
		cfg = &runner.DriverCLIConfig{}
		configs[idx] = cfg
	}

	return cfg.ApplyOverride(key, value)
}

func driverPoolOverrides(driverType string, overrides []runner.DriverOverride) []runner.DriverOverride {
	mapped := make([]runner.DriverOverride, 0, len(overrides))
	for _, override := range overrides {
		if specificKey := poolSpecificDriverOverride(driverType, override.Key); specificKey != "" {
			override.Key = specificKey
		}

		found := false

		for index := range mapped {
			if mapped[index].Key == override.Key {
				mapped[index] = override
				found = true

				break
			}
		}

		if !found {
			mapped = append(mapped, override)
		}
	}

	return mapped
}

func poolSpecificDriverOverride(driverType, key string) string {
	field, ok := strings.CutPrefix(key, "pool.")
	if !ok {
		return ""
	}

	switch driverType {
	case "postgres", "picodata", "crdb", "yugabyte":
		switch field {
		case "maxConns", "minConns", "minIdleConns",
			"maxConnLifetime", "maxConnIdleTime", "traceLogLevel",
			"defaultQueryExecMode", "descriptionCacheCapacity", "statementCacheCapacity":
			return "postgres." + field
		default:
			return ""
		}
	case "mysql", "tidb", "ydb":
		switch field {
		case "maxOpenConns", "maxIdleConns", "connMaxLifetime", "connMaxIdleTime":
			return "sql." + field
		default:
			return ""
		}
	default:
		return ""
	}
}
