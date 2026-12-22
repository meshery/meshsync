package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	configprovider "github.com/meshery/meshkit/config/provider"
	"github.com/meshery/meshkit/logger"
	"github.com/meshery/meshsync/internal/config"
	libmeshsync "github.com/meshery/meshsync/pkg/lib/meshsync"
	"github.com/sirupsen/logrus"
	"github.com/spf13/viper"
)

// notSet is the placeholder for build values that the build did not embed.
const notSet = "Not Set"

const (
	stopAfterFlag     = "stopAfter"
	exitAfterSyncFlag = "exitAfterSync"
	syncTimeoutFlag   = "syncTimeout"

	defaultSyncTimeout = 2 * time.Minute

	// exitCodeIncomplete reports a one-shot snapshot that is missing something.
	exitCodeIncomplete = 3
)

// version and commitsha are set at build time with
// -ldflags "-X main.version=... -X main.commitsha=..." (see Dockerfile).
// They must stay constant-initialized string variables for -X to apply.
var (
	version   = notSet
	commitsha = notSet
)

var (
	serviceName  = "meshsync"
	provider     = configprovider.ViperKey
	pingEndpoint = ":8222/connz"
	// serviceAccountNamespaceFile holds the namespace of the pod MeshSync runs
	// in; Kubernetes mounts it with the pod's service account token.
	serviceAccountNamespaceFile = "/var/run/secrets/kubernetes.io/serviceaccount/namespace"
)

// cliOptions holds the parsed command-line input params.
type cliOptions struct {
	outputMode        string
	outputFileName    string
	outputNamespaces  []string
	outputResources   []string
	stopAfterDuration time.Duration
	exitAfterSync     bool
	syncTimeout       time.Duration
	printVersion      bool
}

func main() {
	os.Exit(run(os.Args[0], os.Args[1:], os.Stdout, os.Stderr, startMeshSync))
}

// run parses args and either prints the build version or hands the options to
// start, returning the process exit code. Exit codes for help (0) and invalid
// flags (2) match the flag package's ExitOnError behavior; unexpected
// positional arguments also exit 2.
func run(program string, args []string, stdout, stderr io.Writer, start func(cliOptions) int) int {
	opts, exitCode, ok := parseFlags(program, args, stderr)
	if !ok {
		return exitCode
	}

	// The version path must not reach start: no config, logger, health
	// server, Kubernetes client or broker.
	if opts.printVersion {
		if _, err := fmt.Fprintln(stdout, versionLine(version, commitsha)); err != nil {
			_, _ = fmt.Fprintln(stderr, err)
			return 1
		}
		return 0
	}
	return start(opts)
}

// versionLine formats the embedded build values for --version.
func versionLine(buildVersion, buildCommit string) string {
	return fmt.Sprintf("%s version=%s commit=%s", serviceName, buildValue(buildVersion), buildValue(buildCommit))
}

// buildValue returns value, or "unknown" when the build did not embed one.
func buildValue(value string) string {
	value = strings.TrimSpace(value)
	if value == "" || value == notSet {
		return "unknown"
	}
	return value
}

// startMeshSync sets up the logger and runs MeshSync with opts, returning the
// process exit code.
func startMeshSync(opts cliOptions) int {
	viper.SetDefault("BUILD", version)
	viper.SetDefault("COMMITSHA", commitsha)

	// Initialize Logger instance
	logLevel := int(logrus.InfoLevel)
	if strings.ToLower(os.Getenv("DEBUG")) == "true" || os.Getenv("DEBUG") == "1" {
		logLevel = int(logrus.DebugLevel)
	}

	log, errLoggerNew := logger.New(serviceName, logger.Options{
		Format:           logger.SyslogLogFormat,
		LogLevel:         logLevel,
		EnableCallerInfo: logLevel == int(logrus.DebugLevel),
	})
	if errLoggerNew != nil {
		fmt.Println(errLoggerNew)
		return 1
	}

	runOptions := []libmeshsync.OptionsSetter{
		libmeshsync.WithOutputMode(opts.outputMode),
		libmeshsync.WithOutputFileName(opts.outputFileName),
		libmeshsync.WithOnlyK8sNamespaces(opts.outputNamespaces...),
		libmeshsync.WithOnlyK8sResources(opts.outputResources),
		libmeshsync.WithStopAfterDuration(opts.stopAfterDuration),
		libmeshsync.WithVersion(version),
		libmeshsync.WithPingEndpoint(pingEndpoint),
		libmeshsync.WithMeshkitConfigProvider(provider),
		// The operator deploys MeshSync into the namespace of its CR.
		libmeshsync.WithMeshsyncCRNamespace(podNamespace(serviceAccountNamespaceFile)),
	}
	if opts.exitAfterSync {
		runOptions = append(runOptions, libmeshsync.WithExitAfterSync(opts.syncTimeout))
	}

	err := libmeshsync.Run(log, runOptions...)
	if err != nil {
		log.Error(err)
	}
	return exitCodeFor(err)
}

