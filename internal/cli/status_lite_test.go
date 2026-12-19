package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Students-of-Local/tentmaker/internal/core"
	"github.com/Students-of-Local/tentmaker/internal/daemon"
	"github.com/Students-of-Local/tentmaker/internal/dispatch"
)

func TestSmallWorkerStatus(t *testing.T) {
	now := time.Unix(5000, 0)
	for _, tc := range []struct {
		state  string
		change func(*daemon.Status)
	}{
		{"reported", func(*daemon.Status) {}},
		{"reported", func(s *daemon.Status) { s.Worker.LastTick = now.Add(-time.Minute) }},
		{"inspect", func(s *daemon.Status) { s.Worker.Sources = nil }},
		{"inspect", func(s *daemon.Status) { s.Worker.Sources[0].Healthy = false }},
		{"inspect", func(s *daemon.Status) { s.Worker.Sources[0].Quarantined = true }},
		{"inspect", func(s *daemon.Status) { s.Worker.Sources[0].Failures = 1 }},
		{"inspect", func(s *daemon.Status) {
			s.Worker.Executors = append(s.Worker.Executors, dispatch.ExecutorStatus{InUse: 2, MaxSlots: 1})
		}},
		{"inspect", func(s *daemon.Status) {
			s.Worker.Executors = append(s.Worker.Executors, dispatch.ExecutorStatus{Ready: true, InUse: 2, MaxSlots: 1})
		}},
		{"inspect", func(s *daemon.Status) {
			s.Worker.Executors[0] = dispatch.ExecutorStatus{Ready: true, MaxSlots: 4, InUse: 3}
		}},
		{"inspect", func(s *daemon.Status) { s.Worker.Executors[0].InUse = 0 }},
		{"inspect", func(s *daemon.Status) {
			s.Worker.Executors = append(s.Worker.Executors, dispatch.ExecutorStatus{Ready: true, InUse: 1})
		}},
		{"full", func(s *daemon.Status) { s.Worker.Slots.Used = 3; s.Worker.Slots.Free = 0 }},
		{"no_capacity", func(s *daemon.Status) { s.Worker.Slots.Free = 0 }},
		{"unavailable", func(s *daemon.Status) { s.Service = "not running" }},
		{"no_worker", func(s *daemon.Status) { s.Worker = nil }},
		{"inspect", func(s *daemon.Status) { s.LastError = "secret detail" }},
		{"inspect", func(s *daemon.Status) { s.Worker.Executors = nil }},
		{"inspect", func(s *daemon.Status) { s.Worker.Executors[0].Ready = false }},
		{"blocked", func(s *daemon.Status) { s.Decision.Admit = false }},
		{"blocked", func(s *daemon.Status) { s.Worker.Decision.Admit = false }},
		{"paused", func(s *daemon.Status) { s.Worker.Paused = true }},
		{"draining", func(s *daemon.Status) { s.Worker.ShuttingDown = true }},
		{"stale", func(s *daemon.Status) { s.Worker.LastTick = now.Add(-61 * time.Second) }},
		{"inconsistent", func(s *daemon.Status) { s.Worker.Slots.Free = 3 }},
		{"inconsistent", func(s *daemon.Status) { s.Worker.Slots.Used = -1 }},
	} {
		d := core.Decision{Admit: true, Slots: 3}
		w := &dispatch.WorkerStatus{Decision: d, LastTick: now, Slots: dispatch.SlotStatus{Total: 3, Used: 1, Free: 1},
			Sources:   []dispatch.SourceStatus{{Healthy: true, LastOK: now}},
			Executors: []dispatch.ExecutorStatus{{Ready: true, MaxSlots: 2, InUse: 1}},
			Kept:      []dispatch.KeptJob{{Name: "secret build"}}}
		s := daemon.Status{Device: strings.Repeat("secret", 100), Worker: w, Service: "running", Decision: d}
		tc.change(&s)
		got := summarizeStatus(s, now)
		if got.Observed != (s.Worker != nil && s.Service == "running") || (got.Observed && got.Kept != 1) {
			t.Fatalf("lost observations: %+v", got)
		}
		if got.State != tc.state || (got.Free == 1) != (tc.state == "reported") || got.Free > 1 {
			t.Errorf("want %s got %+v", tc.state, got)
		}
		data, _ := json.Marshal(got)
		if len(data) > 175 || strings.Contains(string(data), "secret") {
			t.Fatalf("unexpected projection: %s", data)
		}
		if got.State == "reported" {
			if string(data) != `{"state":"reported","free":1,"running":0,"kept":1,"problems":0,"warnings":0,"worker_observed":true}` {
				t.Fatalf("unexpected wire format %s", data)
			}
			full, _ := json.Marshal(s)
			if len(data) >= len(full) {
				t.Fatal("status did not shrink")
			}
			t.Logf("fixture bytes: %d full, %d lite", len(full), len(data))
		}
	}
}

func TestLiteStatusAndExplicitSkill(t *testing.T) {
	f := newFixture(t)
	if code := f.run("", "status", "--lite", "--json"); code != ExitNotSetUp || strings.Contains(f.stdout.String(), "sudo") {
		t.Fatalf("unconfigured %d %s", code, f.stdout.String())
	}
	f.setUp("--repo", "a/b")
	for _, args := range [][]string{{"status", "--lite"}, {"status", "--lite", "--json", "--watch"}} {
		if code := f.run("", args...); code != ExitUsage {
			t.Fatal(args, code)
		}
	}
	if f.run("", "status", "--lite", "--json") != ExitOK || f.jsonObject(nil)["state"] != "unavailable" {
		t.Fatal(f.stdout.String())
	}
	dest := t.TempDir()
	path := filepath.Join(dest, "tentmaker-lite", "SKILL.md")
	if f.run("", "skills", "install", "--dir", dest, "--json") != ExitOK {
		t.Fatal(f.stdout.String())
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("default install changed")
	}
	if f.run("", "skills", "install", "--dir", dest, "--skill", "tentmaker-lite", "--json") != ExitOK {
		t.Fatal(f.stdout.String())
	}
	if data, err := os.ReadFile(path); err != nil || !strings.Contains(string(data), "status --lite --json") {
		t.Fatal("missing guide", err)
	}
}
