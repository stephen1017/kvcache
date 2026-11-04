# kvcache

An in-memory key/value cache with an HTTP interface. Every entry lives for
30 minutes (configurable) after it was last written. Only the Go standard
library is used.

```
POST /<key>   body = UTF-8 value   -> 204 No Content
GET  /<key>                        -> 200 + value, or 404 Not Found
```

## Contents

- [Quick start](#quick-start)
- [Build and run](#build-and-run)
- [Use](#use)
- [Configuration](#configuration)
- [Observability](#observability)
- [Security](#security)
- [Project structure](#project-structure)
- [Design](#design)
- [Performance](#performance)
- [Running in Kubernetes](#running-in-kubernetes)
- [Testing](#testing)
- [Contributing](#contributing)
- [Possible next steps](#possible-next-steps)

## Quick start

```sh
go run ./cmd/cache-server &                                   # API :8080, admin 127.0.0.1:9090
curl -X POST --data-binary 'hello' http://localhost:8080/k    # 204
curl http://localhost:8080/k                                  # hello
curl http://localhost:9090/metrics                            # Prometheus metrics
```

## Build and run

You need Go 1.25 or later.

```sh
go build -o bin/ ./cmd/...          # builds bin/cache-server and bin/loadgen
./bin/cache-server                  # API on :8080, admin on 127.0.0.1:9090
```

With Docker:

```sh
docker build -t kvcache .
docker run --rm -p 8080:8080 -p 9090:9090 kvcache
```

## Use

```sh
curl -X POST --data-binary 'hello world' http://localhost:8080/greeting   # 204
curl -i http://localhost:8080/greeting                                     # 200 hello world
curl -i http://localhost:8080/unknown                                      # 404
curl -X POST -H 'Cache-TTL: 5m' --data-binary 'x' http://localhost:8080/k  # 204, expires in 5 minutes
curl -X DELETE http://localhost:8080/greeting                              # 204, or 404 if absent
```

The key is the URL-decoded path without the leading slash, so `/a/b%20c`
stores key `a/b c`. Paths are not cleaned: `/a//b` and `/a/b` are
different keys.

`Cache-TTL` overrides the default TTL for one write. It accepts a Go
duration (`90s`, `5m`) or whole seconds (`90`), up to `-max-ttl`.

The service does not authenticate callers itself. In Kubernetes, the Istio
mesh does: only listed service accounts reach it, over mTLS. See
[Security](#security).

| Situation                        | Status |
|----------------------------------|--------|
| Value stored, or key deleted     | 204    |
| Value found (`GET`/`HEAD`)       | 200    |
| Key missing or expired           | 404    |
| Empty key, key too long, body is not valid UTF-8, bad `Cache-TTL` | 400 |
| Caller not allowed by the mesh (from the Istio sidecar, not the app) | 403 |
| Body larger than `-max-value-bytes` | 413 |
| Any other method                 | 405 (with `Allow` header) |

### Contract for clients

kvcache is a cache, not a database. Clients must:

- Treat a 404 as normal and fall back to their source of truth. With
  [warm restarts](#warm-restarts), a crash can still lose changes since the
  last checkpoint, and a recently deleted or overwritten key may return from
  that checkpoint.
- Set a short timeout (the Go client defaults to 2s) and treat errors like
  misses, so a cache outage slows callers down but doesn't break them.
- Never store data that cannot be rebuilt.

Go services can use [pkg/client](pkg/client/client.go), which provides HTTP
operations, a configurable timeout and sharding across the production pods.
Create one client at startup and reuse it across requests. Applications must
implement database fallback, request coalescing and invalidation themselves:

```go
endpoints := []string{
  "http://kvcache-0.kvcache.kvcache.svc:8080",
  "http://kvcache-1.kvcache.kvcache.svc:8080",
  "http://kvcache-2.kvcache.kvcache.svc:8080",
}
c, err := client.New(endpoints)
if err != nil { return err }
if v, ok, err := c.Get(ctx, "orders/42"); err == nil && ok { /* hit */ }
if err := c.Set(ctx, "orders/42", data, 10*time.Minute); err != nil {
  // Report the cache failure; do not fail an otherwise successful database read.
}
```

TTL `0` or a negative duration in the Go client uses the server default.
Every successful overwrite resets expiry using that write's TTL; it does not
retain a previous per-write TTL. Reads never extend expiry. Positive TTLs above
the configured maximum are rejected.

## Configuration

Set each option with a flag or an environment variable named
`CACHE_<FLAG>`, for example `CACHE_TTL=10m`. Flags take precedence.

| Flag                | Default          | Description |
|---------------------|------------------|-------------|
| `-addr`             | `:8080`          | Address of the public API |
| `-admin-addr`       | `127.0.0.1:9090` | Address of the admin endpoints. Leave empty to disable them |
| `-ttl`              | `30m`            | How long an entry lives after its last write |
| `-max-ttl`           | `24h`             | Largest TTL a client may request with `Cache-TTL`. `0` rejects the header |
| `-shards`           | `256`            | Number of lock shards, rounded up to a power of two |
| `-max-entries`      | `0` (unbounded)  | Approximate cap on the number of entries (see [Eviction](#eviction)) |
| `-max-bytes`        | `0` (unbounded)  | Approximate cap on the total size of keys and values. Startup fails if a shard's share is smaller than the largest allowed entry |
| `-cleanup-interval` | `1m`             | How often expired entries are purged |
| `-max-key-bytes`    | `1024`           | Maximum key length |
| `-max-value-bytes`  | `1048576`        | Maximum value size |
| `-snapshot-path`    | empty (off)      | File to checkpoint, restore and save at shutdown (see [Warm restarts](#warm-restarts)) |
| `-snapshot-interval`| `5m`              | Periodic checkpoint cadence. `0` disables periodic saves; startup and graceful-shutdown saves still occur |
| `-metrics-prefixes` | empty (off)      | Comma-separated key prefixes (text before the first `/`) counted separately in metrics, up to 50 |
| `-access-log`       | `false`          | Log every request. This costs throughput under heavy load |
| `-stats-interval`   | `1m`             | How often cache statistics are logged. `0` disables this |
| `-drain-delay`      | `5s`             | How long `/readyz` fails after SIGTERM before the server stops accepting connections |
| `-shutdown-timeout` | `15s`            | Grace period for in-flight requests on SIGINT/SIGTERM |
| `-pprof`            | `true`           | Serve `/debug/pprof` on the admin address |
| `-log-level`        | `INFO`           | `DEBUG`, `INFO`, `WARN` or `ERROR` |

The Go runtime also reads `GOMEMLIMIT`. Set it a little below the
container memory limit.

## Observability

Logs are JSON lines written to stdout through `log/slog`. The server always
logs startup, shutdown, server errors, recovered panics (with a stack trace)
and 5xx responses. Every `-stats-interval` it logs a `cache stats` line.
With `-access-log`, it also logs every request with its method, path,
status, size, duration, remote address and `X-Request-Id`.
Existing panic and 5xx request logs include paths even when access logging
is disabled. Panic payloads are logged, so they must not contain cached values.

The admin listener is separate from the API because every API path is a cache
key. It binds to localhost by default and serves:

- `GET /healthz`: liveness probe. Returns 200 while the process is running.
- `GET /readyz`: readiness probe. Returns 503 from the moment shutdown starts.
- `GET /metrics`: Prometheus text format. Includes:
  - `kvcache_cache_*`: entries, bytes, hits, misses, sets, deletes, expired,
    evicted.
  - `kvcache_http_requests_total{method,code}` and the
    `kvcache_http_request_duration_seconds` histogram.
  - `kvcache_http_panics_total` and
    `kvcache_build_info{version,goversion}`.
  - `kvcache_key_operations_total{prefix,op}` when `-metrics-prefixes` is
    set: hits, misses, successful sets and delete attempts per key prefix,
    with every other prefix counted as `other`. These group keys, not callers
    or service accounts, and are disabled by default.
  - `kvcache_snapshot_restored_entries`: entries loaded at startup.
  - Go runtime gauges: goroutines, memory, GC cycles, `GOMEMLIMIT`.
- `GET /debug/vars`: cache stats and HTTP counters as JSON through `expvar`,
  plus effective `config`, `build` and Go `memstats`. This is not an identical
  representation of `/metrics`: for example, the startup restore gauge and
  runtime/metrics samples are exported separately in Prometheus format.
  Config fields use names such as `ttl` and `snapshot_interval`; durations
  are encoded as nanoseconds.
- `/debug/pprof/`: CPU, heap, goroutine, mutex and other profiles (disable
  with `-pprof=false`). For example:
  `go tool pprof http://localhost:9090/debug/pprof/profile?seconds=30`.

Useful derived signals: hit ratio `hits / (hits + misses)`, memory per entry
`bytes / entries`, and eviction rate. If evictions are steady, the size
limits are too low for the workload.

Counters are per process and reset on restart. Use rates and aggregate by
namespace for environment-level dashboards. Shared alerts select
`job="kvcache-metrics"` and retain `namespace`, so production traffic cannot
mask staging problems. Histogram aggregation also retains `le`. The global
`absent(up{job="kvcache-metrics"})` check does not detect one environment's
missing targets while another environment still has targets.

## Security

kvcache has no authentication of its own; it relies on the Istio mesh. The
[istio component](deploy/kubernetes/components/istio) is part of both
overlays and must stay in every environment. Together with Kubernetes it
gives three layers of protection:

1. **Network.** The NetworkPolicy admits API traffic only from namespaces
   labelled `kvcache-client=true`, and the admin port only from the
   `monitoring` namespace.
2. **mTLS.** A `STRICT` PeerAuthentication encrypts all API traffic and
   rejects callers without a mesh identity, such as pods without a sidecar.
   The admin port is `PERMISSIVE` so Prometheus can scrape without mesh
   certificates.
3. **Per-caller authorization.** The `kvcache-clients` AuthorizationPolicy
   allows only the listed service accounts
   (`cluster.local/ns/<namespace>/sa/<service-account>`). Everything else
   gets a 403 from the sidecar before reaching the app. Each overlay lists
   its own clients in `clients-patch.yaml`. Add a
   `methods: ["GET", "HEAD"]` operation to make a caller read-only.

To onboard a client: add its principal to the overlay's `clients-patch.yaml`
and label its namespace `kvcache-client=true`. Denials show up in
`istio_requests_total{destination_workload="kvcache",response_code="403"}`
(alert `KvcacheMeshDenied`), not in kvcache's own metrics, because they
never reach the app.

The proxy is configured with `holdApplicationUntilProxyStarts` and a 25s
`terminationDrainDuration`, to start before application traffic and allow
proxy draining during termination. Verify shutdown sequencing in the target
cluster; this setting alone does not guarantee coverage of final snapshot work.

The admin port relies on the NetworkPolicy alone, and must never be exposed
through an Ingress. Outside Kubernetes (local runs, CI), anyone who can
reach the API port can read and write every key.

## Project structure

The layout follows the standard Go convention. Executables live in `cmd/`,
and packages that other modules must not import live in `internal/`.
Dependencies point one way: `cmd` → `httpapi` → `cache` (through the
`Store` interface).

```
.
├── cmd/
│   ├── cache-server/          # the service binary
│   │   ├── main.go            #   entry point
│   │   ├── config.go          #   flags, CACHE_* env vars, validation
│   │   ├── server.go          #   wiring, listeners, drain and graceful shutdown
│   │   ├── snapshot.go        #   periodic/shutdown checkpoint and startup restore
│   │   ├── admin.go           #   /healthz, /readyz, /metrics, /debug/vars, /debug/pprof
│   │   └── config_test.go
│   └── loadgen/
│       └── main.go            # HTTP load generator (80/20 mix, latency percentiles)
├── internal/
│   ├── cache/                 # the cache; no HTTP or logging dependencies
│   │   ├── cache.go           #   Options, Stats, New, Get, Set, SetWithTTL, Delete, Close
│   │   ├── shard.go           #   shard and entry types, eviction
│   │   ├── janitor.go         #   background purge of expired entries
│   │   ├── snapshot.go        #   Snapshot/Restore binary format with CRC
│   │   ├── *_test.go          #   unit tests (fake clock) and benchmarks
│   └── httpapi/               # HTTP layer over the Store interface
│       ├── handler.go         #   POST/GET/DELETE /<key>, Cache-TTL, limits
│       ├── middleware.go      #   timing, access log, panic recovery
│       ├── metrics.go         #   request and per-prefix counters, latency histogram, Prometheus output
│       └── *_test.go
├── pkg/
│   └── client/                # importable Go client: HTTP operations, TTL, rendezvous-hash sharding
├── Dockerfile                 # multi-stage, distroless, non-root image build
├── .dockerignore
├── deploy/                    # where and how it runs (GitOps source for Argo CD)
│   ├── argocd/
│   │   ├── staging.yaml       #   Application → overlays/staging
│   │   └── production.yaml    #   Application → overlays/production
│   └── kubernetes/
│       ├── base/              # shared namespace, account, policies and metrics resources
│       ├── components/
│       │   ├── istio/         # mesh: sidecar injection, STRICT mTLS, per-caller AuthorizationPolicy
│       └── overlays/
│           ├── staging/       # 1-pod Deployment, ClusterIP API Service, miss-fallback testing
│           └── production/    # 3-pod StatefulSet, headless API Service, per-pod snapshots
├── .github/
│   ├── workflows/ci.yml       # lint, test, scan, validate, build, publish
│   ├── dependabot.yml
│   └── skills/                # agent skills: readiness checklist, load test, release, runbook
├── AGENTS.md                  # guidance for coding agents
└── go.mod
```

The root `Dockerfile` builds the image; `deploy/` holds the environment
configuration Argo CD applies. A release updates the image tag in the target overlay.

## Design

See the [cache architecture and improvement proposal](DESIGN.md) for deployment
trade-offs, recovery semantics and the recommended path to improve hit rate
without weakening freshness guarantees.

### Cache (`internal/cache`)

- **Sharding.** Keys are hashed with `hash/maphash`, which uses a random seed
  per process, so clients cannot force collisions onto a single shard. Each
  hash maps to one of N shards, and each shard is a `map[string]entry`
  guarded by its own `sync.RWMutex`. Reads take the shared lock, which suits
  the 80/20 read/write mix. Writes only block operations on their own shard.
  Shards are padded so that neighbouring locks do not share a CPU cache line.
- **Expiry.** Each entry stores an absolute deadline (`now + TTL`), and every
  write resets it. Reads never return expired entries, even if they are
  still in memory. A background janitor scans the shards every
  `-cleanup-interval` under a read lock to find expired keys, then takes the
  write lock only to delete them. This keeps readers from being blocked by a
  full scan.
- <a id="eviction"></a>**Eviction.** By default, the TTL is the only bound on
  memory. If you set `MaxEntries` or `MaxBytes`, each shard gets an equal
  share of the limit. When a write would exceed a shard's share, it samples 5
  entries and removes the one closest to expiry, reusing already-expired
  entries first. When writes use the default TTL, this
  approximates evicting the least recently written entry; with per-write
  `Cache-TTL` values it favors the earliest expiry within the sample. It
  needs no read-popularity bookkeeping. Unlike LRU, it does not protect
  frequently read entries. Picking a victim has bounded sampling cost; a
  large insertion may require multiple evictions.
- **Zero allocations** on `Get`/`Set` in the cache itself. Values are stored
  as the `[]byte` read from the request and returned without copying.
  Callers must treat them as immutable.
- **Counters** (hits, misses and so on) are atomics stored per shard rather
  than globally. This keeps metrics from becoming a contention point.
- **Reuse.** The cache has no HTTP dependencies. TTL, shard count, size
  bound, cleanup cadence and the clock are all set through `cache.Options`.
  The HTTP layer depends only on a small `Store` interface, so you can swap
  in a different backend, such as one with LRU, a byte budget or
  persistence, without touching the handler.

### HTTP (`internal/httpapi`)

- A plain `http.Handler` instead of `http.ServeMux`, because the mux cleans
  and redirects paths, which would alter keys.
- Bodies are limited with `http.MaxBytesReader`. When `Content-Length` is
  known, the body is read with exactly one allocation, and oversized
  requests are rejected before the server reads them.
- The server sets read, header, write and idle timeouts, so slow clients
  cannot hold connections forever.
- On SIGINT or SIGTERM, `/readyz` starts failing. During `-drain-delay`, the
  server still serves arriving requests while routing changes propagate.
  It then stops accepting new connections and waits for active requests
  within `-shutdown-timeout`. Drain delay is best-effort, not a guarantee
  that direct callers or existing connections have stopped.
- Request middleware recovers handler panics, logs the stack and increments
  the panic counter. It sends 500 only if no response has started. Recovery
  does not roll back completed writes or catch unrelated goroutine panics,
  OOM kills or fatal runtime failures. `http.ErrAbortHandler` is re-panicked.

## Performance

Measured on a laptop (Intel Core Ultra 5 125U, 14 threads, Windows, Go 1.26).

### Cache micro-benchmarks

Command: `go test -bench . -benchmem ./internal/cache`. The benchmarks use
65,536 keys with 256-byte values and run in parallel across all cores.

| Benchmark                   | ns/op | allocs/op |
|-----------------------------|------:|----------:|
| `Get`                       | 35    | 0 |
| `Set`                       | 69    | 0 |
| `Mixed` 80/20, 1 shard      | 1071  | 0 |
| `Mixed` 80/20, 16 shards    | 188   | 0 |
| `Mixed` 80/20, 256 shards   | 86    | 0 |

At 86 ns/op, the cache alone handles about 11 million mixed operations per
second. Sharding improves on a single global lock by about 12×. More shards
help when many cores contend, and the cost is a small amount of memory per
shard.

### HTTP end to end

Command: `./bin/loadgen -c 32 -d 10s` (80% reads, 10k keys, 256 B values).
The client and server ran on the same laptop.

```
requests=52450 throughput=5243 req/s errors=0
GET   n=41920 p50=5.46ms p90=11.0ms p99=20.6ms p99.9=35.6ms
POST  n=10530 p50=5.51ms p90=11.0ms p99=19.2ms p99.9=34.9ms
```

The server-side histogram from `/debug/vars` for the same run shows that
99.3% of requests were handled in under 50 µs, with a mean of 31 µs. In this
setup, the cache and handler are not the bottleneck. The client-observed
latency comes mostly from the load generator competing for the same CPUs
and from the Windows loopback stack. For realistic numbers, run the load
generator on a separate machine, or use a dedicated tool such as `wrk`,
`hey` or `vegeta`, and compare the client percentiles with the server
histogram.

`loadgen` flags: `-target`, `-c` (concurrency), `-d` (duration), `-keys`,
`-reads` (read ratio), `-value-size`, `-prefill`.

### Memory

Each entry costs `len(key) + len(value)` plus about 50–80 bytes of map and
slice overhead. With the default unbounded configuration, memory is
roughly *write rate × 30 min × entry size*. Watch `kvcache_cache_bytes`
and the Go memory gauges, and set `-max-bytes` and `GOMEMLIMIT` so the
process stays inside its container limit.

## Running in Kubernetes

Manifests live in [deploy/kubernetes](deploy/kubernetes) as a Kustomize
base with one overlay per environment. Each overlay has its own Argo CD
Application in [deploy/argocd](deploy/argocd), with automated sync,
pruning and self-heal.

| Environment | Overlay | Namespace | Sizing |
|-------------|---------|-----------|--------|
| staging | `overlays/staging` | `kvcache-staging` | 1 Deployment pod; 512Mi, 1 CPU, 256 MiB cache over 128 shards; access log on |
| production | `overlays/production` | `kvcache` | 3 StatefulSet pods; each 1Gi, 2 CPU, 512 MiB cache |

The base contains shared namespace, service account, NetworkPolicy and
Prometheus resources. Workloads and API Services are defined per overlay:

| File | Purpose |
|------|---------|
| `namespace.yaml` | Namespace that enforces the `restricted` Pod Security Standard (renamed per overlay) |
| `overlays/staging/deployment.yaml` | One non-root Deployment replica; exercises cache-miss fallback on cold starts and rollouts |
| `overlays/production/statefulset.yaml` | Three non-root StatefulSet replicas with one snapshot PVC per ordinal |
| overlay `service.yaml` | Staging API ClusterIP or production headless API Service; base `service.yaml` exposes admin/metrics on ClusterIP |
| `networkpolicy.yaml` | API only from namespaces labelled `kvcache-client=true`; admin port only from the `monitoring` namespace |
| `servicemonitor.yaml` | Prometheus Operator scrape config for `/metrics` every 30s |
| `prometheusrule.yaml` | Alerts per namespace: down, 5xx rate, panics, p99 latency, memory near limit and eviction rate; the Istio component alerts on mesh denials |

Staging and production each include a PodDisruptionBudget. Staging keeps
`minAvailable: 1`, blocking voluntary eviction of its sole healthy pod, including
during node drains. Production keeps at least two of three pods available during
voluntary disruptions. These budgets do not prevent crashes or constrain
Deployment rolling updates. Each overlay owns its workload kind; the base has
no Deployment or StatefulSet to replace.

To add an environment, copy an overlay, change `namespace` and `newTag`,
add patches as needed, and add a matching Application in `deploy/argocd`.

Pods also carry `prometheus.io/scrape|port|path` annotations, for Prometheus
setups that discover targets that way. Adjust these before the first sync:

1. `repoURL` and `targetRevision` in the Argo CD applications.
2. The image name and `newTag` in each overlay's `kustomization.yaml`. CI
   pushes `ghcr.io/<owner>/<repo>:<version>` for `v*` tags and
   `:sha-<commit>` for other pushes.
3. The `release` label on the ServiceMonitor and PrometheusRule, to match
   your Prometheus `ruleSelector` and `serviceMonitorSelector`.
4. The `monitoring` namespace in the NetworkPolicy, if Prometheus runs
   elsewhere.
5. Remove `servicemonitor.yaml` and `prometheusrule.yaml` from
   `base/kustomization.yaml` if the Prometheus Operator CRDs are not installed.
6. Label each client namespace: `kubectl label namespace <ns> kvcache-client=true`.
7. List each client's service account in the overlay's `clients-patch.yaml`.
   Until you do, the mesh denies every API call (the component fails closed).
8. Make sure Istio is installed. Without it, the API is protected only by
   the NetworkPolicy.

Preview an environment with `kubectl kustomize deploy/kubernetes/overlays/staging`.

### Warm restarts

By default a restart or rollout starts with an empty cache. The production
StatefulSet enables snapshots directly in
[its manifest](deploy/kubernetes/overlays/production/statefulset.yaml):

- Each StatefulSet ordinal has its own persistent volume claim. The server
  checkpoints that pod's live entries every `CACHE_SNAPSHOT_INTERVAL` (5m by
  default) and again on graceful shutdown. It writes a temp file, syncs it,
  then renames it, so a crash mid-write leaves the previous checkpoint intact.
- On startup it loads the file, skipping entries that expired while it was
  down, and keeps each entry's original deadline. The file has a CRC; a
  missing or corrupt snapshot is logged and the cache starts empty rather
  than failing.
- The checkpoint is retained and refreshed. After an abrupt pod failure,
  recovery uses the last completed checkpoint: changes since that checkpoint
  can be lost, and deletes/overwrites can be undone. Healthy checkpointing
  normally limits the gap to roughly one interval plus save time; failed
  saves can make it longer.
  This remains a best-effort cache, not durable storage.

During a production StatefulSet rolling update, one ordinal at a time stops,
saves to its own `ReadWriteOnce` volume, and restores before becoming ready.
The other two pods remain available; the PDB requires at least two of three
pods ready. Staging normally has one Deployment pod without snapshots, so
replacement starts empty. Its rolling-update strategy allows one surge pod,
temporarily exposing old and new independent caches and causing extra misses.
Staging is for testing fallback behavior, not hit-rate measurements.

### Scaling out

The cache is per process; replicas do not share data. Staging runs one
Deployment replica behind a ClusterIP service. Increasing that replica count
without key-aware routing lets requests hit different independent caches;
the same can happen temporarily during a surge rollout. Production runs three
StatefulSet pods. Configure clients with each pod's stable URL, not the
headless service name as a single endpoint:

```go
endpoints := []string{
  "http://kvcache-0.kvcache.kvcache.svc:8080",
  "http://kvcache-1.kvcache.kvcache.svc:8080",
  "http://kvcache-2.kvcache.kvcache.svc:8080",
}
c, err := client.New(endpoints)
```

The client uses rendezvous hashing so every client routes a key to the same
pod when configured with the same endpoint strings and set; endpoint order
does not matter. A generic headless Service hostname is still one client
endpoint: the client does not expand its DNS addresses into hashing nodes.
The server does not enforce ownership or forward misrouted requests, and the
client does not fail over to another owner. Adding or removing a pod moves
only about 1/N of keys, without migrating cached values. When changing a
replica count, update the client endpoint lists and that environment's PDB
together.

**Shutdown.** Staging uses `terminationGracePeriodSeconds: 30`; production
uses 60 seconds to allow snapshot work as well. The drain delay is 5 seconds
and HTTP shutdown timeout is 15 seconds. Readiness is probed every 2 seconds;
routing withdrawal is best-effort. Final snapshot work occurs after HTTP
shutdown and is not bounded by the HTTP shutdown timeout. Verify that the
total termination grace period is sufficient under the target workload.

## Testing

```sh
go test ./...                 # unit tests
go test -race ./...           # data race detector (requires cgo)
go test -bench . -benchmem ./internal/...
```

CI ([.github/workflows/ci.yml](.github/workflows/ci.yml)) runs on every push
and pull request:

- Go checks: `gofmt`, `go vet`, `govulncheck`, the race-enabled tests and
  the benchmarks.
- Manifest checks: renders every Kustomize overlay and validates the rendered
  resources and Argo CD Applications against Kubernetes and CRD schemas
  with `kubeconform`.
- Image: builds the Docker image with the version embedded and
  smoke-tests the container: POST, GET,
  `Cache-TTL`, DELETE and `/metrics`. It then stops the container with
  SIGTERM, starts a new one on the same volume and checks that the snapshot
  was restored. On pushes, it publishes the image to GHCR.

Dependabot ([.github/dependabot.yml](.github/dependabot.yml)) keeps Go
modules, base images and actions up to date.

The tests cover the following:

- Expiry boundaries, TTL refresh and per-write TTLs, using an injected clock.
- Purging, deletion and size accounting.
- Eviction order.
- Snapshot round trips, expiry across restarts, and rejection of truncated
  or corrupt snapshots.
- Concurrent access.
- All HTTP status paths and `Cache-TTL` parsing.
- Panic recovery.
- Metrics, including per-prefix counters.
- Configuration validation.
- Client round trips, error reporting, and sharding balance and stability.

## Contributing

- Run `gofmt -l .`, `go vet ./...` and `go test ./...` before pushing. CI
  enforces all three.
- After changing `internal/cache`, run the benchmarks. `Get` and `Set` must
  stay at 0 allocs/op.
- New flags, metrics or alerts must be reflected in this README,
  `deploy/kubernetes/overlays/staging/deployment.yaml`, the production
  StatefulSet and `prometheusrule.yaml`.
- See [AGENTS.md](AGENTS.md) for the full list of project rules.

## Possible next steps

- Adjust StatefulSet replica counts and client endpoint lists together if
  load or maintenance requirements change (see [Scaling out](#scaling-out)).
- Cap requests in flight and answer 503 with `Retry-After` beyond it, so
  overload sheds load instead of growing latency.
- Propagate trace IDs into the access log if the platform runs
  OpenTelemetry.
