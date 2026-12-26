// this package contains what previously was run in main.go arranged as a library
package meshsync

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/meshery/meshkit/broker"
	"github.com/meshery/meshkit/broker/nats"
	"github.com/meshery/meshkit/logger"
	mesherykube "github.com/meshery/meshkit/utils/kubernetes"
	"github.com/meshery/meshsync/internal/channels"
	"github.com/meshery/meshsync/internal/config"
	"github.com/meshery/meshsync/internal/discovery"
	k8sdiscovery "github.com/meshery/meshsync/internal/discovery/kubernetes"
	"github.com/meshery/meshsync/internal/output"
	"github.com/meshery/meshsync/pkg/model"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
)

// TODO fix cyclop error
// Error: main.go:46:1: calculated cyclomatic complexity for function mainWithExitCode is 25, max is 10 (cyclop)
//
//nolint:cyclop
func Run(log logger.Handler, optsSetters ...OptionsSetter) error {
	return runWithPlatformRegistry(log, nil, optsSetters...)
}

//nolint:cyclop
func runWithPlatformRegistry(
	log logger.Handler,
	registerPlatforms func(*discovery.Registry),
	optsSetters ...OptionsSetter,
) error {
	options := startingOptions()
	for _, setOptions := range optsSetters {
		// test case: "output mode channel: must not fail when has nil in options setter"
		if setOptions != nil {
			setOptions(&options)
		}
	}
	if options.Context == nil {
		options.Context = context.Background()
	}
	if !slices.Contains(AllowedOutputModes, options.OutputMode) {
		return fmt.Errorf(
			"unsupported output mode \"%s\", supported list is [%s]",
			options.OutputMode,
			strings.Join(AllowedOutputModes, ", "),
		)
	}
	if !slices.Contains(AllowedPlatforms, options.Platform) {
		return discovery.ErrUnknownPlatform(options.Platform)
	}
	if err := options.validateExitAfterSync(); err != nil {
		return err
	}

	// Serve liveness/readiness endpoints as early as possible so that
	// /healthz responds even while the broker is still unreachable; shut them
	// down when Run exits so library callers don't leak the port/goroutine.
	health := newHealthServer()
	stopHealth := health.start(log, ":"+config.Server["port"])
	defer stopHealth()

	// Initialize kubeclient
	// options.KubeConfig is nil by default
	kubeClient, err := mesherykube.New(options.KubeConfig)
	if err != nil {
		return err
	}

	useCRDFlag, crNamespace := determineUseCRDFlag(options, log, kubeClient)

	crdConfigs, errGetMeshsyncCRDConfigs := getMeshsyncCRDConfigs(useCRDFlag, kubeClient, crNamespace)
	if errGetMeshsyncCRDConfigs != nil {
		// no configs found from meshsync CRD log warning
		logWarnf(log, "meshsync: %v", errGetMeshsyncCRDConfigs)
	}
	// Config init and seed
	cfg, err := config.New(options.MeshkitConfigProvider)
	if err != nil {
		return err
	}

	serverCfg := maps.Clone(config.Server)
	serverCfg["version"] = options.Version
	err = cfg.SetObject(config.ServerKey, serverCfg)
	if err != nil {
		return err
	}

	// MeshSync no longer writes its build version into its own CR: spec is the
	// operator's (and the user's) declaration of DESIRED state — the operator
	// maps spec.version to the image tag — so a self-report there fights the
	// controller and can roll the Deployment to the reporter's own version.
	// The running version is still advertised over the broker (meshsync-meta).

	// Keep package-level defaults immutable so concurrent embedded Run calls
	// neither race on globals nor overwrite another cluster's watch list.
	pipelines := config.Pipelines
	listeners := config.Listeners
	if crdConfigs != nil {
		// Use the CRD-derived pipelines whenever a config was produced, even
		// if the watch-list filtered down to zero pipelines: an explicit
		// whitelist/blacklist that matches nothing means "watch nothing" and must
		// not silently fall back to the full default set. The default pipelines
		// apply only when there was no CRD config at all (crdConfigs == nil), e.g.
		// a CRD read/parse error; their Events are backfilled in config's init()
		// so they still publish rather than silently dropping everything.
		//
		// config.Pipelines itself is left untouched: it is the template every
		// watch-list is filtered from, and the MeshSync CR watch re-parses the
		// watch-list against it on every change.
		pipelines = crdConfigs.Pipelines

		if len(crdConfigs.Listeners) > 0 {
			listeners = crdConfigs.Listeners
		}
	}

	cfg.SetKey(config.BrokerURL, os.Getenv("BROKER_URL"))

	err = cfg.SetObject(config.ResourcesKey, pipelines)
	if err != nil {
		return err
	}

	err = cfg.SetObject(config.ListenersKey, listeners)
	if err != nil {
		return err
	}

	outputProcessor := output.NewProcessor()
	var br broker.Handler
	if options.OutputMode == config.OutputModeBroker {
		// take from options; if nil, instantiate;
		// this allows to provide custom implementation of broker.Handler interface
		br = options.BrokerHandler
		if br == nil {
			brokerHandler, errNatsNew := createNatsBrokerHandler(
				log,
				options.PingEndpoint,
				cfg.GetKey(config.BrokerURL),
			)
			if errNatsNew != nil {
				return errNatsNew
			}
			// Run owns this connection, so release it (and its infinite
			// reconnect loop) when Run returns: on normal exit this runs after
			// close(stopCh) and discoverer.Shutdown(), and it also covers early
			// error returns such as registry.Build failing. A caller-supplied
			// options.BrokerHandler is never closed here.
			defer brokerHandler.CloseConnection()
			br = brokerHandler
		}
		// the broker handler exists (nats.New succeeded or a custom
		// handler was provided): report ready on /readyz while it is connected
		health.markReady(br.IsConnected)

		var brokerWriter output.Writer = output.NewBrokerWriter(br)
		// Opt-in content deduplication (OFF by default). The dedup cache persists
		// across informer resyncs, and a resync is a recovery path, so the safe
		// default is to republish everything. Operators who want to trade a small
		// amount of memory for reduced broker/DB churn enable it explicitly.
		if brokerContentDedupEnabled() {
			logInfo(log, "meshsync: broker content deduplication enabled")
			brokerWriter = output.NewContentDeduplicatorWriter(brokerWriter)
		}
		outputProcessor.SetOutput(brokerWriter)
	}

	var files *fileOutput
	if options.OutputMode == config.OutputModeFile {
		files, err = openFileOutput(options)
		if err != nil {
			return err
		}
		outputProcessor.SetOutput(files.writer)
	}
	// Covers the early returns. Closing twice is harmless.
	defer func() { _ = files.close() }()

	chPool := channels.NewChannelPool()

	var blackList []string
	if crdConfigs != nil {
		blackList = crdConfigs.BlackList
	}

	// Nil unless this is a one-shot run. The CRD and MeshSync CR watches can
	// restart discovery, so a one-shot run does not start them.
	snapshot := newSnapshot(options, kubeClient, files.interrupt)
	watchCRDs := useCRDFlag && snapshot == nil
	if useCRDFlag && snapshot != nil {
		logInfo(log, "meshsync: one-shot snapshot covers the configured watch-list and enabled Tier-3 infrastructure, not every CRD installed in the cluster")
	}

	// Each platform registers a factory; Build constructs a fresh Discoverer.
	registry := discovery.NewRegistry()
	if registerPlatforms != nil {
		registerPlatforms(registry)
	} else {
		registry.Register(model.PlatformKubernetes, func() (discovery.Discoverer, error) {
			return k8sdiscovery.New(k8sdiscovery.Options{
				Config:     cfg,
				KubeClient: kubeClient,
				Log:        normalizeLogger(log),
				Broker:     br,
				// The Kubernetes Discoverer's Handler needs a writer at construction;
				// Watch replaces its emit with the one passed below.
				OutputWriter: outputProcessor,
				ChannelPool:  chPool,
				OutputFiltration: config.NewOutputFiltrationContainer(
					config.NewOutputNamespaceSet(options.OnlyK8sNamespaces...),
					config.NewOutputResourceSet(options.OnlyK8sResources),
				),
				BlackList: blackList,
				// WatchCRDs also starts the MeshSync CR watch, which hot-reloads
				// the watch-list; crdConfigs is the watch-list in effect now (nil
				// when the CR could not be read or parsed at startup).
				WatchCRDs: watchCRDs,
				WatchList: crdConfigs,
				// The MeshSync CR watch follows the CR in the namespace it was
				// found in at startup.
				MeshsyncCRNamespace: crNamespace,
				// even so the config param name starts with OutputMode
				// it is not only output but also input
				// in that case if  OutputMode is not OutputModeBroker
				// there is no nats at all, so we do not subscribe to any topic
				ListenToRequests: options.OutputMode == config.OutputModeBroker,
				// File snapshots have no broker ReSync listener and may also write
				// an -extended all-events log, so bypass the dropping queue to keep
				// snapshot output lossless.
				DisableQueue: options.OutputMode == config.OutputModeFile,
				Snapshot:     snapshot,
			})
		})
	}
	discoverer, err := registry.Build(options.Platform)
	if err != nil {
		return err
	}

	// Start the main meshsync run
	stopCh := chPool[channels.Stop].(channels.StopChannel)
	// Handle graceful shutdown. Registered before discovery starts, so a signal
	// that arrives once discovery is running is never missed.
	osCh := chPool[channels.OS].(channels.OSChannel)
	signal.Notify(osCh, syscall.SIGTERM, os.Interrupt)

	watchDone := make(chan struct{})
	var errWatch error
	go func() {
		defer close(watchDone)
		errWatch = discoverer.Watch(
			options.Context,
			stopCh,
			discovery.WriterEmitFunc(outputProcessor),
		)
		if errWatch != nil {
			logError(log, errWatch)
		}
	}()

	logInfo(log, "meshsync: run started")

	if snapshot != nil {
		defer signal.Stop(osCh)
		return finishSnapshot(log, options, snapshot, files, snapshotRun{
			osCh: osCh, watchDone: watchDone, stopCh: stopCh, discoverer: discoverer, watchErr: &errWatch,
		})
	}

	watchExited := waitForShutdown(options.Context, osCh, watchDone, options.StopAfterDuration, log)

	// StopChannel.Stop() is idempotent and mutex-guarded so an earlier Stop call
	// cannot trigger a double-close panic on shutdown.
	stopCh.Stop()
	discoverer.Shutdown()
	<-watchDone
	logInfo(log, "meshsync: shutting down")

	// When shutdown was triggered externally (signal, context cancel, or
	// stopAfter), treat a cancellation error from Watch as a clean exit.
	if !watchExited && (errors.Is(errWatch, context.Canceled) || errors.Is(errWatch, context.DeadlineExceeded)) {
		return nil
	}
	return errWatch
}

