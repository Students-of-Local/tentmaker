---
name: cut-bs-tests
description: >-
  Use when auditing, cutting, consolidating, or speeding up a test suite; when
  removing BS, low-signal, redundant, flaky, or sleep-heavy tests; when writing
  or reviewing new tests so they prove actual truth instead of vacuous truth; or
  when planning a CI test cleanup, even if only a plan is wanted. Not for runner
  tuning, caching, or workflow YAML (use tentmaker-ci) or Tentmaker setup (use
  tentmaker).
---
# Cut BS tests and prove actual truth

A fast test suite is useless if it stays green when production code breaks. A
slow test suite is useless if it burns CI minutes checking constants against
themselves, asserting mocks returned what they were told, or passing because an
assertion never executed.

Cut tests that cannot catch a real bug. Rewrite tests that only prove vacuous
truth. Keep and parallelize tests that prove real behavior on real boundaries.

## The Two-Edits Gate

Apply this gate to every test you audit and every new test you write. A test
must survive both edits; if it fails either one, rewrite or delete it.

1. **Break the production behavior:** break the exact production clause, guard,
   or invariant this test claims to cover. The test MUST fail on the assertion
   for that behavior (not on a compile error, setup crash, or unrelated timeout).
   If the test still passes, it is testing vacuous truth.
2. **Refactor the internals:** rename a private helper, reorder an internal
   step, or swap an internal data structure without changing observable
   behavior. The test MUST keep passing. If it breaks, it is coupled to
   implementation trivia instead of real behavior.

## Hunt vacuous truth

Scan existing suites and every new test PR for these patterns. None of them
prove production code works:

- **Assertions that never run:** un-awaited promises or `.rejects`/`.resolves`
  in JS/TS, `async` tests missing `await`, or assertions inside a `catch`,
  callback, `if`, or `for` loop that executes 0 times. An empty slice or array
  makes `for _, x := range got { assert(x) }` pass vacuously. Always assert the
  expected count (`len(got) > 0` or exact length) before looping.
- **Tautological checks:** `result != nil`, `len(items) >= 0`, `err == nil` with
  no check on the returned value or state change, or bare `toThrow()` without
  checking the error class, exit code, or message.
- **Proxy-only checks:** asserting exit code 0, HTTP 200, `systemctl active`, or
  "did not crash" without verifying the actual response body, persisted state,
  or side effect.
- **Mock-verifies-mock:** configuring a fake or mock to return `X` and then
  asserting the call returned `X`, or asserting a mock method was called without
  verifying what the real code under test did with it.
- **Early-return blind spots:** tests that still pass if the function under test
  immediately returns `nil`, `false`, `0`, or `{}`. Every negative test (auth
  denied, fail-closed, rejected input) must have a paired positive control
  (valid input succeeds through the exact same path) so an always-failing
  handler cannot pass vacuously.
- **Buggy snapshots:** golden files or snapshots generated after writing code
  without independently checking that the captured output is right.
- **Silently skipped suites:** `t.Skip`, `pytest.skip`, or `it.skip` masking
  missing binaries, broken fixtures, or unset env vars in CI. Required checks
  must have zero silent skips.

## Classify and cut BS tests

Use this table when auditing slow or noisy test files:

| Pattern | Why it is BS | Action |
| --- | --- | --- |
| Constant, default config, or schema echo | Copies static defaults into the test and asserts `cfg.Port == 8080` with no behavior behind it | Delete |
| Trivial getter, setter, or compiler/framework check | Re-tests the language, type checker, or router already exercised by real behavior tests | Delete |
| Brittle prose or log-wording check | Asserts exact human phrasing of non-contract log lines or UI copy instead of status, fields, or error codes | Rewrite to assert the contract, or delete |
| Duplicate Cartesian permutations | 30 slow integration or fixture tests exercising the exact same branch with minor input variations | Collapse into one table-driven unit test covering distinct branches and boundaries (`0`, `1`, `N`, `N+1`) |
| Sleep-ridden or fixed-timeout waits | `time.Sleep(2s)` or 2-second dead-socket polls burning wall clock in every test | Replace with condition polling, channels, fake clocks, or tight test deadlines; keep the real assertion |
| Wrong-layer tests | Booting a browser, container, or full daemon just to test a parser, validator, or formatter | Move to a fast unit test; keep one thin end-to-end test for the real wiring |
| Serial-by-accident tests | Isolated tests (`t.TempDir()`, ephemeral loopback ports, local fakes) missing `t.Parallel()` or worker flags | Parallelize safely and fix any hidden global-state race revealed by `-race` |

