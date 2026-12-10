package cli

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAgentInfoAndSetupAutoDetect(t *testing.T) {
	home := t.TempDir()
	repo := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, ".claude"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(home, ".config", "opencode"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(repo, "ios", "Demo.xcworkspace"), 0o755); err != nil {
		t.Fatal(err)
	}

	f := newFixture(t)
	f.env.Getenv = func(k string) string {
		if k == "HOME" {
			return home
		}
		return ""
	}
	f.env.Getwd = func() (string, error) { return repo, nil }

	// Works even before tentmaker setup: returns ok=true with exact next step and repo info.
	code := Run(f.env, []string{"agent", "info", "--json"})
	if code != ExitOK {
		t.Fatalf("agent info exit %d: stdout=%s stderr=%s", code, f.stdout.String(), f.stderr.String())
	}
	var info agentInfoView
	if err := json.Unmarshal(f.stdout.Bytes(), &info); err != nil {
		t.Fatalf("parse agent info: %v (%s)", err, f.stdout.String())
	}
	if !info.OK || info.Repo == nil || !info.Repo.HasIOS || info.Repo.Scheme != "Demo" {
		t.Fatalf("unexpected agent info: %+v", info)
	}
	if !strings.Contains(info.Next, "tentmaker setup --yes --json") {
		t.Fatalf("expected setup next step, got %q", info.Next)
	}

	// agent setup auto-detects ~/.claude and ~/.config/opencode and installs bundled skills.
	f.stdout.Reset()
	f.stderr.Reset()
	code = Run(f.env, []string{"agent", "setup", "--json"})
	if code != ExitOK {
		t.Fatalf("agent setup exit %d: stdout=%s stderr=%s", code, f.stdout.String(), f.stderr.String())
	}
	var setup agentSetupView
	if err := json.Unmarshal(f.stdout.Bytes(), &setup); err != nil {
		t.Fatalf("parse agent setup: %v (%s)", err, f.stdout.String())
	}
	if !setup.OK || len(setup.Targets) != 2 || len(setup.Installed) < 2 {
		t.Fatalf("unexpected agent setup: %+v", setup)
	}
	if !setup.Info.SkillsInstalled["claude"] || !setup.Info.SkillsInstalled["opencode"] {
		t.Fatalf("expected skills installed for claude and opencode: %+v", setup.Info.SkillsInstalled)
	}

	// MCP AgentContext refuses paths outside --root and succeeds inside --root.
	realRepo, err := filepath.EvalSymlinks(repo)
	if err != nil {
		t.Fatal(err)
	}
	a := &app{env: f.env, mcpRoot: realRepo}
	ctl := controller{a: a}
	if _, err := ctl.AgentContext(context.Background(), filepath.Dir(realRepo)); err == nil {
		t.Fatal("AgentContext allowed parent path outside --root")
	}
	if _, err := ctl.AgentContext(context.Background(), "../escape"); err == nil {
		t.Fatal("AgentContext allowed relative traversal outside --root")
	}
	got, err := ctl.AgentContext(context.Background(), ".")
	if err != nil {
		t.Fatalf("AgentContext(.): %v", err)
	}
	if got.(agentInfoView).Repo == nil || !got.(agentInfoView).Repo.HasIOS {
		t.Fatalf("AgentContext(.) missing repo detection: %+v", got)
	}
}

func TestAgentInfoNonRootUsesControlSocketWhenConfigUnreadable(t *testing.T) {
	f := newFixture(t)
	f.serveControl()
	f.isRoot.Store(false)
	// Point ConfigPath at a missing/unreadable file so loadConfig() fails;
	// non-root agent info must still discover the live daemon via control API.
	f.env.ConfigPath = filepath.Join(t.TempDir(), "unreadable.toml")
	code := Run(f.env, []string{"agent", "info", "--json"})
	if code != ExitOK {
		t.Fatalf("agent info exit %d: %s %s", code, f.stdout.String(), f.stderr.String())
	}
	var info agentInfoView
	if err := json.Unmarshal(f.stdout.Bytes(), &info); err != nil {
		t.Fatalf("parse: %v", err)
	}
	if !info.SetUp || !info.Running {
		t.Fatalf("non-root agent info missed live daemon: %+v", info)
	}
}