// waitForShutdown blocks until stopAfter elapses (when > -1), an OS signal
// arrives on osCh, ctx is canceled, or watchDone closes (early Watch exit).
// A nil ctx is accepted and simply never fires. It reports true only when
// watchDone fired first. Using time.NewTimer with defer Stop avoids leaking a
// timer or helper goroutine when shutdown is triggered early.
func waitForShutdown(
	ctx context.Context,
	osCh <-chan os.Signal,
	watchDone <-chan struct{},
	stopAfter time.Duration,
	log logger.Handler,
) bool {
	var timeoutCh <-chan time.Time
	if stopAfter > -1 {
		stopTimer := time.NewTimer(stopAfter)
		defer stopTimer.Stop()
		timeoutCh = stopTimer.C
	}
	var ctxDone <-chan struct{}
	if ctx != nil {
		ctxDone = ctx.Done()
	}

	select {
	case <-timeoutCh:
		logDebugf(log, "meshsync: stopping after %s", stopAfter)
	case <-osCh:
	case <-ctxDone:
		logDebug(log, "meshsync: cancellation signal received from client code")
	case <-watchDone:
		logDebug(log, "meshsync: discoverer watch exited; initiating shutdown")
		return true
	}
	return false
}

// brokerContentDedupEnabled reports whether the operator opted into broker
// content deduplication via config.EnvBrokerContentDedup. An unset or
// unparseable value means disabled, preserving the default republish-everything
// behaviour.
func brokerContentDedupEnabled() bool {
	enabled, err := strconv.ParseBool(os.Getenv(config.EnvBrokerContentDedup))
	return err == nil && enabled
}

