# Architecture

## Overview

MeshSync is a standalone Go binary, one instance per managed Kubernetes cluster. It has no HTTP API and no persistent store of its own: it watches the API server via dynamic informers, converts each object into a canonical model, deduplicates, and publishes the result over NATS (default) or to a snapshot file.

```
main.go --parses CLI flags--> pkg/lib/meshsync.Run(...)
                                      |
                                      v
                          discovery.Registry.Build(Options.Platform)
                                      |
                                      v
                 internal/discovery/kubernetes.Discoverer (Watch)
                                      |
                                      v
                              meshsync.Handler (meshsync/meshsync.go)
                                      |  dynamic informer factory (client-go)
                                      v
                          internal/pipeline.New(...)  <-- rebuilt every run/resync
                                      |
                    +-----------------+------------------+
                    | Global-resource  | Local-resource    | StartInformers
                    | discovery stage  | discovery stage   | stage
                    +-----------------+------------------+
                                      |
                                      v  discovery.EmitFunc (model.DiscoveredResource)
                                      v
                          internal/output.Writer  (broker | file | composite)
                                      |            with internal/output dedup
                                      v
                     NATS broker (Meshery Server consumes it) or snapshot file
```

## Entry Point and Handler

- `main.go` parses flags (`-output`, `-outputFile`, `-outputNamespaces`, `-outputResources`, `-stopAfter`, `-exitAfterSync`, `-syncTimeout`, `-version`) into a local `FlagSet`, rejects positional arguments with exit 2 (flag parsing stops at the first one, so `meshsync extra --version` would otherwise start MeshSync), and calls `pkg/lib/meshsync.Run(...)`, which builds the platform's `Discoverer` through `internal/discovery` (see below). `-version` prints `meshsync version=<version> commit=<commit>` from the `-ldflags` build values (`unknown` when a value is empty or `Not Set`) and exits before any config, logger, health server, Kubernetes client or broker is set up; `run` takes the startup function as a parameter so unit tests can assert that path is never entered.
- `meshsync.Handler` (`meshsync/meshsync.go`) holds the config, logger, broker handle, dynamic informer factory, kube client, channel pool, emit function (`discovery.EmitFunc`, defaulting to the output writer passed to `New`), and output-filtration config. `meshsync.New(...)` wires them together and derives the cluster ID via MeshKit's `kubernetes.Client.ClusterID`.
- `informer-store` snapshot requests in `ListenToRequests` (`meshsync/handlers.go`) run on a tracked session goroutine (`trackSession`), enforce at most one in-flight snapshot via non-blocking admission (`tryAcquireSnapshotSlot`, dropping overlapping requests instead of queueing unbounded goroutines), and check `stopSignal()` during store traversal and between published batches so large snapshots do not stall other broker requests or block shutdown. When `Broker` is non-nil, `ListenToRequests` retries listener-config loading (including missing or empty `RequestStream` subscribe subjects) and request-subject subscription with bounded jittered exponential backoff until subscribed or stopped, logging repeated identical errors at debug level after the first error log so transient failures recover without flooding logs on permanent errors.
- `GetDynamicInformer` builds a `dynamicinformer.DynamicSharedInformerFactory`. Resource filtering happens in the watch-list config (`internal/config/crd_config.go` decides which informers get registered); the factory's list-options hook (`GetListOptionsFunc`) is a deliberate no-op.

## Discovery Abstraction (`internal/discovery`)

