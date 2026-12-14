package dispatch

import (
	"context"
	"testing"
	"time"

	"github.com/Students-of-Local/tentmaker/internal/core"
	fakeforge "github.com/Students-of-Local/tentmaker/internal/forge/fake"
)

// TestRunnerModeLikeGitHub runs the broker's runner-mode tests again
// against a fake forge that behaves like GitHub: Runner never says which job
// a busy runner has, and only the jobs name the runner that took them. The
// default fake reports the job, which once hid that every real GitHub job
// was stopped or quarantined its device (review r1 partA first-F1, sol-F1).
func TestRunnerModeLikeGitHub(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		fn   func(*testing.T)
	}{
		{"HappyPath", TestRunnerModeHappyPath},
		{"TwoWorkersOneJobGetOneRunner", TestTwoWorkersOneJobGetOneRunner},
		{"IdleRunnerCountsAgainstDemand", TestIdleRunnerCountsAgainstDemand},
		{"TwoBrokersRaceWithClaimer", TestTwoBrokersRaceWithClaimer},
		{"ForkJobStolenByOurRunner", TestForkJobStolenByOurRunner},
		{"UnidentifiedBusyRunnerStoppedAfter30s", TestUnidentifiedBusyRunnerStoppedAfter30s},
		{"IdleRunnerRemovedAfterTTL", TestIdleRunnerRemovedAfterTTL},
		{"QuarantineAndRecovery", TestQuarantineAndRecovery},
		{"BudgetDownshiftDrains", TestBudgetDownshiftDrains},
		{"EvictStopsEverything", TestEvictStopsEverything},
		{"StartFailureBackoffThenClose", TestStartFailureBackoffThenClose},
		{"ExecutorMaxSlotsRespected", TestExecutorMaxSlotsRespected},
		{"DaemonRestartMidJob", TestDaemonRestartMidJob},
		{"ForgeErrorOnOneRepoDoesNotStopOthers", TestForgeErrorOnOneRepoDoesNotStopOthers},
		{"PollBacksOffWhenIdle", TestPollBacksOffWhenIdle},
		{"RefusedJobsAndRepos", TestRefusedJobsAndRepos},
		{"PauseAndResume", TestPauseAndResume},
		{"UnknownStateCountsAsRunning", TestUnknownStateCountsAsRunning},
		{"SilentWorkerLosesItsRunners", TestSilentWorkerLosesItsRunners},
		{"ShutdownLeavesBusyRunnersAndDropsIdleOnes", TestShutdownLeavesBusyRunnersAndDropsIdleOnes},
		{"FailingSourceDoesNotStopTheNext", TestFailingSourceDoesNotStopTheNext},
		{"ConcurrentWorkNeverOverServes", TestConcurrentWorkNeverOverServes},
	}
	for _, tc := range tests {
		t.Run(tc.name, tc.fn)
	}
}

// startedRunner grants and starts one runner for one job on a GitHub-like
// forge and returns the worker, the job and the runner's name.
func startedRunner(t *testing.T) (*rig, *wrig, core.Job, string) {
	t.Helper()
	r := newRig(t, runnerRepo(repoApp))
	r.forge.LikeGitHub(true)
	w := r.addWorker("alpha", 1)
	j := r.addJob(repoApp)
	r.tick()
	names := started(w.ex)
	if len(names) != 1 {
		t.Fatalf("starts = %v, want one", names)
	}
	r.run(2*time.Second, 2*time.Second)
	if g := r.grantFor(names[0]); g.Started.IsZero() {
		t.Fatalf("broker never saw the runner running: %+v", g)
	}
	return r, w, j, names[0]
}

// A job shorter than 30 s, seen busy once, settles with no stop and no
// quarantine.
func TestShortJobLikeGitHubSettles(t *testing.T) {
	t.Parallel()
	r, w, j, name := startedRunner(t)
	if err := r.forge.Take(name, j.ID); err != nil {
		t.Fatal(err)
	}
	r.run(6*time.Second, 2*time.Second)
	if g := r.grantFor(name); g.TookJob != j.ID {
		t.Fatalf("runner's job not identified: %+v", g)
	}
	r.forge.Finish(name)
	w.ex.Exit(name)
	r.run(10*time.Second, 2*time.Second)
	if called(w.ex, "Stop", name) {
		t.Fatalf("a short job's runner was stopped")
	}
	if d := r.device("alpha"); d.Quarantined {
		t.Fatalf("device quarantined after a short job: %+v", d)
	}
	if n := len(r.broker.Status().Runners); n != 0 {
		t.Fatalf("broker still tracks %d runners", n)
	}
}

// A job that starts and ends between two monitor passes is never seen busy.
// The runner is gone; the job it was granted for names it, so it settles.
func TestUnseenJobLikeGitHubSettles(t *testing.T) {
	t.Parallel()
	r, w, j, name := startedRunner(t)
	if err := r.forge.Take(name, j.ID); err != nil {
		t.Fatal(err)
	}
	r.forge.Finish(name)
	w.ex.Exit(name)
	r.run(40*time.Second, 2*time.Second)
	if d := r.device("alpha"); d.Quarantined {
		t.Fatalf("device quarantined after an unseen job its grant names: %+v", d)
	}
	if n := len(r.broker.Status().Runners); n != 0 {
		t.Fatalf("broker still tracks %d runners", n)
	}
}