// connectivityTestTimeout bounds how long connectivityTest keeps retrying
// before it gives up and returns an error.
const connectivityTestTimeout = 5 * time.Minute

// brokerHost extracts the host part of a broker URL, stripping the scheme,
// credentials (userinfo) and port if present. URLs without a scheme, such as
// "host:4222", are treated as nats:// URLs. IPv6 literals are returned
// without brackets.
func brokerHost(brokerURL string) (string, error) {
	rawURL := brokerURL
	if !strings.Contains(rawURL, "://") {
		rawURL = "nats://" + rawURL
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return "", fmt.Errorf("invalid broker url %q: %w", brokerURL, err)
	}
	host := u.Hostname()
	if host == "" {
		return "", fmt.Errorf("no host found in broker url %q", brokerURL)
	}
	return host, nil
}

// brokerPingURL builds the URL of the broker monitoring endpoint. pingEndpoint
// holds the port and path, such as ":8222/connz". An IPv6 host gets the
// brackets a URL needs around it.
func brokerPingURL(brokerURL, pingEndpoint string) (string, error) {
	host, err := brokerHost(brokerURL)
	if err != nil {
		return "", err
	}
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	return "http://" + host + pingEndpoint, nil
}

// brokerPingURLs parses a single broker URL or a comma-separated NATS seed
// list into per-endpoint HTTP monitoring URLs.
func brokerPingURLs(brokerURL, pingEndpoint string) ([]string, error) {
	if strings.TrimSpace(brokerURL) == "" {
		single, err := brokerPingURL("", pingEndpoint)
		if err != nil {
			return nil, err
		}
		return []string{single}, nil
	}
	parts := strings.Split(brokerURL, ",")
	pingURLs := make([]string, 0, len(parts))
	for _, part := range parts {
		pingURL, err := brokerPingURL(strings.TrimSpace(part), pingEndpoint)
		if err != nil {
			return nil, err
		}
		pingURLs = append(pingURLs, pingURL)
	}
	return pingURLs, nil
}

