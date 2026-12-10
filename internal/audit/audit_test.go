package audit

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Students-of-Local/tentmaker/internal/mobile"
)

const fakeOID = "0123456789abcdef0123456789abcdef01234567"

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
	if len(rep.Findings) == 0 {
		t.Fatal("expected findings to check for dashes")
	}
	for _, f := range rep.Findings {
		if strings.ContainsAny(f.Message+f.Fix, "\u2013\u2014") {
			t.Fatalf("em/en dash in finding: %+v", f)
		}
	}
}

func TestAuditWorkflowsHandlesServicesCRLFIndentAndUntaggedImage(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	// CRLF line endings, blank lines between jobs, 4-space indent, services.postgres.options
	// after container.options: --user 1000:1000, plus untagged official image "node".
	wf := strings.ReplaceAll(`name: ci
on:
    pull_request:
concurrency:
    group: ci-${{ github.ref }}
    cancel-in-progress: true
jobs:

    test:
        runs-on: [self-hosted, tentmaker, linux]
        timeout-minutes: 15
        container:
            image: node
            options: --user 1000:1000 --init --env TENTMAKER_JOBS
        services:
            postgres:
                image: postgres:16
                options: --health-cmd pg_isready
        steps:
            - run: npm test
`, "\n", "\r\n")
	writeFile(t, dir, ".github/workflows/ci.yml", wf)

	rep, err := Run(context.Background(), Options{Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Ready {
		t.Fatalf("expected Ready=false on --user 1000 even with services.options and CRLF/4-space YAML, got %+v", rep)
	}
	for _, want := range []string{"ci.container-user-1000", "ci.unpinned-image"} {
		if !hasRule(rep, want) {
			t.Errorf("expected %s in findings: %+v", want, rep.Findings)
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
	writeFile(t, dir, "web/cjs_noop.test.js", `const lib = require('./lib');
test('did not crash', () => {
  lib.run();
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
	if rep.Summary.TestFiles != 4 {
		t.Fatalf("test_files = %d, want 4", rep.Summary.TestFiles)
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
	// Verify CommonJS require() alone did not mask test.zero-assertions on web/cjs_noop.test.js.
	foundCJS := false
	for _, f := range rep.Findings {
		if f.File == "web/cjs_noop.test.js" && f.Rule == "test.zero-assertions" {
			foundCJS = true
		}
	}
	if !foundCJS {
		t.Fatalf("expected test.zero-assertions for web/cjs_noop.test.js, got %+v", rep.Findings)
	}
}

func TestAuditTestsPassesCleanGoRuneTestMainAndPythonUnittest(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	// Standard Go main_test.go with TestMain (no assertions).
	writeFile(t, dir, "pkg/main_test.go", `package pkg
import (
	"os"
	"testing"
)
func TestMain(m *testing.M) {
	os.Exit(m.Run())
}
`)
	// Go test with backtick rune literal before t.Fatal.
	writeFile(t, dir, "pkg/lex_test.go", "package pkg\nimport \"testing\"\nfunc TestLex(t *testing.T) {\n\tt.Parallel()\n\tc := '`'\n\tif c != '`' {\n\t\tt.Fatal(\"bad rune\")\n\t}\n}\n")
	// Python unittest.TestCase and pytest.raises.
	writeFile(t, dir, "py/test_calc.py", `import unittest
import pytest

class CalcTest(unittest.TestCase):
    def test_add(self):
        self.assertEqual(2 + 2, 4)

def test_raises():
    with pytest.raises(ValueError):
        int("nope")

def test_membership():
    assert True in [True, False]
`)
	rep, err := Run(context.Background(), Options{Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	if !rep.Ready || rep.Summary.Tests != 0 {
		t.Fatalf("expected zero false-positive test findings, got ready=%v findings=%+v", rep.Ready, rep.Findings)
	}
}

func TestAuditPRChecksDiffSizeSecretsConflictsAndTests(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	writeFile(t, dir, "app.go", "package main\n<<<<<<< HEAD\n=======\n>>>>>>> main\n")
	writeFile(t, dir, ".env.local", "SECRET=1\n")

	var diffArgs []string
	fakeGit := func(_ context.Context, _ string, _ io.Reader, args ...string) (string, error) {
		switch args[0] {
		case "rev-parse":
			return fakeOID + "\n", nil
		case "merge-base":
			return fakeOID + "\n", nil
		case "diff":
			diffArgs = append([]string(nil), args...)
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
	hasNoRenames := false
	for _, a := range diffArgs {
		if a == "--no-renames" {
			hasNoRenames = true
		}
	}
	if !hasNoRenames {
		t.Fatalf("expected --no-renames in git diff args, got %v", diffArgs)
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

func TestAuditPRRejectsOptionInjectionAndUnresolvableBase(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	gitCalled := false
	fakeGit := func(_ context.Context, _ string, _ io.Reader, args ...string) (string, error) {
		gitCalled = true
		return "", errors.New("unknown revision")
	}

	if _, err := Run(context.Background(), Options{Dir: dir, Base: "--output=/tmp/pwn", Git: fakeGit}); err == nil {
		t.Fatal("expected error rejecting leading '-' base ref")
	}
	if gitCalled {
		t.Fatal("git must not be invoked for option-like base ref")
	}

	if _, err := Run(context.Background(), Options{Dir: dir, Base: "origin/typo", Git: fakeGit}); err == nil {
		t.Fatal("expected error when explicit base ref cannot be resolved")
	}
}

func TestAuditPRPassesCleanSmallDiffAndDeletedSecretCleanup(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	writeFile(t, dir, "app.go", "package main\nfunc ok() bool { return true }\n")
	writeFile(t, dir, "app_test.go", "package main\nimport \"testing\"\nfunc TestOK(t *testing.T) { if !ok() { t.Fatal(\"bad\") } }\n")
	writeFile(t, dir, ".env.example", "FOO=bar\n")
	// Note: .env is in git diff (deleted cleanup PR) and does NOT exist on disk.

	fakeGit := func(_ context.Context, _ string, _ io.Reader, args ...string) (string, error) {
		switch args[0] {
		case "rev-parse":
			return fakeOID + "\n", nil
		case "merge-base":
			return fakeOID + "\n", nil
		case "diff":
			return "20\t5\tapp.go\n30\t0\tapp_test.go\n2\t0\t.env.example\n0\t5\t.env\n", nil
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
	if rep.Summary.ChangedFiles != 4 || rep.Summary.ChangedLines != 52 {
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

func TestAuditAppleCISpeedRulesAndGeneratedWorkflowsClean(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	writeFile(t, dir, ".github/workflows/slow-apple.yml", `name: Slow Apple
on: [push]
jobs:
  ios:
    timeout-minutes: 30
    runs-on: macos-15
    steps:
      - run: brew install swiftlint
      - run: xcodebuild archive -scheme App -archivePath build/App.xcarchive
      - run: swift test
`)
	rep, err := Run(context.Background(), Options{Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"ci.apple-xcode-uncached",
		"ci.apple-xcode-serial",
		"ci.apple-brew-autoupdate",
		"ci.apple-swift-serial",
	} {
		if !hasRule(rep, want) {
			t.Errorf("expected rule %s in findings: %+v", want, rep.Findings)
		}
	}

	// Generated mobile and SwiftPM workflows must pass audit with zero findings.
	cleanDir := t.TempDir()
	wfs, err := mobile.GenerateWorkflows(mobile.Project{
		Stack: mobile.StackNative, HasAndroid: true, HasIOS: true,
		AndroidDir: "android", IOSWorkspace: "ios/App.xcworkspace", Scheme: "App",
	}, mobile.WorkflowOpts{SignMode: "p12"})
	if err != nil {
		t.Fatal(err)
	}
	spmWFs, err := mobile.GenerateWorkflows(mobile.Project{Stack: mobile.StackNative, HasSwiftPM: true, HasMacOS: true}, mobile.WorkflowOpts{})
	if err != nil {
		t.Fatal(err)
	}
	for _, wf := range append(wfs, spmWFs...) {
		writeFile(t, cleanDir, wf.Path, wf.Content)
	}
	cleanRep, err := Run(context.Background(), Options{Dir: cleanDir})
	if err != nil {
		t.Fatal(err)
	}
	if cleanRep.Summary.Total != 0 {
		t.Fatalf("expected zero audit findings on generated workflows, got %+v", cleanRep.Findings)
	}
}
