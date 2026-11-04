---
name: troubleshoot-kvcache
description: 'Runbook for diagnosing kvcache in Kubernetes. Use when a kvcache alert fires (KvcacheDown, KvcacheHighErrorRate, KvcachePanics, KvcacheSlowRequests, KvcacheMemoryNearLimit, KvcacheHighEvictionRate, KvcacheMeshDenied), for unexpected 403s, 404s or misses, Istio connection resets, OOMKilled or restarting pods, snapshot restore problems, high latency, or memory growth.'
argument-hint: 'Symptom or alert name'
---

# Troubleshoot kvcache

## Access
```sh
NS=kvcache   # production; kvcache-staging for staging (the alert's namespace label)
kubectl -n $NS get pods,events --sort-by=.lastTimestamp
kubectl -n $NS logs -l app.kubernetes.io/name=kvcache --all-containers=true --prefix --since=30m
kubectl -n $NS port-forward svc/kvcache-metrics 9090:9090
curl -s localhost:9090/metrics      # Prometheus metrics
curl -s localhost:9090/debug/vars   # JSON: cache, http, config, build, memstats
```
The logs are JSON. Filter by `msg`: `cache server started`, `cache stats`, `request` (5xx at ERROR), `panic serving request`, `server failed`, `snapshot saved`, `snapshot restored`, `snapshot restore failed; starting empty`.

## By symptom

### KvcacheDown, or the pod is restarting
1. Run `kubectl -n $NS describe pod <pod>` and look at the last state:
   - **OOMKilled**: go to "Memory".
   - **Liveness failures**: the process is wedged. Before it restarts, grab `curl localhost:9090/debug/pprof/goroutine?debug=2`.
   - **ImagePullBackOff**: the `newTag` in `kustomization.yaml` was never published.
   - **CrashLoopBackOff**: the logs show a config validation error, e.g. `max-bytes per shard ... is smaller than the largest allowed entry`.
2. If the pod is healthy but the target is down in Prometheus, check the ServiceMonitor `release` label and the NetworkPolicy monitoring namespace.

### Unexpected 404s or a low hit ratio
- The TTL elapsed: check `/debug/vars` → `config.ttl` (nanoseconds), and account
  for per-write overrides. Reads do not renew TTL.
- The pod restarted or rolled out: check pod age. Without snapshots it starts
  empty. With snapshots, look for `snapshot restored` and its `entries`, or
  open/restore failure logs and `kvcache_snapshot_restored_entries`. An abrupt
  crash restores the last completed checkpoint if usable, not necessarily an
  empty cache. Missing checkpoints and entries expired during downtime can
  explain zero restored entries.
- A client deleted it: `kvcache_cache_deletes_total` or, with `-metrics-prefixes`, `kvcache_key_operations_total{op="delete"}`.
- The writer set a short `Cache-TTL`: per-write TTLs override `CACHE_TTL`.
- Evictions: if `kvcache_cache_evicted_total` is rising, the cache is undersized. Raise `CACHE_MAX_BYTES` and the memory limit.
- Requests routed to the wrong pod: data isn't shared between pods. In
  production, all clients must use the same stable StatefulSet pod URL set
  through `pkg/client`, not the headless Service name as one endpoint.
  Ownership is not enforced by the server. Staging normally has one replica;
  surge rollouts or increasing replicas can expose independent caches behind
  its ClusterIP Service.
- Key mismatch: keys are URL-decoded paths and aren't cleaned. `/a//b` is not `/a/b`, and `%2F` decodes to `/`.

### KvcacheHighErrorRate or KvcachePanics
- Search the logs for `panic serving request`; the stack trace shows the failing line.
- Recovery returns 500 only before a response starts; a panic after headers
  were sent may retain the original status. Check the panic counter as well as
  5xx rates. Recovery does not undo writes or catch unrelated goroutine panics
  or OOM kills.