const brokerPingTimeout = 5 * time.Second

// connectivityTest makes sure at least one broker monitoring endpoint is
// reachable before the NATS client is started. It retries once per second and
// gives up once the timeout elapses, returning an error so that the caller exits
// visibly instead of spinning forever.
func connectivityTest(log logger.Handler, pingEndpoint string, brokerURL string, timeout time.Duration) error {
	pingURLs, err := brokerPingURLs(brokerURL, pingEndpoint)
	if err != nil {
		return err
	}
	client := &http.Client{Timeout: brokerPingTimeout}
	defer client.CloseIdleConnections()

	deadline := time.Now().Add(timeout)
	for {
		failedURL, errPing := probeAnyBrokerPingURLUntil(client, pingURLs, deadline)
		if errPing == nil {
			return nil
		}
		logWarnf(log, "meshsync: broker connectivity test failed for %s: %v, retrying...", failedURL, errPing)
		if !time.Now().Before(deadline) {
			return fmt.Errorf("broker connectivity test did not succeed within %s: %s: %w", timeout, failedURL, errPing)
		}
		time.Sleep(1 * time.Second)
	}
}

func probeAnyBrokerPingURL(client *http.Client, pingURLs []string) (string, error) {
	var failedURL string
	var lastErr error
	for _, pingURL := range pingURLs {
		if err := pingBrokerWithClient(client, pingURL); err == nil {
			return "", nil
		} else {
			failedURL = pingURL
			lastErr = err
		}
	}
	return failedURL, lastErr
}

// probeAnyBrokerPingURLUntil probes seeds in order while bounding each request
// to the smaller of brokerPingTimeout and the remaining deadline, stopping
// between seeds once the deadline has elapsed. When deadline has already passed
// before the first seed (for example timeout == 0), it still attempts the first
// seed once so callers get a concrete probe error.
func probeAnyBrokerPingURLUntil(client *http.Client, pingURLs []string, deadline time.Time) (string, error) {
	var failedURL string
	var lastErr error
	for i, pingURL := range pingURLs {
		remaining := time.Until(deadline)
		if i > 0 && remaining <= 0 {
			break
		}
		reqTimeout := brokerPingTimeout
		if remaining > 0 && remaining < reqTimeout {
			reqTimeout = remaining
		}
		reqCtx, cancel := context.WithTimeout(context.Background(), reqTimeout)
		err := pingBrokerWithContext(reqCtx, client, pingURL)
		cancel()
		if err == nil {
			return "", nil
		}
		failedURL = pingURL
		lastErr = err
	}
	return failedURL, lastErr
}

// pingBrokerWithClient performs a single HTTP GET against the broker monitoring
// endpoint and reports any failure to reach it or non-OK response status.
// Draining the body before Close allows keep-alive reuse across retries.
func pingBrokerWithClient(client *http.Client, pingURL string) error {
	return pingBrokerWithContext(context.Background(), client, pingURL)
}

func pingBrokerWithContext(ctx context.Context, client *http.Client, pingURL string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, pingURL, nil)
	if err != nil {
		return err
	}
	resp, err := client.Do(req) //nolint
	if err != nil {
		return err
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
		_ = resp.Body.Close()
	}()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("unexpected response status %q", resp.Status)
	}
	return nil
}

