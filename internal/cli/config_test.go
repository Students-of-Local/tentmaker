package cli

import (
	"strings"
	"testing"

	"github.com/Students-of-Local/tentmaker/internal/config"
)

func TestConfigListGetSet(t *testing.T) {
	f := newFixture(t)
	f.setUp("--memory", "8GiB", "--boost-memory", "16GiB")
	f.serveControl()
	runJSON := func(args ...string) map[string]any {
		t.Helper()
		full := append(args, "--json")
		if c := f.run("", full...); c != ExitOK {
			t.Fatalf("%v: exit %d: %s %s", full, c, f.stdout, f.stderr)
		}
		return f.jsonObject(full)
	}

	// Non-root can list and get.
	f.isRoot.Store(false)
	out := runJSON("config", "list")
	items := out["items"].(map[string]any)
	if items["job.memory"] == "" || items["cache_max"] == "" {
		t.Fatalf("config list missing keys: %v", items)
	}
	if got := runJSON("config", "get", "job.memory"); got["value"] != "2GiB" {
		t.Fatalf("config get job.memory = %v, want 2GiB", got)
	}

	// Non-root cannot set.
	if c := f.run("", "config", "set", "job.memory", "4GiB"); c != ExitRoot {
		t.Fatalf("non-root config set: exit %d, want %d", c, ExitRoot)
	}

	// Root can set, validates, saves atomically, and reloads the daemon.
	f.isRoot.Store(true)
	if res := runJSON("config", "set", "job.memory", "4GiB"); res["value"] != "4GiB" {
		t.Fatalf("config set job.memory = %v", res)
	}
	if c := f.config(); c.Job.Memory != 4*config.GiB {
		t.Fatalf("saved job.memory = %v, want 4GiB", c.Job.Memory)
	}
	if f.daemon.reloads != 1 {
		t.Fatalf("reloads = %d, want 1", f.daemon.reloads)
	}

	// Setting guards.allow_lan includes the firewall-setup reminder.
	lan := runJSON("config", "set", "guards.allow_lan", "true")
	if !strings.Contains(lan["note"].(string), "tentmaker setup") {
		t.Fatalf("allow_lan note = %q, want setup hint", lan["note"])
	}

	// List values parse comma-separated items and clear on "".
	runJSON("config", "set", "sandbox.users", "alice,bob")
	if got := strings.Join(f.config().Sandbox.Users, ","); got != "alice,bob" {
		t.Fatalf("sandbox.users = %q, want alice,bob", got)
	}
	runJSON("config", "set", "sandbox.users", "")
	if len(f.config().Sandbox.Users) != 0 {
		t.Fatalf("sandbox.users not cleared: %v", f.config().Sandbox.Users)
	}

	// Invalid key, bad value, or over-budget value fails without mutating config.
	if c := f.run("", "config", "set", "no.such.key", "1"); c != ExitUsage {
		t.Fatalf("unknown key: exit %d, want %d", c, ExitUsage)
	}
	if c := f.run("", "config", "set", "job.memory", "not-a-size"); c != ExitUsage {
		t.Fatalf("bad size: exit %d, want %d", c, ExitUsage)
	}
	if c := f.run("", "config", "set", "job.memory", "32GiB"); c != ExitFailed {
		t.Fatalf("over-budget job.memory: exit %d, want %d", c, ExitFailed)
	}
	if c := f.config(); c.Job.Memory != 4*config.GiB {
		t.Fatalf("invalid set mutated config: %v", c.Job.Memory)
	}
}

func TestSetupJobCacheAndSandboxUserFlags(t *testing.T) {
	f := newFixture(t)
	f.setUp("--memory", "8GiB", "--boost-memory", "16GiB",
		"--job-memory", "4GiB", "--job-cpus", "4",
		"--cache-max", "40GiB", "--sandbox-user", "alice", "--sandbox-user", "bob", "--sandbox-user", "alice")
	c := f.config()
	if c.Job.Memory != 4*config.GiB || c.Job.CPUs != 4 {
		t.Fatalf("job = %+v, want 4GiB / 4 CPUs", c.Job)
	}
	if c.CacheMax != 40*config.GiB {
		t.Fatalf("cache_max = %v, want 40GiB", c.CacheMax)
	}
	if got := strings.Join(c.Sandbox.Users, ","); got != "alice,bob" {
		t.Fatalf("sandbox.users = %q, want alice,bob", got)
	}
}
