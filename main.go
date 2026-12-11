package main

import (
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

var (
	serviceName  = "meshsync"
	provider     = configprovider.ViperKey
	version      = "Not Set"
	commitsha    = "Not Set"
	pingEndpoint = ":8222/connz"
)

// command line input params
var (
	printVersion      bool
	outputMode        string
	outputFileName    string
	outputNamespaces  []string
	outputResources   []string
	stopAfterDuration time.Duration
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout))
}

func run(args []string, stdout io.Writer) int {
	if err := parseFlags(args); err != nil {
		return 2
	}
	if printVersion {
		fmt.Fprintf(stdout, "meshsync version=%s commit=%s\n", versionLabel(version), versionLabel(commitsha))
		return 0
	}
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
		fmt.Fprintln(stdout, errLoggerNew)
		return 1
	}

	if err := libmeshsync.Run(
		log,
		libmeshsync.WithOutputMode(outputMode),
		libmeshsync.WithOutputFileName(outputFileName),
		libmeshsync.WithOnlyK8sNamespaces(outputNamespaces...),
		libmeshsync.WithOnlyK8sResources(outputResources),
		libmeshsync.WithStopAfterDuration(stopAfterDuration),
		libmeshsync.WithVersion(version),
		libmeshsync.WithPingEndpoint(pingEndpoint),
		libmeshsync.WithMeshkitConfigProvider(provider),
	); err != nil {
		log.Error(err)
		return 1
	}
	return 0
}

func versionLabel(value string) string {
	if value == "" || value == "Not Set" {
		return "unknown"
	}
	return value
}

func parseFlags(args []string) error {
	notUsedBrokerURL := ""
	flag.StringVar(
		&notUsedBrokerURL,
		"broker-url",
		"",
		"Broker URL (note: primarily configured via BROKER_URL env var; this flag is for compatibility and its value is ignored).",
	)
	flag.StringVar(
		&outputMode,
		"output",
		config.OutputModeBroker,
		fmt.Sprintf("output mode: \"%s\" or \"%s\"", config.OutputModeBroker, config.OutputModeFile),
	)
	flag.StringVar(
		&outputFileName,
		"outputFile",
		"",
		"output file where to put the meshsync events (cluster snapshot), only applicable for file output mode (default \"./meshery-cluster-snapshot-YYYYMMDD-00.yaml\")",
	)
	var outputNamespacesString string
	flag.StringVar(
		&outputNamespacesString,
		"outputNamespaces",
		"",
		"k8s namespaces for which limit the output, comma separated list f.e. \"default,agile-otter\", applicable for both broker and file output mode",
	)
	var outputResourcesString string
	flag.StringVar(
		&outputResourcesString,
		"outputResources",
		"",
		"k8s resources for which limit the output, comma separated case insensitive list of k8s resources, f.e. \"pod,deployment,service\", applicable for both broker and file output mode",
	)
	flag.DurationVar(
		&stopAfterDuration,
		"stopAfter",
		-1,
		"stop meshsync execution after specified duration, excepts value which is parsable by time.ParseDuration,  f.e. 8s",
	)

	flag.BoolVar(
		&printVersion,
		"version",
		false,
		"print the build version and commit and exit",
	)

	// Parse the command=line flags to get the output mode
	if err := flag.CommandLine.Parse(args); err != nil {
		return err
	}

	outputNamespacesString = strings.TrimSpace((outputNamespacesString))
	if outputNamespacesString != "" {
		outputNamespaces = strings.Split(outputNamespacesString, ",")
	}

	outputResourcesString = strings.TrimSpace((outputResourcesString))
	if outputResourcesString != "" {
		outputResources = strings.Split(outputResourcesString, ",")
	}
	return nil
}
