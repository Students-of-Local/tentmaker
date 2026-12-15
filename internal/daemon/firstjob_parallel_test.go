package daemon

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Students-of-Local/tentmaker/internal/config"
	"github.com/Students-of-Local/tentmaker/internal/core"
	fakeforge "github.com/Students-of-Local/tentmaker/internal/forge/fake"
)

type slowReporter struct {
	*fakeforge.Forge
	calls, active, peak atomic.Int32
}

func (f *slowReporter) FirstJob(ctx context.Context, repo string) (core.FirstJob, error) {
	f.calls.Add(1)
	n := f.active.Add(1)
	defer f.active.Add(-1)
	for p := f.peak.Load(); n > p && !f.peak.CompareAndSwap(p, n); p = f.peak.Load() {
	}
	delay := 2 * time.Second
	if repo == "org/r1" {
		delay = time.Second
	}
	select {
	case <-ctx.Done():
		return core.FirstJob{}, ctx.Err()
	case <-time.After(delay):
	}
	switch repo {
	case "org/r0":
		return core.FirstJob{Queued: 1, OldestQueued: time.Now().Add(-FirstJobGrace + time.Second)}, nil
	case "org/r1":
		return core.FirstJob{}, errors.New("request failed")
	case "org/r2":
		return core.FirstJob{Queued: 1, OldestQueued: time.Now().Add(-time.Hour)}, nil
	}
	return core.FirstJob{Online: []string{"tm-box"}}, nil
}

func reporterInput(f *slowReporter) DoctorInput {
	in := DoctorInput{Forges: Forges{Forges: map[string]core.Forge{"github": f}}}
	for i := range 11 {
		in.Config.Repos = append(in.Config.Repos, config.Repo{Name: fmt.Sprintf("org/r%d", i)})
	}
	in.Config.Repos = append(in.Config.Repos, config.Repo{Name: "org/other", Mode: "checks"}, config.Repo{Name: "org/other", Forge: "gitlab"})
	return in
}

func TestFirstJobWithinDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := &slowReporter{Forge: fakeforge.New("github", nil)}
		start := time.Now()
		got := checkFirstJob(t.Context(), reporterInput(f))
		t.Logf("11 repository checks in %s of virtual time, peak %d", time.Since(start), f.peak.Load())
		if elapsed := time.Since(start); elapsed >= CheckTimeout || f.calls.Load() != 11 || f.peak.Load() > 4 || len(got) != 11 {
			t.Fatalf("took %s for %d calls, peak %d, %d findings", elapsed, f.calls.Load(), f.peak.Load(), len(got))
		}
		for i, r := range got {
			want := OK
			// The first snapshot was one second inside the grace period.
			// A slower peer must not turn that warning into a failure.
			if i == 0 || i == 1 {
				want = Warn
			}
			if i == 2 {
				want = Fail
			}
			if !strings.HasPrefix(r.What, fmt.Sprintf("org/r%d:", i)) || r.Status != want {
				t.Errorf("finding %d: %+v", i, r)
			}
		}
	})
}

func TestFirstJobCancelStopsQueuedReads(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := &slowReporter{Forge: fakeforge.New("github", nil)}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		var got []Finding
		go func() { got = checkFirstJob(ctx, reporterInput(f)) }()
		synctest.Wait()
		cancel()
		synctest.Wait()
		if n := f.calls.Load(); n > 4 || n == 0 || f.active.Load() != 0 || len(got) != 11 {
			t.Fatalf("calls=%d active=%d findings=%d", n, f.active.Load(), len(got))
		}
		for _, r := range got {
			if r.Status != Warn || !strings.Contains(r.What, "context canceled") {
				t.Errorf("canceled: %+v", r)
			}
		}
	})
}
