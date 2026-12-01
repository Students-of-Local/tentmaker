package dispatch

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/baney75/tentmaker/internal/core"
	fakeexec "github.com/baney75/tentmaker/internal/executor/fake"
)

// copyLog is the worker's log of name's copy promoted (why "") or
// discarded with why.
func copyLog(name, why string) string {
	if why == "" {
		return `"cache copy promoted","worker":"alpha","component":"worker","runner":"` + name + `","repo":"` + repoPub + `"`
	}
	return `"cache copy discarded","worker":"alpha","component":"worker","runner":"` + name + `","repo":"` + repoPub + `","why":"` + why + `"`
}

// copyPair starts two copy jobs of repoPub on a copy worker; the first
// takes its job and is vouched for.
func copyPair(t *testing.T) (r *rig, wr *wrig, a, b string) {
	r = copyRig(t)
	wr = copyWorker(r, nil)
	r.addJob(repoPub)
	r.addJob(repoPub)
	r.tick()
	if names := started(wr.ex); len(names) != 2 {
		t.Fatalf("starts %v", names)
	}
	a, b = started(wr.ex)[0], started(wr.ex)[1]
	r.take(a)
	r.run(6*time.Second, time.Second)
	return r, wr, a, b
}

func (r *rig) take(name string) {
	if err := r.forge.Take(name, r.grantFor(name).JobID); err != nil {
		r.t.Fatal(err)
	}
}

// A job's copy waits for the broker's word on every runner that started on
// the device since the last reset: promoted once its sibling is vouched for
// (Trusted, or Cleared after the forge proved it unused); discarded at once
// when the sibling took a fork's job or the device is quarantined, and at
// the deadline when no word came. Two vouched copies are both promoted, the
// last one last. Test cases 7 to 10 of the copy spec.
func TestCopyWaitsForSiblingVerdict(t *testing.T) {
	for _, tc := range []struct {
		sibling string // what sibling B does once A ended
		late    bool   // A ends after a minute, so B is removed idle before A's deadline
		why     string // A's discard, "" for a promotion
	}{
		{"trusted", false, ""},
		{"idle removed", true, ""},
		{"fork", false, "runner B took a job the broker did not vouch for"},
		{"unidentified", false, "the device was quarantined"},
		{"silent", false, "runners beside it were not vouched for within 60 s: B"},
	} {
		t.Run(tc.sibling, func(t *testing.T) {
			r, wr, a, b := copyPair(t)
			if tc.late {
				r.run(time.Minute, time.Second)
			}
			r.forge.Finish(a)
			wr.ex.Exit(a)
			r.run(time.Second, time.Second)
			if _, ok := wr.ex.Settled(a); ok {
				t.Fatal("A's copy settled before B's verdict")
			}
			switch tc.sibling {
			case "trusted":
				r.take(b)
			case "fork":
				fork := r.addJob(repoPub, func(j *core.Job) { j.FromFork, j.Event = true, core.EventPullRequest })
				if err := r.forge.Take(b, fork.ID); err != nil {
					t.Fatal(err)
				}
			case "unidentified":
				r.forge.HideJob(b, true)
				r.take(b)
			case "idle removed":
				r.forge.SetOnline(b, true)
				r.forge.SetJobStatus(repoPub, r.grantFor(b).JobID, "in_progress")
			}
			for i := 0; i < 90; i++ {
				if _, ok := wr.ex.Settled(a); ok {
					break
				}
				r.run(time.Second, time.Second)
			}
			why := strings.ReplaceAll(tc.why, "B", b)
			if promote, ok := wr.ex.Settled(a); !ok || promote != (why == "") || !strings.Contains(r.logs.String(), copyLog(a, why)) {
				t.Fatalf("A settled %v promote %v, want why %q:\n%s", ok, promote, why, r.logs)
			}
			if tc.sibling == "trusted" {
				r.forge.Finish(b)
				wr.ex.Exit(b)
				r.run(time.Second, time.Second)
				logs := r.logs.String()
				if pa, pb := strings.Index(logs, copyLog(a, "")), strings.Index(logs, copyLog(b, "")); pb < pa {
					t.Fatalf("B promoted at %d, A at %d: want B after A", pb, pa)
				}
			}
		})
	}
}