Never delete a slow test just because it is slow. Deleting a test is allowed only
when it fails the Two-Edits Gate or its exact behavioral coverage is preserved
at a faster layer or in a consolidated table test.

## Write non-shit tests (forced-red proof)

Follow this sequence for every new test or bug fix:

1. **Prove red first:** write the test against the unfixed code (or temporarily
   break the single production guard it covers) and run it.
2. **Check the failure mode:** confirm the test fails on the target behavioral
   assertion, not on setup, syntax, or a random timeout.
3. **Test real seams and boundaries:**
   - Include exact boundary values (`limit`, `limit+1`, empty, single, max).
   - Include negative contracts: unauthorized caller gets 403/404, sibling files
     stay untouched, secrets never appear in stdout, stderr, or logs.
   - Include realistic multi-actor topologies (for example two brokers racing on
     one worker, concurrent writers, or restart recovery), not only single-actor
     happy paths.
4. **Keep fakes honest:** if a fake hides a real upstream quirk (like an API
   omitting a field in production), add a strict mode or test variant that
   matches real upstream behavior.

## Audit workflow

### 1. Measure before touching anything
Record total wall-clock time, exact test count, and the top 20 slowest tests:
- Go: `go test -v -count=1 ./... | grep -E '^--- PASS:' | sort -t'(' -k2 -rn | head -n 20`
- Python: `pytest --durations=20`
- Node/Vitest/Jest: `npx vitest run --reporter=verbose` or `npx jest --verbose`

Done when you have baseline wall-clock seconds, exact test count, and the top
20 slowest tests.

### 2. Flag suspects
Search test files for fixed sleeps (`time.Sleep`, `sleep(`, `setTimeout`),
skips (`Skip`, `skip`), empty-loop assertions, mock-only assertions, and
repeated slow fixtures hitting the same branch.

Done when every slow or suspect test is classified as `DELETE`, `REWRITE`,
`PARALLELIZE`, or `KEEP`.

### 3. Cut, rewrite, and parallelize
- Delete confirmed BS tests that fail the Two-Edits Gate.
- Rewrite vacuous tests so they assert observable outcomes with paired positive
  and negative controls.
- Push pure logic down from slow integration/browser layers to unit tests.
- Replace fixed sleeps with deterministic synchronization or fake clocks.
- Enable parallelism (`t.Parallel()`, `pytest -n`, `--maxWorkers`) on isolated
  tests and run under the race detector (`go test -race -count=1 ./...`) to
  catch hidden shared globals.

Done when the full test suite passes cleanly with zero races and zero silent
skips.

### 4. Verify no truth was lost
Temporarily break 2 to 3 load-bearing production invariants (auth check, limit
check, state transition) in the changed area, run the trimmed suite, confirm it
fails on the right assertion for each, then revert the temporary breaks.

Done when every spot-checked mutation fails the suite on its target assertion.

## Done

Before reporting a test suite as cleaned up or faster, report:
- Exact test command and before vs after wall-clock duration (seconds).
- Exact test counts: before, deleted (with category), rewritten (vacuous to
  actual truth), and parallelized/sped up.
- Mutation or forced-red check proving the kept/new tests catch real production
  breaks.
- Confirmation that zero real behavioral coverage was dropped.
