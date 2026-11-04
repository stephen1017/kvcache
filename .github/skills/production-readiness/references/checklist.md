# kvcache Production-Readiness Checklist

`[x]` means it's implemented in the repo, with the evidence in brackets. `[ ]` means it must be done or verified for each environment.

## Build and supply chain
- [x] Reproducible static binary: `CGO_ENABLED=0`, `-trimpath` (`Dockerfile`).
- [x] Minimal non-root runtime image: distroless `static:nonroot`, numeric `USER 65532` (`Dockerfile`).
- [x] Version embedded and exposed: `-X main.version`, `kvcache_build_info`, startup log.
- [x] CI gates: gofmt, vet, govulncheck, race tests, benchmarks, manifest validation, container smoke test (`.github/workflows/ci.yml`).
- [x] Dependency and base-image updates (`.github/dependabot.yml`).
- [ ] Image tag in each `deploy/kubernetes/overlays/*/kustomization.yaml` points to an image CI actually published (never `latest`).
- [ ] Production runs only tags that already ran in staging.
- [ ] Branch protection requires the CI jobs to pass before merge.
- [ ] Optional: sign images (cosign) and enforce signatures with an admission policy.

## Reliability
- [x] Graceful shutdown: readiness fails, drain delay, `Server.Shutdown` with timeout (`cmd/cache-server/server.go`).
- [x] `terminationGracePeriodSeconds` (30s) > drain delay (5s) + shutdown timeout (15s) (staging Deployment); production snapshot StatefulSet uses 60s.
- [ ] **Verify in cluster:** routing withdrawal, proxy termination and final
  snapshot work fit the grace period under realistic load. Drain delay is
  best-effort and final snapshot saving is outside the HTTP shutdown timeout.
- [x] Liveness (`/healthz`) and readiness (`/readyz`) probes on the admin port.
- [x] HTTP timeouts: read-header, read, write, idle; max header and body sizes.
- [x] Request-handler panics are recovered, logged and counted (`kvcache_http_panics_total`); 500 is sent only before a response starts. Completed writes are not rolled back; unrelated goroutine panics and fatal failures are outside this recovery.
- [x] Production StatefulSet rolling updates keep stable pod identity. Staging uses one Deployment replica with `minAvailable: 1`, blocking voluntary eviction of its sole healthy pod. Surge rollouts can still overlap two independent caches; PDBs do not constrain Deployment rolling updates.
- [x] Client contract documented (README "Contract for clients"): a miss is never an error. `pkg/client` returns misses as `(nil, false, nil)` with a 2s default timeout.
- [x] Warm restarts: each production StatefulSet ordinal has its own snapshot PVC and periodic checkpoint; restore is CRC-checked and the checkpoint is retained (`overlays/production/statefulset.yaml`).
- [ ] Every client team has confirmed it falls back to its source of truth on misses and errors.
- [ ] Confirm loss of changes since the last completed checkpoint and restoration of recently deleted/overwritten keys are acceptable. The interval defaults to five minutes, but save time and failures can extend the gap; snapshots are not durable storage.
- [ ] Load-test production's three-way sharding with `pkg/client`; staging's single-replica Deployment exercises cold-start and rollout fallback, not three-node sharding.
- [ ] Verify callers use the same individual pod URL set, handle owner outages with authoritative fallback, and agree on key schemas, TTLs and invalidation responsibilities.

## Capacity and performance
- [x] Memory bounded by `CACHE_MAX_BYTES`, plus a `GOMEMLIMIT` below the container limit.
- [x] Startup fails if `max-bytes` per shard can't hold the largest allowed entry.
- [x] CPU limit set; Go 1.25+ derives `GOMAXPROCS` from it.
- [x] Baseline benchmarks recorded in README.
- [ ] Size the memory limit and `CACHE_MAX_BYTES` from expected key count × (key + value + ~80 B).
- [ ] Load-test in the target cluster with production-like key and value sizes (see the `load-test` skill), and record p99 and throughput.
- [ ] Confirm the expected eviction rate is near zero at the planned size.

