package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Students-of-Local/tentmaker/internal/audit"
)

func TestAuditCLICleanAndDirty(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	wf := filepath.Join(dir, ".github", "workflows")
	if err := os.MkdirAll(wf, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wf, "ci.yml"), []byte(`name: ci
on:
  pull_request:
concurrency:
  group: ci-${{ github.ref }}
  cancel-in-progress: true
jobs:
  test:
    runs-on: [self-hosted, tentmaker, linux]
    timeout-minutes: 15
    steps:
      - run: go test ./...
`), 0o644); err != nil {
		t.Fatal(err)
	}

	f := newFixture(t)
	code := Run(f.env, []string{"audit", dir, "--json"})
	if code != ExitOK {
		t.Fatalf("clean repo exit = %d, want 0; out=%s err=%s", code, f.stdout.String(), f.stderr.String())
	}
	var rep audit.Report
	if err := json.Unmarshal(f.stdout.Bytes(), &rep); err != nil {
		t.Fatalf("invalid json: %v (%s)", err, f.stdout.String())
	}
	if !rep.Ready || rep.Summary.Total != 0 {
		t.Fatalf("expected clean ready report, got %+v", rep)
	}

	// Introduce a high-severity vacuous test and verify exit code 1.
	if err := os.WriteFile(filepath.Join(dir, "bad_test.go"), []byte("package p\nimport \"testing\"\nfunc TestX(t *testing.T) {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	f2 := newFixture(t)
	code = Run(f2.env, []string{"audit", dir, "--json"})
	if code != ExitFailed {
		t.Fatalf("dirty repo exit = %d, want 1; out=%s", code, f2.stdout.String())
	}
	var dirty audit.Report
	if err := json.Unmarshal(f2.stdout.Bytes(), &dirty); err != nil {
		t.Fatalf("invalid json: %v", err)
	}
	if dirty.Ready || dirty.Summary.High != 1 {
		t.Fatalf("expected Ready=false and High=1, got %+v", dirty)
	}
}

func TestMCPAuditRepoTool(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "vacuous_test.py"), []byte("def test_noop():\n    assert True\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	f := newFixture(t)
	call := mcpSession(t, f)
	res, ok := call("audit_repo", map[string]any{"repo_path": dir})
	if !ok {
		t.Fatalf("audit_repo failed: %s", mustJSON(res))
	}
	raw := mustJSON(res)
	if !strings.Contains(raw, "test.tautology") {
		t.Fatalf("expected test.tautology in MCP audit_repo response, got %s", raw)
	}
	// Reject option-like git base refs at the MCP validation boundary.
	if _, ok := call("audit_repo", map[string]any{"repo_path": dir, "base": "--output=/tmp/pwn"}); ok {
		t.Fatal("expected MCP audit_repo to reject base starting with '-'")
	}
}
