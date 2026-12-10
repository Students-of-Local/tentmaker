---
name: tentmaker-ci
description: >-
  Optimize CI speed, caching, parallelism, test selection, and workflow reliability
  on Tentmaker self-hosted runners. Use when CI is slow, when migrating workflows to
  Tentmaker, when tuning TENTMAKER_JOBS, container image caching, Actions/build caches,
  or pool budgets, or when diagnosing container permissions or runner bottlenecks on
  Tentmaker. For initial install, repo registration, or uninstall, use the tentmaker skill.
---
# Tentmaker CI optimization

Make CI fast by measuring the dominant bottleneck first, then applying Tentmaker's
local speed levers (CPU parallelism, warm container stores, local Actions/build caches,
and PR test selection). Never optimize a 2-second step while a 200-second step owns
85% of wall-clock time.

## Steps

### 1. Measure the real bottleneck
Pull step timings from the last 3 runs before changing any workflow:
```sh
gh run list -R OWNER/REPO --limit 5 --json databaseId,workflowName,conclusion,createdAt
gh run view RUN_ID -R OWNER/REPO --json jobs --jq '.jobs[] | {name, runnerName, startedAt, completedAt, steps: [.steps[] | {name, startedAt, completedAt, conclusion}]}'
```
Break total wall clock into six buckets: queue wait, image pull, dependency install,
lint/static checks, test execution, and single heavy outlier tests. Name the top
bucket in seconds before editing. Done when you have a baseline wall-clock number and
the exact top step(s).

### 2. Wire `TENTMAKER_JOBS` everywhere
Tentmaker exports `TENTMAKER_JOBS` to every job matching its CPU budget.
- For `container:` jobs, forward it explicitly in `container.options`:
  `options: --env TENTMAKER_JOBS --stop-timeout 0`
- Pass `TENTMAKER_JOBS` into test and build runners instead of hardcoding `-j 2` or
  ignoring container cgroup limits:
  - Python: `pytest -n "${TENTMAKER_JOBS:-auto}"` or read `TENTMAKER_JOBS` in custom runners
  - Go: `go test -p "${TENTMAKER_JOBS:-4}" ./...`
  - Rust: `CARGO_BUILD_JOBS="${TENTMAKER_JOBS:-4}" cargo test`
  - Node/Vitest/Jest: `--maxWorkers="${TENTMAKER_JOBS:-4}"`
Done when CI logs confirm the runner used `TENTMAKER_JOBS` workers.

### 3. Keep caches warm and local
Tentmaker gives each repo three local caches automatically:
- **Container image store** (`<cache_dir>/repos/.containers`): pin stable major/minor
  tags (`python:3.11-trixie`, `node:24-bookworm`) instead of moving or bloated images
  so subsequent runs hit `Already exists` in under 1 second.
- **GitHub Actions cache** (served locally over loopback for host jobs and over
  `host.containers.internal:7437` for Linux `container:` jobs): enable
  `actions/cache`, `setup-node` `cache: npm`, `setup-python` `cache: pip`, or
  `Swatinem/rust-cache`.
- **Remote build cache** (also bridged to Linux `container:` jobs via
  `TURBO_API` and `TENTMAKER_BAZEL_CACHE`): point Bazel, Gradle, or Turborepo at
  Tentmaker's local build cache when the repo uses one.
- **Repo cache (`$XDG_CACHE_HOME`)**: for Playwright or browser tests, install browsers
  (`npx playwright install chromium-headless-shell`) before the first test step that
  launches a browser; Tentmaker persists `$XDG_CACHE_HOME/ms-playwright` across runs.
Done when a second run on the same node shows warm layer/cache hits.

### 4. Cut wasted work and BS tests
- **Audit and cut BS or vacuous tests:** run the sibling
  [cut-bs-tests](../cut-bs-tests/SKILL.md) skill to delete config-echo,
  mock-verifies-mock, and duplicate low-signal tests, replace fixed sleeps with
  deterministic waits, parallelize isolated tests, and confirm every kept or new
  test proves actual truth instead of vacuous truth.
- **Cancel superseded runs**: set `concurrency: { group: ..., cancel-in-progress: true }`
  on PR workflows so fresh pushes never queue behind stale commits.
- **Change-based test selection on PRs, full suite on `main` and nightly**: isolate
  heavy outlier suites (ffmpeg renders, full browser E2E, multi-second integration
  tests >10 CPU-s) into a slow list that runs on PRs only when related paths change,
  while `main` and nightly still run everything.
- **Short-circuit docs/notes-only PRs**: skip code test suites when `git diff` touches
  only Markdown or notes.
- **Measure before sharding**: each extra job pays checkout, container startup, and
  cache setup. On a 1 to 3 node pool, one job using 6 to 8 `TENTMAKER_JOBS` workers
  usually beats 3 small shards.

### 5. Right-size the Tentmaker pool
Inspect live pool health and budgets:
```sh
sudo tentmaker pool --json
sudo tentmaker budget --json
sudo tentmaker doctor --json
```
- Give fast NVMe/high-core nodes higher `job.cpus` (6 to 8 CPUs) and `boost` windows
  so heavy suites run fast instead of serializing on 2 cores.
- Never silently mask a Tentmaker bug with per-repo hacks. If a container fails to
  start, a cache misses unexpectedly, or a device drops out of the pool, inspect
  `sudo tentmaker logs -n 200` and fix the root cause upstream in `Students-of-Local/tentmaker`
  with a regression test.

### 6. Rootless container gotchas on Linux
Tentmaker runs Linux job containers on rootless Podman where container UID 0 maps to
host `tentmaker-runner` (which owns `/__w` under `umask 077`).
- Do **not** put `--user 1000:1000` in `container.options`: container UID 1000 maps to
  a subordinate UID that cannot read `0700` `/__w/_actions`, causing `actions/checkout`
  to fail with `MODULE_NOT_FOUND`.
- If a test suite requires non-root `os.geteuid()` (for example `chmod 0o000` checks
  or `ssh` UID lookups), keep the container default UID 0 for checkout and drop
  privileges inside the test step:
  ```bash
  id -u 1000 >/dev/null 2>&1 || useradd -M -u 1000 -d /tmp/ci-home -s /bin/bash ci
  chmod a+rx /__w "$(dirname "$GITHUB_WORKSPACE")"
  chmod -R a+rX "$RUNNER_TEMP"
  chown -R 1000:1000 "$GITHUB_WORKSPACE"
  trap 'chown -R 0:0 "$GITHUB_WORKSPACE" 2>/dev/null || true' EXIT
  mkdir -p /tmp/ci-home && chown -R 1000:1000 /tmp/ci-home
  HOME=/tmp/ci-home USER=ci LOGNAME=ci setpriv --reuid=1000 --regid=1000 --clear-groups <test cmd>
  ```

## Done
Before claiming CI is faster or fixed, verify a real green run on Tentmaker and report:
- Before and after wall-clock duration (seconds)
- Runner node and worker count (`TENTMAKER_JOBS`)
- Exact test count and confirmation that no coverage was dropped from `main`/nightly.