- 4xx errors aren't faults: 400 means a bad key, invalid UTF-8 or a bad `Cache-TTL`, and 413 means the value is over `-max-value-bytes`. Check the per-code split in `kvcache_http_requests_total`.

### KvcacheMeshDenied, or clients get 403 "RBAC: access denied"
The Istio sidecar rejected the call before it reached kvcache, so kvcache's own logs and metrics show nothing.
- Find the caller: `istio_requests_total{destination_workload="kvcache",response_code="403"}` by `source_workload` and `source_workload_namespace`.
- Its principal (`cluster.local/ns/<ns>/sa/<sa>`) must be in the overlay's `clients-patch.yaml`; the method must be allowed if the rule restricts methods.
- Check the effective policy: `istioctl x authz check <kvcache-pod> -n $NS`.
- Connection resets instead of 403: the caller has no sidecar, and `STRICT` mTLS refuses plaintext. Inject it (`istio-injection=enabled` on its namespace) and restart it.
- Unknown callers: tighten the NetworkPolicy; only namespaces labelled `kvcache-client=true` should reach the API.

### KvcacheSlowRequests
1. Look at CPU throttling: `container_cpu_cfs_throttled_periods_total` for the pod. If it's high, raise the CPU limit; GOMAXPROCS follows it.
2. Look at GC: `rate(go_gc_cycles_total[5m])`. If it's high and memory is near `GOMEMLIMIT`, see "Memory".
3. Profile: `go tool pprof http://localhost:9090/debug/pprof/profile?seconds=30`. For lock contention, use `/debug/pprof/mutex`, which needs the mutex profile rate enabled. Otherwise check `top` in the CPU profile for `sync.(*RWMutex)`.
4. The histogram only measures server-side time. If clients see much higher latency than `kvcache_http_request_duration_seconds`, look at the network or the client.

### Memory (KvcacheMemoryNearLimit or OOMKilled)
- Compare `kvcache_cache_bytes` with `go_memory_total_bytes - go_memory_released_bytes`. The gap is per-entry overhead, about 80 B × `kvcache_cache_entries`, plus GC headroom.
- Many small entries make the overhead dominate. Lower `CACHE_MAX_BYTES`, or set `CACHE_MAX_ENTRIES`.
- Keep `GOMEMLIMIT` at about 90% of the container limit, and `CACHE_MAX_BYTES` at 50–60% of it.
- Heap profile: `go tool pprof http://localhost:9090/debug/pprof/heap`.

### Snapshot problems (warm restarts)
- `snapshot save failed`: usually the volume is full or unavailable. Check PVC usage and that `terminationGracePeriodSeconds` covers drain + shutdown + final save. Periodic saves reduce, but do not eliminate, crash loss.
- `snapshot restore failed; starting empty`: the file was corrupt or from an
  incompatible version. The pod starts empty, but investigate unexpected data
  corruption. `snapshot open failed; starting empty` indicates an access or
  storage problem. `no snapshot to restore` is normal on first startup.
- After an abrupt kill, restored data is from the last successful checkpoint (`CACHE_SNAPSHOT_INTERVAL`, default 5m). Writes since then can be missing and recently deleted/overwritten values can reappear.
- Failed saves can make the recovery gap longer than five minutes. Restored
  entries retain their original expiry; snapshots do not reset TTL.
- Pod stuck in startup: a large restore keeps the admin port closed. The startup probe allows 120s; raise `failureThreshold` for very large caches.

## Changing config
Shared resources live in `deploy/kubernetes/base/`; runtime settings are in each
workload manifest under `deploy/kubernetes/overlays/<env>/`. Change them through
Git (a PR), not `kubectl edit`; Argo CD self-heal reverts manual edits.
Production restarts attempt to restore that ordinal's snapshot; staging's
single Deployment replica starts empty. Staging retains `minAvailable: 1`,
which blocks voluntary eviction of its sole healthy pod during node drains.
