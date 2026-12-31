package dispatch

import (
	"testing"
	"time"

	"github.com/Students-of-Local/tentmaker/internal/core"
	fakeexec "github.com/Students-of-Local/tentmaker/internal/executor/fake"
)

func TestRefillOnCompletionTick(t *testing.T) {
	for _, state := range []string{"completed", "busy", "unknown", "paused", "draining", "evicting"} {
		t.Run(state, func(t *testing.T) {
			r := newRig(t, runnerRepo(repoApp))
			w := r.addWorkerWith("alpha", 1, 1)
			s := &source{inner: r.broker}
			w.sources = []core.WorkSource{s}
			r.addJob(repoApp)
			r.tick()
			name := started(w.ex)[0]
			r.run(2*time.Second, 2*time.Second)
			if _, ok := r.forge.TakeAny(name); !ok {
				t.Fatal("first runner did not take its job")
			}
			r.addJob(repoApp)
			r.run(10*time.Second, 2*time.Second)
			if s.last().Free != 0 || len(started(w.ex)) != 1 {
				t.Fatal("full worker took a second job")
			}
			switch state {
			case "unknown":
				w.ex.SetStateErr(name, errBoom)
			case "busy":
			default:
				r.forge.Finish(name)
				w.ex.Exit(name)
				switch state {
				case "paused":
					w.w.Pause("test")
				case "draining":
					w.budget.set(core.Decision{Slots: 1})
				case "evicting":
					w.budget.set(core.Decision{Slots: 1, Evict: true})
				}
			}
			r.clk.Add(2 * time.Second)
			r.tick()
			if state == "completed" {
				if !w.w.Status().Decision.Full || w.budget.running() != 1 {
					t.Fatal("expected a full budget sample before collection")
				}
				if got := s.last().Free; got != 1 {
					t.Fatalf("reported %d free slots on completion tick, want 1", got)
				}
				if got := len(started(w.ex)); got != 2 {
					t.Fatalf("got %d starts, want replacement on completion tick", got)
				}
			} else if s.last().Free != 0 || len(started(w.ex)) != 1 {
				t.Fatal("ineligible worker offered capacity")
			}
			if v := w.ex.Violations(); len(v) != 0 {
				t.Fatal(v)
			}
		})
	}
}

func TestRefillKeepsExecutorLimits(t *testing.T) {
	r := newRig(t, runnerRepo(repoApp))
	w := r.addWorkerWith("alpha", 2, 1)
	other := fakeexec.New("second", 1, core.Platform{OS: "darwin", Arch: "arm64"})
	w.w.execs = append(w.w.execs, &execInfo{ex: other, name: other.Name()})
	s := &source{inner: r.broker}
	w.sources = []core.WorkSource{s}
	r.addJob(repoApp)
	r.addJob(repoApp, func(j *core.Job) { j.Labels = []string{"self-hosted", "tentmaker", "macOS", "ARM64"} })
	r.tick()
	if len(started(w.ex)) != 1 || len(started(other)) != 1 {
		t.Fatal("expected both executors to start")
	}
	name := started(w.ex)[0]
	r.run(2*time.Second, 2*time.Second)
	if _, ok := r.forge.TakeAny(name); !ok {
		t.Fatal("first runner did not take its job")
	}
	r.run(8*time.Second, 2*time.Second)
	r.forge.Finish(name)
	w.ex.Exit(name)
	r.clk.Add(2 * time.Second)
	r.tick()
	req := s.last()
	if !w.w.Status().Decision.Full || req.Free != 1 || len(req.Platforms) != 1 || req.Platforms[0] != linuxX64 {
		t.Fatalf("completion tick offered %d slots on %v, want only one Linux slot", req.Free, req.Platforms)
	}
}