- `discovery.Discoverer` is the seam between a platform's discovery and the output plumbing: `Platform()`, `ScopeID(ctx)`, `Discover(ctx, emit)`, `Watch(ctx, stopCh, emit)`, `Shutdown()`. Kubernetes is the only implementation today; Docker and public clouds are planned as further implementations (see [FD6](../design/fd6-non-kubernetes-discovery.md)).
- `discovery.EmitFunc` receives every discovered resource as a `model.DiscoveredResource` envelope (`pkg/model/discovered_resource.go`): platform-agnostic fields (`platform`, `scopeId`, `kind`, `name`, ...) plus, for Kubernetes, the full `KubernetesResource` in `DiscoveredResource.Kubernetes`. The envelope is a hand-written mirror of the planned schemas `discovered_resource` construct (`discoveredresources.meshery.io/v1beta3`).
- `discovery.WriterEmitFunc` adapts an `output.Writer`: it passes `DiscoveredResource.Kubernetes` to the writer unchanged, so broker messages and snapshot files keep the `KubernetesResource` wire shape. Widening `output.Writer` to `model.DiscoveredResource` changes that wire shape and must be coordinated with Meshery Server.
- `scopeId` generalizes `cluster_id`. For Kubernetes both carry the same value (the `kube-system` namespace UID) for one migration window; do not drop either until consumers have migrated.
- `discovery.Registry` maps a platform name to a factory. `Run` creates one per call and `Build` constructs a fresh `Discoverer` each time - there is no package-level registry or shared Discoverer state. `pkg/lib/meshsync.Options.Platform` (`WithPlatform`, default `kubernetes`, validated against `AllowedPlatforms`) selects the platform; there is no CLI flag for it.
- `internal/discovery/kubernetes` wraps `meshsync.Handler` without changing it: `Watch` starts the CRD watch and the MeshSync CR watch (only when `determineUseCRDFlag` can read the `meshery/meshery-meshsync` CR at startup; if the CR is missing or that read fails, neither watch starts, and a CR created later takes effect only after a restart) and the broker request listeners (broker mode only), then runs `Handler.Run` until `Watch`'s `stopCh` or `channels.Stop` closes, whichever comes first. `Discover` returns `ErrDiscoverNotSupported` because informers list everything before watching, and `Shutdown` is a no-op because `Handler.Run` tears the informers down itself on that stop signal.
- Stop signal: `Watch` registers its `stopCh` with `Handler.SetStopChannel`, and every Handler loop (`Run`, `WatchCRDs`, `WatchMeshsyncCR`, `ListenToRequests`, exec and log-stream sessions) selects on `Handler.stopSignal()` rather than reading `channels.Stop` directly. When `stopCh` is `channels.Stop` itself (today's only caller) or nil, `stopSignal()` is that channel and no goroutine starts. Otherwise it is a channel closed once when either input closes. The Handler never closes `channels.Stop`; its owner (`pkg/lib/meshsync.Run`) closes it exactly once, so there is no double-close path.

## Discovery Pipeline (`internal/pipeline`)

- `pipeline.New(...)` constructs **fresh stages on every call** with per-instance execution state (no shared package-level pipeline registry or stages) - it runs once at startup and again on every resync, so stages/steps never retain a shut-down informer factory or a closed stop channel from a prior run.
- Three stages, run in order: **global-resource discovery**, **local-resource discovery** (both register one informer step per configured resource kind, skipping any kind excluded by `outputFiltration.ResourceSet`), then **StartInformers** (starts every registered informer against the given stop channel, then waits for their caches to sync, two minutes at most).
- `internal/pipeline/step.go` defines the per-resource-kind informer registration step; `internal/pipeline/handlers.go` defines the Add/Update/Delete event callbacks. `UpdateFunc` compares `oldObj.GetResourceVersion()` and `obj.GetResourceVersion()` to suppress no-op informer resyncs, and `publishItem` checks `config.Events` (`ADDED`, `MODIFIED`, `DELETED`) and namespace filtration before converting an informer object into a `model.KubernetesResource`, wrapping it in a `model.DiscoveredResource`, and handing it to the injected `discovery.EmitFunc`.

## One-shot Snapshot Mode (`-exitAfterSync`)

File mode only. `Run` returns once every resource type is loaded and written, or after `-syncTimeout` (default `2m`) at the latest. Without the flag discovery is continuous and none of the code below runs.

| Result | Exit code |
| --- | --- |
| Everything loaded and written | 0 |
| Startup or connection error | 1 |
| Invalid flags | 2 |
| Something did not load, or a write failed | 3, naming the resources |

- **Public surface** (`pkg/lib/meshsync`): `WithExitAfterSync(syncTimeout)` and `*IncompleteSyncError` (`Missing`, `WriteFailed`). It also matches `context.DeadlineExceeded` after a timeout and `context.Canceled` after an interruption. `Run` rejects the same invalid combinations as the CLI.
- **Result path:** `Run` creates one `pipeline.Snapshot` per call and hands it to the `Handler` through `k8sdiscovery.Options`. The pipeline reports to it, `Handler.Run` returns when `Snapshot.Done()` closes, and `Run` reads `Snapshot.Result()`. In continuous mode the `Snapshot` is nil and its methods do nothing.
- **Deadline:** `Snapshot.Begin` starts one deadline, shared by the availability check, the waits and the Tier-3 pipelines. Creating the clients and reading the MeshSync CR happen before it.
- **Written, not only synced:** the wait is on the `HasSynced` of each registration `AddEventHandler` returns, which is true only after the handler has returned for every initial object. File mode sets `DisableQueue`, so the handler writes to the file synchronously. Failed writes are recorded by resource.
- **Skipped or missing:** `Snapshot.Admit` asks the API server which resources each group version serves and registers informers only for those. A built-in default that is not served is skipped. A requested one (`-outputResources`) is missing, and so is a requested name that matches no configured resource. A failed lookup is always missing. If a name matches several entries, one that is served is enough. If no lookup reaches the API server, `Run` returns a connection error.
- **No restarts:** the CRD and MeshSync CR watches are not started, because they can restart discovery halfway through. With a MeshSync CR in the cluster, a one-shot snapshot therefore covers the watch-list but not the other installed CRDs that continuous mode adds.
- **Limits:** a resource MeshSync may not list is retried until `-syncTimeout`. The output file is opened in append mode, as always in file mode, so use a new file for each snapshot. A resource with no objects counts as loaded, so the file can be empty with exit code 0.

## Config (`internal/config`)

- `config.go` / `default_config.go` / `crd_config.go` define the discoverable resource set (global vs. local/namespaced), whitelist/blacklist, and pluralization (`pluralise.go`) needed to map a Kind to its API resource.
- The watch-list blacklist also applies to CRDs found at runtime: `Run` copies it into `meshsync.Handler.BlackList`, and the CRD watch (`updatePipelineConfig`) never registers a blacklisted CRD. The whitelist does not restrict CRD discovery.
- The watch-list is hot-reloaded. `WatchMeshsyncCR` (`meshsync/watchlist.go`) watches the `meshery/meshery-meshsync` CR and parses each ADDED/MODIFIED object with `config.ParseMeshsyncCR`, the same parser startup uses. Only a change to the whitelist, blacklist, or discovery `tier-config` (`config.SameWatchList`, which compares entries order-insensitively and trims resource/blacklist/infra names) rewrites `ResourcesKey` and sends a `ReSync`; status-only updates, entry reorderings, and the ADDED replay on every reconnect do nothing. A reload rebuilds `ResourcesKey` the way a fresh start would: the pipelines the new watch-list selects, plus every CRD the CRD watch has seen (`Handler.knownCRDs`, blacklisted ones included) that the new blacklist does not name. An invalid watch-list or a deleted CR keeps the current config.
- An absent `spec`, an absent or `null` `spec.watch-list`, or a `watch-list` whose `whitelist` and `blacklist` data are both blank falls back to `GetMeshsyncCRDConfigsLocal()`. A reload applies the same fallback, because `WatchMeshsyncCR` parses with `config.ParseMeshsyncCR`. A non-map `spec`, malformed JSON, both lists set, and an explicit empty `[]` list return an `ErrInitConfig`-coded error.
- An optional `tier-config` JSON key in `spec.watch-list.data` is parsed into `MeshsyncConfig.Discovery` (`*DiscoveryConfig`). When `tier-config` is absent or blank, `Discovery` stays `nil` (legacy whitelist/blacklist behavior). When present, an omitted `mode` defaults to `tiered`; supported modes are `whitelist-blacklist` (always disables Tier-3 even if `enabledInfra` is set) and `tiered`. Unknown fields, trailing JSON data, blank entries, and duplicate entries (after whitespace trimming) in `enabledInfra`/`disabledInfra` are rejected; infra names are trimmed during parsing. A malformed `tier-config` logs `ErrInvalidTierConfig` (`1029`) loudly (falling back to Go's standard `log` package if MeshKit logger creation fails) and is intentionally non-fatal: `Discovery` stays `nil` so legacy whitelist/blacklist discovery continues unaffected. Default `config.Pipelines` entries are tagged `Tier1` when unspecified. These changes cover config parsing and types only; runtime Tier-3 infrastructure detection and conditional pipeline lifecycle wiring are deferred to follow-up PRs tracked under `#717`.
- `config.Pipelines` is the default pipeline template every watch-list is filtered from; it is never overwritten at runtime, so a later, wider whitelist still finds every kind.
- The CRD watch and the MeshSync CR watch both read-modify-write `ResourcesKey`, `Handler.BlackList` and `Handler.knownCRDs`, so each does so under `Handler.configMu`. The `ReSync` send happens after the lock is released: `ReSyncChannel` has capacity `1` (`NewReSyncChannel`) and `ReSyncInformerWithStop` coalesces duplicate triggers non-blockingly while honoring `StopChannel`, so producers (`WatchCRDs`, `WatchMeshsyncCR`, `ListenToRequests`) never stall or drop triggers during `restartDiscovery`.
- Both `watchCRDsIteration` and `watchMeshsyncCRIteration` derive their watch context from `Handler.stopContext()`, ensuring active Kubernetes watch requests abort immediately when `StopChannel` closes.
- `OutputFiltrationContainer` / `OutputResourceSet` (referenced from `meshsync.Handler`) carry the `-outputNamespaces` / `-outputResources` CLI restrictions through to the pipeline and output writer.

## Infrastructure Detection (`internal/infra`)

- `signatures.go` defines `InfraSignature` (camelCase JSON/YAML tags) and `DefaultSignatures()`, which returns a fresh copy of the four MVP seed signatures (`istio`, `linkerd`, `prometheus-operator`, `grafana-operator`).
- `detector.go` implements `Detect(stores map[string]cache.Store, signatures []InfraSignature) []DetectedInfra` as a pure, read-only lookup over already-synced informer stores (no Kubernetes API calls). A signature matches when any `IndicatorCRDs` GVR is derived from an installed `CustomResourceDefinition` (served versions) in `CRDDefinitionsStoreKey` (`customresourcedefinitions.v1.apiextensions.k8s.io`) even when zero custom-resource instances exist, when a matching instance store is non-empty, or when any Namespace in `namespaces.v1.` matches all `IndicatorLabels` (with comma-ok `*unstructured.Unstructured` checks). Results and `MatchedCRDs` are sorted deterministically.
- No `error.go` is added yet because `Detect` has no error paths.

## Conditional Tier-3 Pipelines (`meshsync/tier3.go`)

- `Handler` tracks active Tier-3 pipelines in `tier3Managers map[string]*tier3Pipeline` (guarded by `tier3Mu`, waited on via `tier3Wg`). Each `tier3Pipeline` owns a `stopCh` closed once via `sync.Once`.
- After `startDiscovery` updates `h.stores`, it reads `loadDiscoveryConfig()` (from `Handler.watchList.Discovery` under `configMu`, falling back to `config.DiscoveryKey`). When `DiscoveryConfig` is absent or not in `tiered` mode, any running Tier-3 pipelines are shut down and the legacy whitelist/blacklist path runs unchanged (no-op by default).
- When `DiscoveryConfig` is active in `tiered` mode, `runInfraDetectionAndTier3` calls `infra.Detect` over the synced stores, keeps only detected + enabled + non-delegated infrastructure whose `scopedTier3Configs` is non-empty (preferring explicit entries under `pipelineConfigs[d.Tier3ResourceKey]` and otherwise deriving default Tier-3 entries from `d.MatchedCRDs`, mapped under `config.LocalResourceKey` so `pipeline.New` registers the informers), stops/removes pipelines for infrastructure that disappeared or was disabled, restarts a running manager when its normalized (sorted, deduplicated) scoped `PipelineConfig` entries change (including `PublishTo`, `Events`, or `Tier`), and starts new scoped pipelines via `pipeline.New` on their own `stopCh`. Existing running managers with equivalent scoped entries are left untouched.
- Both `Handler.Run` (in its defer chain) and `Handler.restartDiscovery` call `ShutdownTier3Pipelines()` after `h.discoveryWg.Wait()` and before shutting down or replacing the shared informer factory, ensuring all Tier-3 goroutines exit cleanly and no stale `tier3Managers` remain across factory replacement. If `updateInformer()` fails during `restartDiscovery`, MeshSync logs the error, drains the output queue, and skips starting a new pipeline rather than binding to the stopped informer factory (a subsequent resync retries).
- Adapter-delegated Tier-3 (`DelegateToAdapter: true`): `runInfraDetectionAndTier3` reconciles `tier3Delegated` under `tier3Mu` and publishes `broker.Message{ObjectType: broker.InfraDetected, EventType: ..., Object: *broker.DetectedInfraPayload}` to `config.DefaultInfraDetectedSubject` (`meshery.meshsync.infra-detected`) only on state transitions (`broker.Add` on detection, `broker.Update` when matched indicators change, `broker.Delete` on undetect/disable/mode switch), avoiding duplicate NATS publishes on steady-state resyncs. `ShutdownTier3Pipelines()` preserves `tier3Delegated` across informer-factory restarts, while `Publish` failures roll back the pending transition so the next resync retries. Publishing is fire-and-forget (non-fatal if `Broker` is nil or `Publish` fails). Note: `DefaultSignatures()` currently leaves `DelegateToAdapter` false, so production activation awaits a signature or configuration enabling delegation.
- Out of scope (tracked separately): per-kind `Depth` / `PartialObjectMetadata` informers (`#681`), and typed `TierConfig` CRD schemas (`meshery/schemas` + `meshery/meshery-operator`).

## Output (`internal/output`)

- `output.Writer` is the single interface consumed by the pipeline: `Write(obj model.KubernetesResource, evtype broker.EventType, config config.PipelineConfig) error`.
- Implementations:
  - `broker.go` (`BrokerWriter`): publishes a `broker.Message` (`ObjectType: broker.MeshSync`, `EventType`, and the full `model.KubernetesResource` as `Object`) to the MeshKit `broker.Handler` (i.e. NATS) on `config.PublishTo` (default `meshery.meshsync.core`).
  - `file.go` (`FileWriter`): writes a cluster snapshot via `internal/file`.
  - `composite.go` (`CompositeWriter`): fans out writes to multiple `output.Writer` instances (used in `file` output mode to write both the deduplicated snapshot YAML and, when `OutputExtendedFile` is enabled, the `-extended` all-events file; `broker` and `file` output modes in `pkg/lib/meshsync.Run` are mutually exclusive).
- Deduplication and write-path plumbing:
  - `content_deduplicator.go` (`ContentDeduplicatorWriter`): opt-in streaming wrapper on the `broker` output path enabled via `MESHSYNC_BROKER_CONTENT_DEDUP` (`config.EnvBrokerContentDedup`, off by default). It hashes the JSON-serialized `KubernetesResource` per `(metadata.uid, PublishTo)` key, serializes concurrent writes per key across `inFlight` operations so deletes and updates cannot reorder or resurrect stale hashes, skips byte-identical `ADDED`/`MODIFIED` payloads, always forwards `DELETED`, LRU-bounds entries when deletes are filtered, and persists across informer resyncs (with `Reset()` available to clear cached hashes).
  - `inmemory_deduplicator_streaming.go` (`InMemoryDeduplicatorStreamingWriter`): the active UID-keyed deduplicator on the `file` output path (constructed by `pkg/lib/meshsync.Run` in `file` mode, not used on the broker path). It writes each UID once upon first sight and drops subsequent writes for that UID so the snapshot file holds one manifest per resource.
  - `inmemory_deduplicator.go` (`InMemoryDeduplicatorWriter`): an available, currently unused UID-keyed deduplicator with no production caller in `Run` (referenced only by its unit tests); it buffers the latest entry per UID in memory and writes on `Flush`.
  - `processor.go` (`Processor`): shared `output.Writer` delegate wired into `meshsync.New`.
  - `queue.go` / `metrics.go` (`QueuingWriter`, implementing `Writer` and `ShutdownableWriter`): `client-go` `TypedRateLimitingInterface` workqueue wrapper wired per discovery run by `meshsync.Handler` in broker mode (shared across primary and Tier-3 pipelines, drained synchronously via `Shutdown(true)` after `informer.Shutdown()` on resync and exit; bypassed via `DisableQueue` in `--output file` snapshot mode so snapshots and `-extended` logs remain lossless). Provides per-key `Add`/`Update` coalescing, `QueueSize`-bounded `Add`/`Update` admission, never-drop `Delete` retention (unbounded during sustained outages rather than dropping deletes), rate-limited retries, and timeout-bounded `Shutdown(drain)`. Because `GetDynamicInformer` uses `resyncPeriod = 0` and `UpdateFunc` suppresses equal `resourceVersion`, periodic informer resync does not recover dropped `Add`/`Update` events; explicit `ReSync` (`Handler.restartDiscovery` rebuilding a fresh `DynamicSharedInformerFactory`) re-fires `AddFunc` for every object in the cluster.

## Model (`pkg/model`)

- `model.KubernetesResource` (plus `KubernetesResourceObjectMeta`, `KubernetesResourceSpec`, `KubernetesResourceStatus`, `KubernetesKeyValue`) is MeshSync's canonical wire/DB shape - a local Go/GORM struct, not generated from `github.com/meshery/schemas`. See [naming conventions](naming-conventions.md) for the casing implications.
- `model_converter.go` / `preprocessor.go` convert a raw `unstructured.Unstructured` informer object into this model; `ParseList` invokes `SetID` (with deterministic UUIDv5 `UniqueID` values for labels and annotations) so `KubernetesResource.ID` and `DiscoveredResource.ID` are populated on the wire without breaking content-hash deduplication. `exec.go` / `log.go` / `process.go` handle exec-stream and log-stream requests routed in over the broker (see `meshsync/exec.go`, `meshsync/logstream.go`).

## Channels (`internal/channels`)

- `channel.go` / `generic.go` / `system.go` / `broker.go` define small typed channels (`StopChannel`, 1-buffered coalescing `ReSyncChannel`, broker request/error channels) used for coordination between the handler and the pipeline - not a general pub/sub system. Every `Stop()` implementation is idempotent and non-blocking via `select` (never blocking-receive).

## Interactive Sessions (exec / log stream)

- Meshery Server routes interactive `kubectl exec` and pod-log requests to MeshSync over the broker; `meshsync/exec.go` (`processExecRequest`) and `meshsync/logstream.go` (`processLogRequest`) start one long-lived goroutine per request, keyed by a request id.
- These per-session channels live in a **`sync.Mutex`-guarded `sessions` map** on the Handler (`meshsync/sessions.go`), deliberately separate from `channelPool`, which holds only the fixed system channels (`Stop`/`OS`/`ReSync`) and is read-only after construction. Keeping them apart avoids the concurrent map read/write panic that occurred when session goroutines mutated the same map other goroutines ranged.
- Per-session stop signaling is close-broadcast: each session channel is a `channels.StopChannel`, and `Handler.stopSession(id)` closes it idempotently so every observer wakes, including one that starts after the stop. `streamLogs` and `streamSession` derive their Kubernetes stream context from `Handler.sessionContext(sessionCh)`, which cancels on either the per-session stop or handler shutdown, so a `Stop: true` request cancels an in-flight log `Stream(ctx)` or exec `StreamWithContext(ctx, ...)` call instead of waiting for global shutdown.
- Log and exec output share one read loop, `forwardChunks` (`meshsync/stream_chunks.go`): log streams read 2000 bytes at a time and exec output 1KB, and each chunk is published as a string (`LogObject.Data` / the exec `Object`). The loop publishes the bytes a `Read` returns before acting on its error, so a log's final bytes arriving together with `io.EOF` are not dropped. It also never splits a UTF-8 character across messages: a trailing incomplete-but-valid sequence (at most 3 bytes) is carried into the next message. Bytes that can never be valid UTF-8 pass through unchanged, and when the stream ends for any reason (EOF, read error, stop, shutdown) carried bytes are passed on as they are. Concatenating, in order, the strings `forwardChunks` passes to its publication callback therefore reproduces exactly the bytes the reader returned; this holds before the NATS broker's JSON encoding, which still renders invalid UTF-8 as U+FFFD, as before. It is not a delivery guarantee: a failed `Publish` is logged and not retried, and bytes not yet read when a session is stopped or MeshSync shuts down are never published. The message format is unchanged.
- An exec session subscribes to its own `input.<id>` subject (client keystrokes) via `SubscribeWithChannel` and pumps stdin into the `io.Pipe` from a dedicated tracked goroutine (`pumpExecInput`), keeping the session control loop (`Stop` request / global `Stop`) responsive even if the SPDY `stdin` pipe stalls. On teardown - stream EOF/error, input channel close, an explicit stop request, or the global `Stop` - `terminate()` runs once (guarded by a `sync.Once`), closes `done` and the stdin/stdout pipes to unblock active I/O, and calls `broker.Handler.Unsubscribe("input.<id>")`, which releases the subscription and the broker's delivery goroutine. Before MeshKit exposed `Unsubscribe` (v1.0.22), the subscription could not be torn down and each session parked a drain goroutine that never exited, leaking a goroutine and a subscription per session.

## Broker Connection and Health

- `pkg/lib/meshsync.createNatsBrokerHandler` first runs `connectivityTest` (HTTP ping of the broker monitoring endpoint, supporting both single URLs and comma-separated NATS seed lists, retried for up to 5 minutes until any seed responds `200 OK`), then connects with `natsBrokerOptions` (passing MeshSync's `logger.Handler`). `MaxReconnect` is `-1` (infinite, `ReconnectWait` 2s): a finite budget (previously 60, about 2 minutes) let the NATS client close the connection for good during a longer outage, leaving MeshSync running but publishing nothing. `RetryOnFailedConnect` stays `false` so a failing *initial* connect still makes `Run` return an error.
- Broker ownership and shutdown: when `Run` creates the NATS broker itself, it `defer`s `CloseConnection()` right after `createNatsBrokerHandler` succeeds, so the connection is released on every return path - after `stopCh.Stop()`, `discoverer.Shutdown()`, and `discoverer.Watch` returning on normal exit, and on early error returns such as `registry.Build` failing. `waitForShutdown` also selects on `watchDone`, so an early `discoverer.Watch` exit triggers shutdown immediately and `Run` propagates any `Watch` error. A caller-supplied `WithBrokerHandler` broker is never closed by `Run` - the caller owns its lifecycle.
- `pkg/lib/meshsync/health.go` binds the listener synchronously in `healthServer.start` before logging or serving and waits for the HTTP server goroutine to exit on `stop()`, serving `/healthz` (always 200: process is alive) and `/readyz`. `/readyz` is 503 until the broker handler exists (`markReady`), then follows `broker.Handler.IsConnected()`: 503 with `broker disconnected` while NATS is reconnecting, 200 once it is back. Liveness deliberately ignores broker state so an outage does not restart the pod and fight the reconnect loop. In file output mode `markReady` is never called, so `/readyz` stays 503.

## Deployment Topology

- Meshery Operator's `MeshSync` controller (`meshery/meshery-operator`, `pkg/meshsync/meshsync.go`) renders this binary as a `Deployment` and injects `BROKER_URL` pointing at the Broker's derived NATS endpoint. See that repo's architecture doc for the reconcile side.
- Meshery Server subscribes to the NATS subjects MeshSync publishes on and persists/serves the resulting resource state; the `pkg/model.KubernetesResource` shape is the de facto contract between the two.
- Coordinate CLI flag, config-schema, or model changes with both `meshery-operator` and `meshery` (server) - this repo does not own the full contract in isolation.

## Further Reading

- [design-spec: MeshSync infrastructure synchronization](../design-spec_meshsync-infrastructure-synchronization.md) - discovery concepts, tiered discovery, composite prints, user stories
- [design-spec: embedded MeshSync](../design-spec_embedded-meshsync.md) - proposal for running MeshSync in-process inside Meshery Server
