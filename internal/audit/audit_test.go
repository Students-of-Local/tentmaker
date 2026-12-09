package audit

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeFile(t *testing.T, root, rel, body string) {
	t.Helper()
	full := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func hasRule(rep Report, rule string) bool {
	for _, f := range rep.Findings {
		if f.Rule == rule {
			return true
		}
	}
	return false
}

func TestAuditWorkflowsCatchesBrokenAndSlowPatterns(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	writeFile(t, dir, ".github/workflows/ci.yml", `name: ci
on:
  pull_request:
jobs:
  test:
    runs-on: [self-hosted, tentmaker, linux]
    container:
      image: node:latest
      options: --user 1000:1000
    steps:
      - run: npm test
  hosted:
    runs-on: ubuntu-latest
    steps:
      - run: echo ok
`)

	rep, err := Run(context.Background(), Options{Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Ready {
		t.Fatalf("expected Ready=false because of high severity ci.container-user-1000, got %+v", rep)
	}
	if rep.Summary.Workflows != 1 {
		t.Fatalf("workflows = %d, want 1", rep.Summary.Workflows)
	}
	for _, want := range []string{
		"ci.missing-concurrency",
		"ci.missing-timeout",
		"ci.container-user-1000",
		"ci.missing-tentmaker-jobs",
		"ci.missing-container-init",
		"ci.unpinned-image",
		"ci.hosted-runner",
	} {
		if !hasRule(rep, want) {
			t.Errorf("expected rule %s in findings: %+v", want, rep.Findings)
		}
	}
}

func TestAuditWorkflowsPassesCleanTentmakerWorkflow(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	writeFile(t, dir, ".github/workflows/ci.yml", `name: ci
on:
  pull_request:
concurrency:
  group: ci-${{ github.ref }}
  cancel-in-progress: ${{ github.event_name == 'pull_request' }}
jobs:
  test:
    runs-on: [self-hosted, tentmaker, linux]
    timeout-minutes: 15
    container:
      image: node:24-bookworm
      options: --init --env TENTMAKER_JOBS
    steps:
      - run: npm test
`)

	rep, err := Run(context.Background(), Options{Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	if !rep.Ready || rep.Summary.CI != 0 {
		t.Fatalf("expected clean CI audit, got ready=%v findings=%+v", rep.Ready, rep.Findings)
	}
}

func TestAuditTestsCatchesVacuousAndSlowSmells(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	writeFile(t, dir, "pkg/bad_test.go", `package pkg
import (
	"testing"
	"time"
)
func TestNothing(t *testing.T) {
	_ = t.TempDir()
	time.Sleep(2 * time.Second)
}
func TestTwo(t *testing.T) { _ = t.TempDir() }
func TestThree(t *testing.T) { _ = t.TempDir() }
`)
	writeFile(t, dir, "web/app.test.mjs", `import assert from 'node:assert/strict';
test.skip('flaky', () => {
  assert.equal(true, true);
  setTimeout(() => {}, 500);
});
`)
	writeFile(t, dir, "py/test_vacuous.py", `import time
def test_always_true():
    time.sleep(1.5)
    assert True
`)

	rep, err := Run(context.Background(), Options{Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Ready {
		t.Fatalf("expected Ready=false on tautology/zero-assertions, got %+v", rep)
	}
	if rep.Summary.TestFiles != 3 {
		t.Fatalf("test_files = %d, want 3", rep.Summary.TestFiles)
	}
	for _, want := range []string{
		"test.zero-assertions",
		"test.fixed-sleep",
		"test.missing-parallel",
		"test.silent-skip",
		"test.tautology",
	} {
		if !hasRule(rep, want) {
			t.Errorf("expected rule %s in findings: %+v", want, rep.Findings)
		}
	}
}

func TestAuditTestsPassesCleanParallelTests(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	writeFile(t, dir, "pkg/good_test.go", `package pkg
import "testing"
func TestAdd(t *testing.T) {
	t.Parallel()
	_ = t.TempDir()
	if 2+2 != 4 {
		t.Fatal("math broke")
	}
}
func TestSub(t *testing.T) {
	t.Parallel()
	_ = t.TempDir()
	if 4-2 != 2 {
		t.Fatal("math broke")
	}
}
func TestMul(t *testing.T) {
	t.Parallel()
	_ = t.TempDir()
	if 2*3 != 6 {
		t.Fatal("math broke")
	}
}
`)
	rep, err := Run(context.Background(), Options{Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	if !rep.Ready || rep.Summary.Tests != 0 {
		t.Fatalf("expected zero test findings, got %+v", rep.Findings)
	}
}

func TestAuditPRChecksDiffSizeSecretsConflictsAndTests(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	writeFile(t, dir, "app.go", "package main\n<<<<<<< HEAD\n=======\n>>>>>>> main\n")
	writeFile(t, dir, ".env.local", "SECRET=1\n")

	fakeGit := func(_ context.Context, _ string, _ io.Reader, args ...string) (string, error) {
		switch args[0] {
		case "rev-parse":
			return "abc123\n", nil
		case "merge-base":
			return "base123\n", nil
		case "diff":
			return "450\t0\tapp.go\n", nil
		case "ls-files":
			return ".env.local\n", nil
		}
		return "", nil
	}

	rep, err := Run(context.Background(), Options{Dir: dir, Base: "origin/main", Git: fakeGit})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Ready {
		t.Fatalf("expected Ready=false with secret file and conflict markers, got %+v", rep)
	}
	for _, want := range []string{"pr.oversized-diff", "pr.no-tests-for-code", "pr.conflict-markers", "pr.secret-file"} {
		if !hasRule(rep, want) {
			t.Errorf("expected rule %s in findings: %+v", want, rep.Findings)
		}
	}
}

func TestAuditPRPassesCleanSmallDiffWithTests(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	writeFile(t, dir, "app.go", "package main\nfunc ok() bool { return true }\n")
	writeFile(t, dir, "app_test.go", "package main\nimport \"testing\"\nfunc TestOK(t *testing.T) { if !ok() { t.Fatal(\"bad\") } }\n")
	writeFile(t, dir, ".env.example", "FOO=bar\n")

	fakeGit := func(_ context.Context, _ string, _ io.Reader, args ...string) (string, error) {
		switch args[0] {
		case "rev-parse":
			return "abc123\n", nil
		case "merge-base":
			return "base123\n", nil
		case "diff":
			return "20\t5\tapp.go\n30\t0\tapp_test.go\n2\t0\t.env.example\n", nil
		case "ls-files":
			return "", nil
		}
		return "", nil
	}

	rep, err := Run(context.Background(), Options{Dir: dir, Base: "origin/main", Git: fakeGit})
	if err != nil {
		t.Fatal(err)
	}
	if !rep.Ready || rep.Summary.PR != 0 {
		t.Fatalf("expected clean PR audit, got ready=%v findings=%+v", rep.Ready, rep.Findings)
	}
	if rep.Summary.ChangedFiles != 3 || rep.Summary.ChangedLines != 52 {
		t.Fatalf("unexpected diff stats: %+v", rep.Summary)
	}
}

func TestAuditIgnoresSymlinkEscapingRepo(t *testing.T) {
	t.Parallel()
	outside := t.TempDir()
	writeFile(t, outside, "evil_test.go", "package x\nfunc TestX(t *testing.T) {}\n")
	dir := t.TempDir()
	if err := os.Symlink(filepath.Join(outside, "evil_test.go"), filepath.Join(dir, "link_test.go")); err != nil {
		t.Fatal(err)
	}
	rep, err := Run(context.Background(), Options{Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Summary.TestFiles != 0 || len(rep.Findings) != 0 {
		t.Fatalf("expected symlinked file outside repo to be ignored, got %+v", rep)
	}
}

func TestAuditSkipsVendorAndNodeModules(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	writeFile(t, dir, "node_modules/pkg/bad.test.js", "test.skip('x', () => { assert.equal(true, true); });\n")
	writeFile(t, dir, "vendor/pkg/bad_test.go", "package x\nfunc TestX(t *testing.T) {}\n")

	rep, err := Run(context.Background(), Options{Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Summary.TestFiles != 0 || len(rep.Findings) != 0 {
		t.Fatalf("expected vendor/node_modules skipped, got %+v", rep)
	}
	// Sanity-check finding messages have no em/en dashes.
	for _, f := range rep.Findings {
		if strings.ContainsAny(f.Message+f.Fix, "\u2013\u2014") {
			t.Fatalf("em/en dash in finding: %+v", f)
		}
	}
}

func TestAuditIgnoresGoStringFixturesAndReusableJobs(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	writeFile(t, dir, ".github/workflows/caller.yml", `name: caller
on:
  workflow_dispatch:
jobs:
  call-sub:
    uses: ./.github/workflows/sub.yml
`)
	writeFile(t, dir, "pkg/fixture_test.go", "package pkg\nimport \"testing\"\nfunc TestFixture(t *testing.T) {\n\ts := `time.Sleep(5 * time.Second)\nassert True`\n\tif len(s) == 0 { t.Fatal(\"empty\") }\n}\n")

	rep, err := Run(context.Background(), Options{Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	if !rep.Ready || rep.Summary.Total != 0 {
		t.Fatalf("expected zero findings on Go string fixtures and reusable caller job, got %+v", rep.Findings)
	}
}
