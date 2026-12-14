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

type inconsistentList struct {
	*fakeforge.Forge
	observed core.Job
}

func (f inconsistentList) RunningJobs(context.Context, string) ([]core.Job, error) {
	return []core.Job{f.observed}, nil
}

// The job disappeared from a successful queue poll before any monitor
// saw it running. The grant was for a different job, now on another runner.
func TestRecoverMissedGitHubJob(t *testing.T) {
	t.Parallel()
	for _, tc := range []string{"own", "fork", "lent", "offered", "unassigned", "unseen", "offer conflict", "running conflict", "ID conflict", "no offer name", "no offer ID", "no running name", "no running ID", "changed runner"} {
		t.Run(tc, func(t *testing.T) {
			r := newRig(t, runnerRepo(repoApp))
			r.forge.LikeGitHub(true)
			b := r.broker
			out := &reports{}
			b.o.Reports = out
			w := r.addWorker("alpha", 1)
			offer := r.addJob(repoApp)
			add := func() core.Job {
				return r.addJob(repoApp, func(j *core.Job) { j.FromFork = tc == "fork"; j.RunID = 919 })
			}
			var actual core.Job
			if tc != "unseen" {
				actual = add()
			}
			r.tick()
			name := started(w.ex)[0]
			rec := b.grants[name]
			if rec.Job.ID != offer.ID {
				t.Fatal("test needs the first job offered")
			}
			if tc == "unseen" {
				actual = add()
			}
			if tc == "lent" {
				rec.Lend = core.TrustPublic
			}
			if tc == "offered" {
				actual = offer
			} else {
				offer.RunnerID, offer.RunnerName, offer.Status = 81234, "other", "completed"
				switch tc {
				case "unassigned":
					offer.RunnerID, offer.RunnerName, offer.Status = 0, "", "queued"
				case "no offer name":
					offer.RunnerName = ""
				case "no offer ID":
					offer.RunnerID = 0
				case "changed runner", "no running name", "no running ID":
					other := actual
					other.Status, other.RunnerID, other.RunnerName = "in_progress", 81235, "other"
					if tc == "no running name" {
						other.RunnerName = ""
					}
					if tc == "no running ID" {
						other.RunnerID = 0
					}
					b.o.Forges["github"] = inconsistentList{r.forge, other}
				case "offer conflict":
					offer.RunnerName = name
				case "ID conflict":
					offer.RunnerID = rec.RunnerID
				case "running conflict":
					r.addJob(repoApp, func(j *core.Job) { j.RunnerID = 81235; j.RunnerName = name; j.Status = "in_progress" })
				}
				r.forge.AddJob(offer)
			}
			if err := r.forge.Take(name, actual.ID); err != nil {
				t.Fatal(err)
			}
			r.forge.Finish(name)
			r.forge.SetReport(repoApp, actual.ID, core.JobReport{Conclusion: "success"}, nil)
			b.mu.Lock()
			b.endLocked(rec, r.clk.Now())
			b.mu.Unlock()
			r.clk.Add(identifyTimeout)
			done := make(chan error, 2)
			for range 2 {
				go func() { done <- b.Tick(bg) }()
			}
			for range 2 {
				if err := <-done; err != nil {
					t.Fatal(err)
				}
			}
			got := out.all()
			cancelled := r.forge.Cancelled(repoApp)
			quarantine := r.device("alpha").Quarantined
			if b.grants[name] != nil {
				t.Fatal("unsettled after final verdict")
			}
			switch tc {
			case "fork", "lent":
				if !quarantine || len(got) != 0 || len(cancelled) != 1 || cancelled[0] != actual.RunID || len(b.devices["alpha"].Cleared) != 0 {
					t.Fatalf("refused job: quarantine %v, reports %d, cancellations %v", quarantine, len(got), cancelled)
				}
			case "unseen", "offer conflict", "running conflict", "ID conflict", "no offer name", "no offer ID", "no running name", "no running ID", "changed runner":
				if !quarantine || len(got) != 0 || len(cancelled) != 0 {
					t.Fatal("unknown job must stay quarantined")
				}
			default:
				if quarantine || len(got) != 1 || got[0].JobID != actual.ID || got[0].RunID != actual.RunID || len(cancelled) != 0 || len(b.devices["alpha"].Cleared) != 1 {
					t.Fatalf("actual job %d: quarantine %v, reports %v, cancellations %v", actual.ID, quarantine, got, cancelled)
				}
			}
			reads := 1
			if tc == "no running name" || tc == "no running ID" || tc == "running conflict" {
				reads = 0
			} else if tc == "changed runner" || tc == "own" || tc == "fork" || tc == "lent" || tc == "unassigned" {
				reads++
			}
			if got := r.forge.Calls("JobByID"); got != reads {
				t.Fatalf("job reads %d, want %d", got, reads)
			}
		})
	}
}

type lookupEvidence struct {
	core.Forge
	read func(context.Context, int64) (core.Job, error)
}

func (f lookupEvidence) JobByID(ctx context.Context, _ string, id int64) (core.Job, error) {
	return f.read(ctx, id)
}