// A daemon restart keeps the exposure set and pending copies but forgets
// every vouch, so only the broker's fresh word promotes, here for a runner
// that ended before the broker saw its job; the reset waits for pending
// copies. Test cases 9 and 14 of the copy spec.
func TestCopySurvivesWorkerRestart(t *testing.T) {
	r, wr, a, b := copyPair(t)
	vouched := func(n string) bool {
		wr.w.mu.Lock()
		defer wr.w.mu.Unlock()
		return wr.w.st.Exposed[r.broker.Name()+"\x00"+n]
	}
	if !vouched(a) || vouched(b) {
		t.Fatalf("A vouched %v, B %v", vouched(a), vouched(b))
	}
	wr.w = r.newWorker(wr)
	if vouched(a) {
		t.Fatal("A's vouch survived the restart")
	}
	r.run(time.Second, time.Second)
	if !vouched(a) {
		t.Fatal("A not vouched again while it runs")
	}
	r.take(b)
	for _, n := range []string{a, b} {
		r.forge.Finish(n)
		wr.ex.Exit(n)
	}
	r.run(time.Second, time.Second)
	wr.w.mu.Lock()
	pending := len(wr.w.st.Copies)
	wr.w.mu.Unlock()
	if pending != 2 {
		t.Fatalf("%d copies pending, want both waiting for B's verdict", pending)
	}
	wr.w = r.newWorker(wr)
	resets := wr.ex.Resets()
	r.run(time.Second, time.Second)
	for _, n := range []string{a, b} {
		if promote, ok := wr.ex.Settled(n); !ok || !promote {
			t.Fatalf("%s settled %v promote %v", n, ok, promote)
		}
	}
	if wr.ex.Resets() != resets {
		t.Fatal("the node reset while copies waited for their verdict")
	}
}

// vouchLocked marks only runners already in Exposed, by source and name,
// and a runner the broker doesn't trust taints the epoch's copies.
func TestVouchMarksOnlyExposedRunners(t *testing.T) {
	w := &Worker{}
	w.st.Exposed = map[string]bool{"s\x00a": false, "s\x00b": false, "t\x00c": false}
	w.vouchLocked("s", []core.RunnerJob{{Runner: "a", Trusted: true}, {Runner: "x", Trusted: true}}, []string{"c", "y"})
	w.vouchLocked("t", nil, []string{"b"})
	if want := map[string]bool{"s\x00a": true, "s\x00b": false, "t\x00c": false}; !maps.Equal(w.st.Exposed, want) || w.st.CopyTaint != "" {
		t.Fatalf("exposed %v taint %q", w.st.Exposed, w.st.CopyTaint)
	}
	w.vouchLocked("t", []core.RunnerJob{{Runner: "c"}}, nil)
	if w.st.CopyTaint == "" {
		t.Fatal("an untrusted runner left the epoch's copies untainted")
	}
}

// refusingCopier refuses every promotion, as the store does while the
// repo is busy.
type refusingCopier struct {
	*fakeexec.Executor
	calls int
}

func (c *refusingCopier) SettleCopy(context.Context, string, core.CacheRepo, bool) error {
	c.calls++
	return errors.New("another copy of the repo is being taken")
}

// A promotion the executor refuses is settled all the same: never retried,
// never logged as promoted.
func TestCopyRefusalIsADiscard(t *testing.T) {
	logs := &logBuf{}
	ex := &refusingCopier{Executor: fakeexec.New("fake", 0, linuxX64)}
	w := NewWorker(WorkerOptions{Executors: []core.Executor{ex}, Log: slog.New(slog.NewJSONHandler(logs, nil))})
	w.st.Exposed = map[string]bool{"s\x00a": true}
	w.st.Copies = []*pendingCopy{{Name: "a", Executor: "fake", Forge: "github", Repo: repoPub, Deadline: t0, Exposed: []string{"s\x00a"}}}
	for range 2 {
		w.settleCopies(bg, t0, "")
	}
	if ex.calls != 1 || len(w.st.Copies) != 0 || strings.Contains(logs.String(), "cache copy promoted") ||
		!strings.Contains(logs.String(), "cache copy not settled") {
		t.Fatalf("calls %d, pending %d:\n%s", ex.calls, len(w.st.Copies), logs)
	}
}
