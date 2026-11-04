# AGENTS.md

In-memory key/value cache with an HTTP API (`POST`, `GET`, `DELETE /<key>`, 30-minute default TTL), deployed to Kubernetes through Argo CD behind Istio, which handles authentication. See [README.md](README.md) for the API, configuration, design and performance numbers.

## Layout

- `internal/cache`: the cache. Sharded maps with `RWMutex`, TTL, janitor, sampled eviction, snapshot/restore. It must stay free of HTTP and logging dependencies.
- `internal/httpapi`: the HTTP handler, input validation, request and optional per-key-prefix metrics (expvar and Prometheus), access log and panic recovery. It depends only on the `Store` interface; Istio handles authentication.
- `cmd/cache-server`: flags and `CACHE_*` env vars, slog, API and admin listeners, `/metrics`, snapshot files, graceful shutdown.
- `cmd/loadgen`: HTTP load generator.
- `pkg/client`: the public Go client, imported by other services. Its hash (`fnv1a` + `mix`) decides key ownership across nodes; never change it.
- `Dockerfile`, `.dockerignore`: root-level container build files. Build with `docker build .` from the repo root.
- `deploy/kubernetes/base`: shared namespace, account, policies and metrics resources. `deploy/kubernetes/overlays/staging`: Deployment and ClusterIP API Service. `deploy/kubernetes/overlays/production`: StatefulSet, headless API Service and per-pod snapshot PVCs. `deploy/kubernetes/components/istio`: shared mesh policies. `deploy/argocd`: one Application per overlay.

## Build and test

On Windows, Go lives at `C:\Program Files\Go\bin`; add it to `PATH` if `go` isn't found.

```sh
gofmt -l .                  # must print nothing; CRLF endings count as unformatted, so run gofmt -w .
go vet ./...
go test -count=1 ./...
go test -run='^$' -bench=. -benchmem ./internal/...
kubectl kustomize deploy/kubernetes/overlays/staging      # every overlay must render
kubectl kustomize deploy/kubernetes/overlays/production
```

`go test -race` needs cgo and gcc. CI runs it on Linux, so don't assume it works locally.

## Rules

- Standard library only for the cache and server. Discuss before adding a dependency.
- Keep `Cache.Get` and `Cache.Set` at 0 allocs/op. Check with the benchmarks after touching `internal/cache`.
- Every new cache counter or HTTP outcome must show up in `/metrics`, and in `/debug/vars` where it fits. Add an alert to `deploy/kubernetes/base/prometheusrule.yaml` when it signals a fault. Alerts must select on `job="kvcache-metrics"` and aggregate `by (namespace)` so they work for every overlay.
- A new flag needs a `CACHE_*` env equivalent (automatic through `applyEnv`), a README config table row and an env entry in each affected workload manifest under `deploy/kubernetes/overlays/`.
- The public listener serves only cache keys. Admin endpoints belong on the admin listener.
- Test time-dependent behaviour with the injected clock (`Options.Now`), not `time.Sleep`.
- Never log values. Avoid raw keys in new logs unless `-access-log` is enabled. Existing panic and 5xx request logs also include the path even with access logging disabled; treat this as an existing exception, not permission to expand key logging.
- The service has no authentication of its own; Istio (`components/istio`) provides it. Don't add app-level auth without discussion, and keep the component in every overlay.
- `config` is served on `/debug/vars`, so it must never hold secrets.
- The snapshot format starts with a version magic (`KVCSNAP1`). A format change needs a new magic, and the old one must still restore or be rejected cleanly.
- Metric labels must have bounded values. Never use raw keys or client-supplied strings as labels; per-prefix metrics use an allow-list.
- Kubernetes manifests must keep passing the `restricted` Pod Security Standard.
- Replicas don't share data. Production StatefulSet replicas require clients to use the same stable pod URL set with `pkg/client`; the server does not enforce ownership. Staging uses one Deployment replica without snapshots, exercising cold-start fallback; surge rollouts may temporarily expose two independent caches. Its `minAvailable: 1` PDB blocks voluntary eviction of the sole healthy pod, not rollout overlap.

## Skills

- [production-readiness](.github/skills/production-readiness/SKILL.md): review a change or release against the production checklist.
- [load-test](.github/skills/load-test/SKILL.md): measure throughput and latency, and compare against the README baseline.
- [release-deploy](.github/skills/release-deploy/SKILL.md): tag, publish the image, bump the manifest, sync Argo CD and verify.
- [troubleshoot-kvcache](.github/skills/troubleshoot-kvcache/SKILL.md): diagnose a misbehaving pod with metrics, logs and pprof.