## Observability
- [x] Structured JSON logs (slog) with startup config, periodic `cache stats`, errors and panics.
- [x] Prometheus `/metrics`: cache counters, request counts by method and code, latency histogram, Go runtime.
- [x] ServiceMonitor plus `prometheus.io/*` pod annotations.
- [x] Alerts: down, 5xx rate, panics, p99 latency, memory near limit and evictions (`base/prometheusrule.yaml`); mesh denials (`components/istio/prometheusrule.yaml`).
- [x] Optional per-key-prefix metrics on each process: `-metrics-prefixes` allow-list, bounded labels (`kvcache_key_operations_total`), disabled by default. They do not identify applications or ServiceAccounts.
- [x] pprof on the admin port for live profiling.
- [ ] **Verify in cluster:** the target shows `UP` in Prometheus. `kvcache_build_info` returns the deployed version.
- [ ] **Verify in cluster:** the PrometheusRule is loaded (Prometheus UI → Alerts), and alerts route to the owning team.
- [ ] Dashboard with request rate, error ratio, p50/p99, hit ratio, entries and bytes, evictions, memory against `GOMEMLIMIT`.
- [ ] Log shipping from stdout to the central log store is configured for the namespace.

## Security
- [x] Pod Security `restricted` enforced on the namespace.
- [x] Non-root, read-only root filesystem, all capabilities dropped, no privilege escalation, `RuntimeDefault` seccomp.
- [x] No service account token mounted.
- [x] NetworkPolicy: API only from namespaces labelled `kvcache-client=true`; admin port (metrics, pprof) only from the monitoring namespace.
- [x] Istio component in both overlays: sidecar injection, `STRICT` mTLS on the API port, `kvcache-clients` AuthorizationPolicy per overlay (fails closed), proxy drain covering app shutdown, `KvcacheMeshDenied` alert.
- [x] No app-level auth by design; the istio component is required in every overlay.
- [x] Normal request logging does not log cached values. Access logging includes
  paths; existing panic and 5xx logs include paths even when access logging is
  disabled, and panic payloads are logged.
- [ ] Review logging suitability for sensitive keys and ensure future panic
  payloads do not contain cached values.
- [x] Request size limits on keys and values; `Cache-TTL` capped by `-max-ttl`.
- [ ] **Verify in cluster:** every client namespace carries `kvcache-client=true`, and no others do.
- [ ] Each overlay's `clients-patch.yaml` lists the real client service accounts (not the examples), read-only where possible.
- [ ] **Verify in cluster:** kvcache and every client pod have a sidecar (`kubectl get pod -o jsonpath='{.spec.containers[*].name}'` shows `istio-proxy`), and `istioctl x authz check <kvcache-pod>` shows both policies.
- [ ] Prometheus can still scrape port 9090 (`up{job="kvcache-metrics"} == 1`) with the `PERMISSIVE` port setting.
- [ ] Confirm no sensitive data (PII, secrets) is cached, or that storing it in memory without encryption is acceptable. With warm restarts it is also written to the snapshot volume.

## Deployment (Argo CD)
- [x] One Application per environment with automated sync, prune, self-heal and retry (`deploy/argocd/staging.yaml`, `deploy/argocd/production.yaml`).
- [x] Kustomize base plus staging and production overlays; each environment gets its own namespace.
- [x] Each environment lives in its own namespace (`kvcache-staging`, `kvcache`).
- [ ] `repoURL`, `targetRevision` and `project` match your Argo CD setup.
- [ ] The ServiceMonitor and PrometheusRule `release` label matches your Prometheus selectors.
- [ ] The NetworkPolicy monitoring namespace matches where Prometheus runs.
- [ ] Rollback plan: revert the `newTag` commit, and Argo CD syncs the previous image.

## Operations
- [x] Troubleshooting runbook (`troubleshoot-kvcache` skill).
- [x] Release procedure (`release-deploy` skill).
- [ ] An owning team and on-call rotation are named for the alerts.
- [ ] SLOs agreed (e.g. 99.9% non-5xx, p99 < 10 ms server-side) and alert thresholds tuned to them.