func createNatsBrokerHandler(log logger.Handler, pingEndpoint string, brokerURL string) (broker.Handler, error) {
	if err := connectivityTest(
		log,
		pingEndpoint,
		brokerURL,
		connectivityTestTimeout,
	); err != nil {
		return nil, err
	}
	opts := natsBrokerOptions(brokerURL)
	opts.Logger = normalizeLogger(log)
	return nats.New(opts)
}

// natsBrokerOptions returns the NATS client options MeshSync connects with.
//
// MaxReconnect is negative (infinite): with a finite budget the client closes
// the connection for good once a broker outage outlasts it (60 x 2s was about
// two minutes), leaving MeshSync running but publishing nothing until it is
// restarted by hand.
//
// RetryOnFailedConnect is deliberately left false: connectivityTest has already
// confirmed the broker is reachable, and a failing initial connect must still
// make Run return an error instead of starting with a dead connection.
func natsBrokerOptions(brokerURL string) nats.Options {
	return nats.Options{
		URLS:           []string{brokerURL},
		ConnectionName: "meshsync",
		Username:       "",
		Password:       "",
		ReconnectWait:  2 * time.Second,
		MaxReconnect:   -1,
	}
}

// determineUseCRDFlag reports whether the MeshSync CR can be read, and the
// namespace it was read from: options.MeshsyncCRNamespace first, then
// config.DefaultMeshsyncCRNamespace.
//
// A read that fails for any reason other than NotFound is logged as a
// warning, in either namespace. The default namespace is still tried after
// such a failure in the first one, as it is when the CR is simply not there:
// MeshSync has always read its CR in the default namespace, so a failed read
// in the new first namespace must not leave an install whose CR is still in
// the default namespace worse off than before.
func determineUseCRDFlag(
	options Options,
	log logger.Handler,
	kubeClient *mesherykube.Client,
) (bool, string) {
	// if output mode is not broker generally it is not expected to have CRD present in cluster.
	// theoretically CRD could be present even in file output mode.
	// hence check if CRD are present in the cluster,
	// and only skip them if it is not present.
	if kubeClient != nil {
		for _, crNamespace := range meshsyncCRNamespaces(options.MeshsyncCRNamespace) {
			crd, errGetMeshsyncCRD := config.GetMeshsyncCRD(kubeClient.DynamicKubeClient, crNamespace)
			if crd != nil && errGetMeshsyncCRD == nil {
				logDebugf(
					log,
					"meshsync: running in %s output mode and meshsync CRD is present in the cluster (namespace %s)",
					options.OutputMode,
					crNamespace,
				)
				return true, crNamespace
			}
			// A missing CR is the expected case and needs no warning. Any other
			// error (RBAC, an unreachable API server) would otherwise hide behind
			// the next namespace or the default watch-list.
			if errGetMeshsyncCRD != nil && !apierrors.IsNotFound(errGetMeshsyncCRD) {
				logWarnf(log, "meshsync: could not read the MeshSync CR in namespace %s: %v", crNamespace, errGetMeshsyncCRD)
			}
		}
	}
	logDebugf(
		log,
		"meshsync: running in %s mode and NO meshsync CRD is present in the cluster",
		options.OutputMode,
	)

	return false, ""
}

// meshsyncCRNamespaces lists the namespaces to look for the MeshSync CR in:
// crNamespace, if it is set, and then config.DefaultMeshsyncCRNamespace, so a
// CR in the default namespace is still found as before.
func meshsyncCRNamespaces(crNamespace string) []string {
	crNamespace = strings.TrimSpace(crNamespace)
	if crNamespace == "" || crNamespace == config.DefaultMeshsyncCRNamespace {
		return []string{config.DefaultMeshsyncCRNamespace}
	}
	return []string{crNamespace, config.DefaultMeshsyncCRNamespace}
}

func getMeshsyncCRDConfigs(useCRDFlag bool, kubeClient *mesherykube.Client, crNamespace string) (*config.MeshsyncConfig, error) {
	if useCRDFlag {
		// get configs from meshsync crd if available
		if kubeClient == nil {
			return config.GetMeshsyncCRDConfigs(nil, crNamespace)
		}
		return config.GetMeshsyncCRDConfigs(kubeClient.DynamicKubeClient, crNamespace)
	}
	// get configs from local variable
	return config.GetMeshsyncCRDConfigsLocal()
}
