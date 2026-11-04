---
name: production-readiness
description: 'Review kvcache code, config or Kubernetes manifests against the production-readiness checklist. Use when preparing a release, reviewing a PR, checking go-live readiness, or auditing reliability, observability, security, capacity or rollout safety of the cache service.'
argument-hint: 'What to review, e.g. "this PR", "release v0.2.0", "deploy manifests"'
---

# Production Readiness Review

## When to Use
- Before a release or the first deployment to a new cluster.
- When reviewing a change that touches `internal/cache`, `cmd/cache-server` or `deploy/`.
- When asked "is this ready for production?"

## Procedure
1. Identify the scope: diff, release or whole service. For a diff, run `git diff --stat` and read the changed files.
2. Run the automated gates (see AGENTS.md "Build and test"). Any failure blocks the release; report it first.
3. Walk through [the checklist](./references/checklist.md) section by section. For each item relevant to the scope, check the code or manifest. Don't assume an item is satisfied.
4. For items marked **verify in cluster**, list the exact command the user must run (kubectl, curl or PromQL), because they can't be checked from the repo.
5. Report:
   - **Blockers**: failing gates or unchecked items in the Reliability, Security or Capacity sections.
   - **Risks**: items that pass but have caveats, such as the single replica or the cache emptying on rollout.
   - **Follow-ups**: nice-to-haves.
   Link every finding to a file and line.

## Notes
- Hot-path changes in `internal/cache` need before/after benchmark numbers (`go test -run='^$' -bench=. -benchmem ./internal/cache`). A regression in allocs/op is a blocker.
- Changes to flags, metrics or alerts must keep README, affected workload
  manifests and relevant alert rules in sync. Preserve per-environment
  differences: staging has one Deployment replica without snapshots;
  production has three StatefulSet replicas with per-pod snapshot PVCs.
- Keep current behavior distinct from proposals in [DESIGN.md](../../../DESIGN.md),
  especially application-side loading, invalidation and stronger consistency.
