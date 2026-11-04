---
name: load-test
description: 'Load-test and benchmark the kvcache service. Use when measuring throughput, latency percentiles, the effect of a cache or handler change on performance, sizing capacity, or comparing against the README performance baseline.'
argument-hint: 'Scenario, e.g. "80/20 with 1KB values" or "compare before/after my change"'
---

# Load Test kvcache

## When to Use
- Before and after any change to `internal/cache` or `internal/httpapi`.
- For capacity planning in a target environment.

## Procedure

### 1. Micro-benchmarks (always)
```sh
go test -run='^$' -bench=. -benchmem -count=5 ./internal/... | tee new.txt
```
For before/after comparisons, run the same command on the base commit into `old.txt`, then run `go run golang.org/x/perf/cmd/benchstat@latest old.txt new.txt`. Any allocs/op increase on `Get`, `Set` or `Mixed` is a regression.

### 2. Local end-to-end
```sh
go build -o bin/ ./cmd/...
./bin/cache-server -stats-interval 5s &
./bin/loadgen -c 32 -d 30s -keys 10000 -reads 0.8 -value-size 256
curl -s localhost:9090/metrics | grep -E 'kvcache_http_request_duration_seconds_(bucket|sum|count)'
```
The client and server share a machine here, so client percentiles mostly measure the load generator and loopback. Judge the server by the histogram: the fraction of requests under `le="5e-05"` and the mean `sum/count`.

### 3. In-cluster (capacity numbers)
Run `loadgen` from a separate pod against staging at
`http://kvcache.kvcache-staging.svc` (Service port 80). Staging normally has one
Deployment replica without snapshots; cold starts cause misses and surge
rollouts can temporarily expose two independent caches. It is not a three-node
sharding benchmark. Production's three StatefulSet pods require `pkg/client`
with the same stable pod URL set across callers. The built-in HTTP load
generator targeting one URL does not validate that multi-node client routing.
Never load-test production without approval. The load pod's namespace must
be allowed by NetworkPolicy, its workload must use Istio mTLS, and its
ServiceAccount must be permitted by the overlay's AuthorizationPolicy:
```sh
kubectl -n kvcache-staging port-forward svc/kvcache-metrics 9090:9090   # watch metrics
```
Increase `-c` until p99 or the error rate degrades. Record the knee point.

## Report
Include the CPU model or node type, GOMAXPROCS (from the startup log), flags, throughput, p50/p90/p99 from the client, the server histogram, and the errors. Update the README "Performance" section only when the baseline machine is the same.