func TestCompletedJobProof(t *testing.T) {
	t.Parallel()
	r, _, _, name := startedRunner(t)
	b := r.broker
	g := *b.grants[name]
	repo := b.repoLocked(g.Forge, g.Repo)
	now := r.clk.Now()
	g.Granted = now.Add(-time.Minute)
	job := core.Job{ID: 11, RunID: 456, Forge: g.Forge, Repo: g.Repo, RunnerID: g.RunnerID, RunnerName: name, Status: "completed"}
	for _, tc := range []string{"match", "other", "conflicting name", "conflicting ID", "missing runner", "ambiguous", "error after match", "wrong job", "wrong repo", "wrong forge", "missing run", "not complete"} {
		t.Run(tc, func(t *testing.T) {
			repo.departed = [4]departedJob{{11, now}, {12, now}}
			var first context.Context
			f := lookupEvidence{r.forge, func(ctx context.Context, id int64) (core.Job, error) {
				if !b.mu.TryLock() {
					t.Fatal("mutex held across forge read")
				}
				b.mu.Unlock()
				multi := tc == "other" || tc == "ambiguous" || tc == "error after match"
				if id == 11 {
					first = ctx
					if d, ok := ctx.Deadline(); !ok || time.Until(d) > 2*time.Second {
						t.Fatal("unbounded lookup")
					}
					if multi {
						return job, nil
					}
				} else if first != ctx || id != 12 {
					t.Fatal("lookups must share one deadline")
				}
				j := job
				j.ID = id
				switch tc {
				case "other":
					j.RunnerID++
					j.RunnerName = "unrelated"
				case "conflicting name":
					j.RunnerName = "other"
				case "conflicting ID":
					j.RunnerID++
				case "missing runner":
					j.RunnerID = 0
					j.RunnerName = ""
				case "ambiguous":
				case "error after match":
					return core.Job{}, context.DeadlineExceeded
				case "wrong job":
					j.ID++
				case "wrong repo":
					j.Repo = "other/repo"
				case "wrong forge":
					j.Forge = "another"
				case "missing run":
					j.RunID = 0
				case "not complete":
					j.Status = "queued"
				}
				return j, nil
			}}
			if tc != "other" && tc != "ambiguous" && tc != "error after match" {
				repo.departed[1] = departedJob{}
			}
			got, ok, err := b.completedJob(bg, f, g, now)
			want := tc == "match" || tc == "other"
			if ok != want || (ok && got.ID != 11) || (err != nil) != (tc == "error after match") {
				t.Fatalf("job %d, ok %v, err %v", got.ID, ok, err)
			}
		})
	}
}

func TestCancelledCompletionRead(t *testing.T) {
	r, _, _, name := startedRunner(t)
	b := r.broker
	g := *b.grants[name]
	now := r.clk.Now()
	b.repoLocked(g.Forge, g.Repo).departed = [4]departedJob{{99, now}}
	ctx, cancel := context.WithCancel(bg)
	defer cancel()
	f := lookupEvidence{r.forge, func(context.Context, int64) (core.Job, error) {
		cancel()
		return core.Job{Forge: g.Forge, Repo: g.Repo, ID: 99, RunID: 1, RunnerID: g.RunnerID, RunnerName: name, Status: "completed"}, nil
	}}
	if _, ok, err := b.completedJob(ctx, f, g, now); ok || err != context.Canceled {
		t.Fatal("accepted a result after cancellation")
	}
}

func TestDepartedJobLimits(t *testing.T) {
	t.Parallel()
	r, _, _, name := startedRunner(t)
	b := r.broker
	g := *b.grants[name]
	repo := b.repoLocked(g.Forge, g.Repo)
	now := r.clk.Now()
	repo.queued = nil
	for _, id := range []int64{10, 11, 12, 13, 14, 13} {
		repo.queued = append(repo.queued, core.Job{ID: id})
	}
	repo.rememberDepartures(nil, now)
	if got := repo.departed; got != [4]departedJob{{13, now}, {14, now}, {12, now}, {11, now}} {
		t.Fatalf("departure order %v", got)
	}
	var reads []int64
	f := lookupEvidence{r.forge, func(ctx context.Context, id int64) (core.Job, error) {
		reads = append(reads, id)
		return core.Job{ID: id, RunID: id, Forge: g.Forge, Repo: g.Repo, RunnerID: g.RunnerID + 1, RunnerName: "other", Status: "completed"}, nil
	}}
	b.completedJob(bg, f, g, now)
	if len(reads) != 4 {
		t.Fatalf("reads %v", reads)
	}
	for _, tc := range []struct {
		grant, age time.Duration
		want       int
	}{
		{time.Minute, time.Minute + 1, 0}, {time.Minute, time.Minute, 1}, {time.Minute, time.Minute - 1, 1},
		{3 * time.Minute, 2*time.Minute - 1, 1}, {3 * time.Minute, 2 * time.Minute, 0}, {3 * time.Minute, 2*time.Minute + 1, 0},
		{time.Minute, -1, 0}, {time.Minute, 0, 1},
	} {
		reads = nil
		g.Granted = now.Add(-tc.grant)
		repo.departed = [4]departedJob{{42, now.Add(-tc.age)}, {g.Job.ID, now}}
		b.completedJob(bg, f, g, now)
		if len(reads) != tc.want {
			t.Fatalf("grant age %v hint age %v: reads %v", tc.grant, tc.age, reads)
		}
	}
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
