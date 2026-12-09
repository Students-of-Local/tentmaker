---
name: great-prs
description: >-
  Use when preparing, sizing, checking, or describing a pull request with
  Tentmaker; when helping an agent ship clean, fast, well-tested PRs with
  forced-red proof and non-vacuous tests; or when running the pre-push and
  post-push CI loop via tentmaker audit, wait_for_run, and why_failed.
---
# Make great pull requests with Tentmaker

A great pull request changes one thing, proves it works with a test that fails
when the fix is removed, keeps CI fast, and lets a reviewer verify the verdict
in 30 seconds.

## 1. Keep scope small and clean

- **One concern per PR.** Never bundle an unrelated refactor, formatting sweep,
  or second feature with a bug fix.
- **Stay under 400 added lines** when practical. If a diff crosses 400 lines or
  mixes two independent behaviors, split it into stacked or sequential PRs
  before pushing.
- **Check merge-base before branching or briefing:** run
  `git log --oneline origin/main..HEAD` so stray commits never ride along.
- **Never commit secrets or junk:** no `.env`, private keys, conflict markers,
  or stray debug prints.

## 2. Write tests that prove actual truth

Follow the sibling [cut-bs-tests](../cut-bs-tests/SKILL.md) skill:

- **Forced-red proof:** run the new or updated test against the unfixed code
  (or break the target guard once) and verify it fails on the behavioral
  assertion, not on a compile or setup error.
- **Pair negative and positive controls:** every fail-closed, auth-denied, or
  input-rejection test needs a valid-input control on the same code path.
- **Cut vacuous checks and sleeps:** never ship `assert True`, empty-loop
  assertions, zero-assertion smoke tests, silent CI skips, or multi-second
  `time.Sleep` waits. Parallelize isolated tests (`t.Parallel()`, `-n`,
  `--maxWorkers`) and run the race detector when available.

## 3. Keep CI ultrafast

Follow the sibling [tentmaker-ci](../tentmaker-ci/SKILL.md) skill:

- Wire `TENTMAKER_JOBS` into test and build runners (and forward
  `--env TENTMAKER_JOBS --init` in Linux `container.options`).
- Add per-PR `concurrency` cancellation and `timeout-minutes` on every job.
- Pin container image tags (never `:latest`) and keep caches warm and local.

## 4. Run the local gate before pushing

Run Tentmaker's offline auditor before every push (no root needed):

```sh
tentmaker audit --json
```

Or call the `audit_repo` MCP tool. Fix every `high` finding (`ready: true`,
exit 0) and inspect `medium` findings (missing tests for code changes,
oversized diff, fixed sleeps, missing timeouts) before opening the PR. Then
run the repository's own test and build commands.

## 5. Write a 30-second PR description

- **Title:** `area: what changes`, present tense, under 70 characters.
- **Opening sentence:** name the exact bug, gap, or bottleneck with a concrete
  number or failure mode.
- **One section per behavior** (not a file-by-file tour): state what the code
  does now, what it did before, and why that mattered.
- **`## Verification` section (required):**
  - Exact command in backticks and the real observed result (never invent counts).
  - `Control:` line stating what failed before the change.
  - At most four grouped bullets naming the key tests and behaviors covered.
- **Style:** plain American English, active voice, under 280 words, no em or en
  dashes, no filler ("delve", "leverage", "robust", "seamless", "comprehensive").

## 6. Close the loop with Tentmaker CI

After pushing, use Tentmaker's CLI or MCP server instead of polling in a shell
loop:

1. Call `wait_for_run` with `repo` and `sha` (or `tentmaker runs --sha SHA --json`).
2. On failure, call `why_failed` (`tentmaker why JOB-ID --json`) for the failed
   step, failing test messages, log excerpt, and flaky verdict.
3. When the repo keeps failed sandboxes (`[repos.debug] keep_failed`), use
   `debug_exec` to inspect files or rerun a single failing test in place before
   pushing a fix.
4. For a confirmed flaky failure with no code change, rerun with `rerun`
   (`sudo tentmaker rerun JOB-ID`).