// exitCodeFor maps the error Run returned to the process exit code.
func exitCodeFor(err error) int {
	var incomplete *libmeshsync.IncompleteSyncError
	switch {
	case err == nil:
		return 0
	case errors.As(err, &incomplete):
		return exitCodeIncomplete
	default:
		return 1
	}
}

// checkSyncFlags returns why the one-shot flags in fs cannot be used together,
// or "" when they can.
func checkSyncFlags(fs *flag.FlagSet, opts cliOptions) string {
	set := make(map[string]bool)
	fs.Visit(func(f *flag.Flag) { set[f.Name] = true })

	switch {
	case !opts.exitAfterSync && set[syncTimeoutFlag]:
		return "-syncTimeout requires -exitAfterSync"
	case !opts.exitAfterSync:
		return ""
	case opts.outputMode != config.OutputModeFile:
		return "-exitAfterSync requires -output file"
	case set[stopAfterFlag]:
		return "-exitAfterSync cannot be used with -stopAfter"
	case opts.syncTimeout <= 0:
		return "-syncTimeout must be greater than zero"
	}
	return ""
}

// podNamespace returns the namespace written in path, the pod's service
// account namespace file, or "" when MeshSync does not run in a pod.
func podNamespace(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

// parseFlags parses args with a FlagSet of its own, so parsing has no
// package-level state. Usage and parse errors are written to output. When ok
// is false the caller should exit with exitCode: 0 for -h/-help, 2 for an
// invalid flag or an unexpected positional argument.
func parseFlags(program string, args []string, output io.Writer) (opts cliOptions, exitCode int, ok bool) {
	fs := flag.NewFlagSet(program, flag.ContinueOnError)
	fs.SetOutput(output)

	notUsedBrokerURL := ""
	fs.StringVar(
		&notUsedBrokerURL,
		"broker-url",
		"",
		"Broker URL (note: primarily configured via BROKER_URL env var; this flag is for compatibility and its value is ignored).",
	)
	fs.StringVar(
		&opts.outputMode,
		"output",
		config.OutputModeBroker,
		fmt.Sprintf("output mode: \"%s\" or \"%s\"", config.OutputModeBroker, config.OutputModeFile),
	)
	fs.StringVar(
		&opts.outputFileName,
		"outputFile",
		"",
		"output file where to put the meshsync events (cluster snapshot), only applicable for file output mode (default \"./meshery-cluster-snapshot-YYYYMMDD-00.yaml\")",
	)
	var outputNamespacesString string
	fs.StringVar(
		&outputNamespacesString,
		"outputNamespaces",
		"",
		"k8s namespaces for which limit the output, comma separated list f.e. \"default,agile-otter\", applicable for both broker and file output mode",
	)
	var outputResourcesString string
	fs.StringVar(
		&outputResourcesString,
		"outputResources",
		"",
		"k8s resources for which limit the output, comma separated case insensitive list of k8s resources, f.e. \"pod,deployment,service\", applicable for both broker and file output mode",
	)
	fs.DurationVar(
		&opts.stopAfterDuration,
		stopAfterFlag,
		-1,
		"stop meshsync execution after specified duration, excepts value which is parsable by time.ParseDuration,  f.e. 8s",
	)
	fs.BoolVar(
		&opts.exitAfterSync,
		exitAfterSyncFlag,
		false,
		"exit once every resource is loaded and written, only applicable for file output mode; exits with code 3 when the snapshot is incomplete",
	)
	fs.DurationVar(
		&opts.syncTimeout,
		syncTimeoutFlag,
		defaultSyncTimeout,
		"maximum time to wait for the resources, only applicable with -exitAfterSync",
	)
	fs.BoolVar(
		&opts.printVersion,
		"version",
		false,
		"print the build version and commit, then exit",
	)

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return cliOptions{}, 0, false
		}
		return cliOptions{}, 2, false
	}

	// MeshSync takes no positional arguments. Parsing stops at the first one,
	// so without this check "meshsync extra --version" would ignore the flag
	// and start MeshSync.
	if fs.NArg() > 0 {
		_, _ = fmt.Fprintf(output, "unexpected argument(s): %s\n", strings.Join(fs.Args(), " "))
		fs.Usage()
		return cliOptions{}, 2, false
	}

	if problem := checkSyncFlags(fs, opts); problem != "" {
		_, _ = fmt.Fprintln(output, problem)
		fs.Usage()
		return cliOptions{}, 2, false
	}

	outputNamespacesString = strings.TrimSpace((outputNamespacesString))
	if outputNamespacesString != "" {
		opts.outputNamespaces = strings.Split(outputNamespacesString, ",")
	}

	outputResourcesString = strings.TrimSpace((outputResourcesString))
	if outputResourcesString != "" {
		opts.outputResources = strings.Split(outputResourcesString, ",")
	}
	return opts, 0, true
}