// A runner that ran some other job, never seen, still fails closed.
func TestUnseenOtherJobLikeGitHubQuarantines(t *testing.T) {
	t.Parallel()
	r, w, _, name := startedRunner(t)
	other := r.addJob(repoApp, func(j *core.Job) { j.Name = "other" })
	if err := r.forge.Take(name, other.ID); err != nil {
		t.Fatal(err)
	}
	r.forge.Finish(name)
	w.ex.Exit(name)
	r.run(40*time.Second, 2*time.Second)
	if d := r.device("alpha"); !d.Quarantined {
		t.Fatalf("device not quarantined after an unidentified job: %+v", d)
	}
}

// End the worker after the forge takes its snapshot but before the broker
// receives it. No sleep or scheduler luck is needed to hit this ordering.
type endDuringRead struct {
	*fakeforge.Forge
	end func()
}

func (f endDuringRead) RunningJobs(ctx context.Context, repo string) ([]core.Job, error) {
	jobs, err := f.Forge.RunningJobs(ctx, repo)
	f.end()
	return jobs, err
}

func TestWorkerEndsDuringIdentification(t *testing.T) {
	t.Parallel()
	for _, tc := range []string{"allowed", "fork", "replaced"} {
		t.Run(tc, func(t *testing.T) {
			r, _, offered, name := startedRunner(t)
			actual := r.addJob(repoApp, func(j *core.Job) { j.RunID = 777; j.Event = "push"; j.FromFork = tc == "fork" })
			if err := r.forge.Take(name, actual.ID); err != nil {
				t.Fatal(err)
			}
			b := r.broker
			b.o.Reports = &reports{}
			rec := b.grants[name]
			replacement := *rec
			now := r.clk.Now().Add(monitorEvery)
			ended := now.Add(time.Second)
			f := endDuringRead{r.forge, func() {
				r.forge.Finish(name)
				b.mu.Lock()
				defer b.mu.Unlock()
				b.endLocked(rec, ended)
				if tc == "replaced" {
					b.grants[name] = &replacement
				}
			}}
			before := r.forge.Calls(fakeforge.MRunner)
			b.watch(bg, f, rec, *rec, now)
			if !rec.Ended || offered.ID == actual.ID {
				t.Fatal("did not overlap completion with identification of a different job")
			}
			if tc == "replaced" {
				if b.grants[name] != &replacement || replacement.Identified || len(b.reports) != 0 || len(b.devices["alpha"].Cleared) != 0 {
					t.Fatal("late result affected a replacement grant")
				}
				return
			}
			b.monitor(bg, ended.Add(identifyTimeout))
			if b.grants[name] != nil {
				t.Fatal("ended grant still present")
			}
			if tc == "fork" {
				if got := r.forge.Cancelled(repoApp); len(got) != 1 || got[0] != actual.RunID || !r.device("alpha").Quarantined || len(b.reports) != 0 || len(b.devices["alpha"].Cleared) != 0 {
					t.Fatalf("fork was not isolated, cancellations %v", got)
				}
				return
			}
			if r.device("alpha").Quarantined || r.forge.Calls(fakeforge.MRunner)-before != 1 {
				t.Fatal("broker rechecked or quarantined a runner after identifying its job")
			}
			if len(b.reports) != 1 || b.reports[0].rep.JobID != actual.ID || b.reports[0].rep.RunID != actual.RunID || !b.reports[0].rep.EndedAt.Equal(ended) {
				t.Fatalf("want exactly one report for actual job %d at worker end", actual.ID)
			}
			if got := b.devices["alpha"].Cleared; len(got) != 1 || got[0].Name != name {
				t.Fatalf("unexpected clearances %v", got)
			}
		})
	}
}

type inspectDeletion struct {
	*fakeforge.Forge
	beforeDelete func()
}

func (f inspectDeletion) DeleteRunner(ctx context.Context, repo string, id int64) error {
	f.beforeDelete()
	return f.Forge.DeleteRunner(ctx, repo, id)
}

func TestVerdictKeepsGrantThroughRunnerCleanup(t *testing.T) {
	t.Parallel()
	r, _, job, name := startedRunner(t)
	if err := r.forge.Take(name, job.ID); err != nil {
		t.Fatal(err)
	}
	b := r.broker
	b.o.Reports = &reports{}
	rec := b.grants[name]
	now := r.clk.Now()
	b.mu.Lock()
	b.endLocked(rec, now)
	b.mu.Unlock()
	deletes := 0
	f := inspectDeletion{r.forge, func() {
		deletes++
		if b.grants[name] != rec || !rec.Settled || len(b.reports) != 0 || len(b.devices["alpha"].Cleared) != 0 {
			t.Fatal("verdict must finish runner cleanup before releasing the grant")
		}
	}}
	b.verdict(bg, f, rec, *rec, now)
	if deletes != 1 || b.grants[name] != nil || len(b.reports) != 1 || b.reports[0].rep.JobID != job.ID || len(b.devices["alpha"].Cleared) != 1 {
		t.Fatal("verdict did not finish the identified runner exactly once")
	}
}
