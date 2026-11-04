---
name: release-deploy
description: 'Release and deploy kvcache to Kubernetes through Argo CD. Use when cutting a version, publishing the container image, bumping the image tag in a deploy/kubernetes overlay, promoting from staging to production, syncing Argo CD, verifying a rollout, or rolling back.'
argument-hint: 'Version to release, e.g. "v0.2.0", or "rollback"'
---

# Release and Deploy

## Procedure

### 1. Pre-flight
- Run the `production-readiness` skill on the changes since the last tag: `git log --oneline $(git describe --tags --abbrev=0)..HEAD`.
- CI must be green on the default branch.

### 2. Publish the image
```sh
git tag -a vX.Y.Z -m "vX.Y.Z"
git push origin vX.Y.Z
```
CI builds `ghcr.io/<owner>/<repo>:X.Y.Z` (no `v` prefix), smoke-tests it and pushes it. Wait for the `docker` job to pass.

### 3. Deploy to staging through Git
Edit `deploy/kubernetes/overlays/staging/kustomization.yaml` and set `newTag: "X.Y.Z"`. Commit with the message `deploy(staging): kvcache X.Y.Z`, then open a PR and merge it. Argo CD (`kvcache-staging`) auto-syncs the change. Don't run `kubectl apply` by hand: self-heal reverts drift.

Verify staging (step 4 with `NS=kvcache-staging`) and let it soak under real traffic.

### 4. Verify
```sh
NS=kvcache-staging   # or kvcache for production
if [ "$NS" = kvcache-staging ]; then KIND=deployment; else KIND=statefulset; fi
kubectl -n "$NS" rollout status "$KIND/kvcache" --timeout=5m
kubectl -n $NS get pods -l app.kubernetes.io/name=kvcache
for pod in $(kubectl -n $NS get pods -l app.kubernetes.io/name=kvcache -o name); do
	kubectl -n $NS logs "$pod" | grep '"cache server started"'
done
kubectl -n $NS port-forward svc/kvcache-metrics 9090:9090
curl -s localhost:9090/metrics | grep kvcache_build_info             # deployed version
```
In Prometheus, check that `up{job="kvcache-metrics", namespace="$NS"}` is 1, and that the 5xx ratio and p99 match the pre-release level.

Staging uses one Deployment replica without snapshots. Replacement starts empty;
surge rollouts can temporarily route to two independent caches. Its
`minAvailable: 1` PDB blocks voluntary eviction of the sole healthy pod, not
Deployment rollouts.

Production uses a three-pod StatefulSet with one snapshot PVC per ordinal.
Verify restore logs and `kvcache_snapshot_restored_entries` for each pod.
An initial deployment may legitimately log `no snapshot to restore` and restore
zero entries; expired checkpoints may also restore zero. Unexpected open/restore
failures require investigation. Recovery preserves expiry and can restore
older values or deleted keys; it does not replicate data.

### 5. Promote to production
Set the same `newTag` in `deploy/kubernetes/overlays/production/kustomization.yaml`. Commit with the message `deploy(production): kvcache X.Y.Z`, merge, and repeat step 4 with `NS=kvcache`. Promote only an image that ran cleanly in staging; never build a new one for production.

### 6. Rollback
Revert the `newTag` commit for the affected overlay and merge. Argo CD syncs the previous image. For an emergency, run `argocd app rollback kvcache` (or `kvcache-staging`). Then disable auto-sync, or self-heal re-applies Git.
