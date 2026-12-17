package dispatch

import (
	"slices"
	"testing"
	"time"

	"github.com/Students-of-Local/tentmaker/internal/config"
	"github.com/Students-of-Local/tentmaker/internal/core"
)

const repoPub = "example-org/pub"

func pubRepo() config.Repo { return config.Repo{Name: repoPub, Mode: "runner", AllowPublic: true} }

// copyRig is a broker with a public repo, whose jobs may get cache copies,
// and a private repo with fork PRs off, whose jobs get the cache itself.
func copyRig(t *testing.T, repos ...config.Repo) *rig {
	t.Helper()
	r := newRig(t, append([]config.Repo{pubRepo(), runnerRepo(repoApp)}, repos...)...)
	r.forge.SetRepo(core.RepoInfo{Repo: repoPub, DefaultBranch: "main", Public: true, ForkPolicy: "approve_all"})
	r.forge.SetRepo(core.RepoInfo{Repo: repoApp, DefaultBranch: "main", ForkPolicy: "off"})
	return r
}

// work sends one request from device dev straight to the broker.
func (r *rig) work(dev string, free int, only *core.CacheRepo, running, ended []string) core.WorkResponse {
	r.t.Helper()
	resp, err := r.broker.Work(bg, core.WorkRequest{Device: dev, Free: free, Labels: WorkerLabels(dev, nil),
		Platforms: []core.Platform{linuxX64}, OnlyRepo: only, Running: running, Ended: ended})
	if err != nil {
		r.t.Fatal(err)
	}
	return resp
}

// offerOf is the one offer for job id, failing the test without one.
func offerOf(t *testing.T, resp core.WorkResponse, id int64) core.WorkOffer {
	t.Helper()
	for _, o := range resp.Offers {
		if o.Job.ID == id {
			return o
		}
	}
	t.Fatalf("no offer for job %d in %+v", id, resp.Offers)
	return core.WorkOffer{}
}

// A private repo with fork PRs off keeps the direct cache: no copy.
func TestPrivateNoForkRepoKeepsDirectMount(t *testing.T) {
	t.Parallel()
	r := copyRig(t)
	j := r.addJob(repoApp)
	if err := r.broker.Tick(bg); err != nil {
		t.Fatal(err)
	}
	if o := offerOf(t, r.work("alpha", 1, nil, nil, nil), j.ID); !o.Cache || o.CacheCopy {
		t.Fatalf("offer Cache %v CacheCopy %v, want the direct cache", o.Cache, o.CacheCopy)
	}
}

// Copy mode is on by default for a repo a fork could reach, and off for a
// repo that sets no_cache_copy and for any lent device.
func TestNoCopyForLentOrOptedOut(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		info  core.RepoInfo
		opt   bool
		lend  string
		cache bool
		copy  bool
	}{
		{"public repo", core.RepoInfo{Public: true, ForkPolicy: "approve_all"}, false, "", false, true},
		{"private repo with fork PRs on", core.RepoInfo{ForkPolicy: "approve_all"}, false, "", false, true},
		{"no_cache_copy", core.RepoInfo{Public: true, ForkPolicy: "approve_all"}, true, "", false, false},
		{"lent trusted", core.RepoInfo{Public: true, ForkPolicy: "approve_all"}, false, core.TrustTrusted, false, false},
		{"lent public", core.RepoInfo{Public: true, ForkPolicy: "approve_all"}, false, core.TrustPublic, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := pubRepo()
			repo.NoCacheCopy = tc.opt
			r := newRig(t, repo)
			tc.info.Repo, tc.info.DefaultBranch = repoPub, "main"
			r.forge.SetRepo(tc.info)
			j := r.addJob(repoPub)
			if err := r.broker.Tick(bg); err != nil {
				t.Fatal(err)
			}
			var o core.WorkOffer
			if tc.lend == "" {
				o = offerOf(t, r.work("alpha", 1, nil, nil, nil), j.ID)
			} else {
				// No lent device is picked a job of this repo, so realize,
				// the last word on an offer, is asked directly.
				r.broker.mu.Lock()
				rec := &grantRec{Name: r.broker.newNameLocked("bob-pc"), Kind: core.KindRunner, Device: "bob-pc",
					Lend: tc.lend, Forge: "github", Repo: repoPub, Job: j, Platform: linuxX64, Labels: j.Labels,
					Granted: r.clk.Now(), pending: true}
				r.broker.grants[rec.Name] = rec
				r.broker.mu.Unlock()
				var ok bool
				if o, ok = r.broker.realize(bg, core.WorkRequest{Device: "bob-pc"}, rec, r.clk.Now()); !ok {
					t.Fatal("realize refused the offer")
				}
			}
			if o.Cache != tc.cache || o.CacheCopy != tc.copy {
				t.Fatalf("offer Cache %v CacheCopy %v, want %v %v", o.Cache, o.CacheCopy, tc.cache, tc.copy)
			}
		})
	}
}

// Under a copy hold the device gets only the held repo's copy-eligible
// jobs: no direct job of it, no other repo's job and no check job. Under a
// plain hold, copy jobs wait.
func TestBrokerOffersOnlyCopyJobsUnderCopyHold(t *testing.T) {
	t.Parallel()
	pub := &core.CacheRepo{Forge: "github", Repo: repoPub, Copy: true}
	app := &core.CacheRepo{Forge: "github", Repo: repoApp}
	appCopy := &core.CacheRepo{Forge: "github", Repo: repoApp, Copy: true}
	site := &core.CacheRepo{Forge: "github", Repo: repoSite, Copy: true}
	for _, tc := range []struct {
		name  string
		only  *core.CacheRepo
		want  string // repo of the one offer, "" for none
		copy  bool
		drain bool
	}{
		{"copy hold of a copy repo", pub, repoPub, true, true},
		{"plain hold of a cache-safe repo", app, repoApp, false, true},
		{"copy hold of a cache-safe repo", appCopy, "", false, false},
		{"copy hold of a checks repo", site, "", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := copyRig(t, checksRepo(repoSite))
			r.forge.SetFile(repoSite, sha1, ciWorkflow, []byte("test\n"))
			r.forge.SetCommits(repoSite, []core.Commit{{SHA: sha1, Ref: "main", Author: "example-org"}})
			r.addJob(repoPub)
			r.addJob(repoApp)
			if err := r.broker.Tick(bg); err != nil {
				t.Fatal(err)
			}
			resp := r.work("alpha", 4, tc.only, nil, nil)
			if tc.want == "" {
				if len(resp.Offers) != 0 {
					t.Fatalf("offers %+v, want none", resp.Offers)
				}
				return
			}
			if len(resp.Offers) != 1 {
				t.Fatalf("offers %+v, want one of %s", resp.Offers, tc.want)
			}
			o := resp.Offers[0]
			if o.Job.Repo != tc.want || o.CacheCopy != tc.copy || o.Cache == tc.copy || o.Drain != tc.drain {
				t.Fatalf("offer %s Cache %v CacheCopy %v Drain %v, want %s copy %v drain %v",
					o.Job.Repo, o.Cache, o.CacheCopy, o.Drain, tc.want, tc.copy, tc.drain)
			}
		})
	}
}

// A runner that ended before the broker saw its job is cleared once the
// verdict identifies a job of its own repo; a running one is confirmed
// Trusted. A fork's job is neither. Cleared is resent for 10 minutes, also
// after a broker restart.
func TestEndedRunnerClearedAfterVerdict(t *testing.T) {
	t.Parallel()
	r := copyRig(t)
	ja, jb, jc := r.addJob(repoPub), r.addJob(repoPub), r.addJob(repoPub)
	if err := r.broker.Tick(bg); err != nil {
		t.Fatal(err)
	}
	resp := r.work("alpha", 3, nil, nil, nil)
	a, b, c := offerOf(t, resp, ja.ID).Grant.RunnerName, offerOf(t, resp, jb.ID).Grant.RunnerName, offerOf(t, resp, jc.ID).Grant.RunnerName
	r.work("alpha", 0, nil, []string{a, b, c}, nil)
	fork := r.addJob(repoPub, func(j *core.Job) { j.FromFork, j.Event = true, core.EventPullRequest })
	for name, id := range map[string]int64{a: ja.ID, b: fork.ID, c: jc.ID} {
		if err := r.forge.Take(name, id); err != nil {
			t.Fatal(err)
		}
	}
	r.work("alpha", 0, nil, []string{b, c}, []string{a})
	r.clk.Add(time.Second)
	if err := r.broker.Tick(bg); err != nil {
		t.Fatal(err)
	}
	resp = r.work("alpha", 0, nil, []string{b, c}, nil)
	trusted := map[string]bool{}
	for _, cf := range resp.Confirm {
		trusted[cf.Runner] = cf.Trusted
	}
	if len(resp.Confirm) != 2 || trusted[b] || !trusted[c] {
		t.Fatalf("confirm %+v, want %s untrusted (fork) and %s trusted", resp.Confirm, b, c)
	}
	if !slices.Equal(resp.Cleared, []string{a}) {
		t.Fatalf("cleared %v, want only %s", resp.Cleared, a)
	}
	resp = r.work("alpha", 0, nil, nil, []string{b, c})
	if !slices.Equal(resp.Cleared, []string{a, c}) {
		t.Fatalf("cleared %v, want %s and %s, never the fork's %s", resp.Cleared, a, c, b)
	}

	r.clk.Add(clearedKeep - 2*time.Second)
	r.broker = r.newBroker(r.cfg, r.bdir, nil)
	if got := r.work("alpha", 0, nil, nil, nil).Cleared; !slices.Equal(got, []string{a, c}) {
		t.Fatalf("cleared after a broker restart %v, want %s and %s", got, a, c)
	}
	r.clk.Add(2 * time.Second)
	if got := r.work("alpha", 0, nil, nil, nil).Cleared; len(got) != 0 {
		t.Fatalf("cleared %v after %v, want none", got, clearedKeep)
	}
}

// Only a job from a push, schedule, manual run or same-repo pull request
// vouches for a cache. A same-repo pull_request_target or merge_group job
// can run code another branch put there, so it is neither confirmed
// Trusted nor cleared, though it is no fork's.
func TestOnlyOwnCodeEventsVouch(t *testing.T) {
	t.Parallel()
	r := copyRig(t)
	push := r.addJob(repoPub)
	prt := r.addJob(repoPub, func(j *core.Job) { j.Event = core.EventPullRequestTarget })
	mq := r.addJob(repoPub, func(j *core.Job) { j.Event = "merge_group" })
	if err := r.broker.Tick(bg); err != nil {
		t.Fatal(err)
	}
	resp := r.work("alpha", 3, nil, nil, nil)
	a, b, c := offerOf(t, resp, push.ID).Grant.RunnerName, offerOf(t, resp, prt.ID).Grant.RunnerName, offerOf(t, resp, mq.ID).Grant.RunnerName
	r.work("alpha", 0, nil, []string{a, b, c}, nil)
	for name, id := range map[string]int64{a: push.ID, b: prt.ID, c: mq.ID} {
		if err := r.forge.Take(name, id); err != nil {
			t.Fatal(err)
		}
	}
	r.clk.Add(time.Second)
	if err := r.broker.Tick(bg); err != nil {
		t.Fatal(err)
	}
	resp = r.work("alpha", 0, nil, []string{a, b, c}, nil)
	trusted := map[string]bool{}
	for _, cf := range resp.Confirm {
		trusted[cf.Runner] = cf.Trusted
	}
	if len(resp.Confirm) != 3 || !trusted[a] || trusted[b] || trusted[c] {
		t.Fatalf("confirm %+v, want only the push job's %s trusted", resp.Confirm, a)
	}
	resp = r.work("alpha", 0, nil, nil, []string{a, b, c})
	if !slices.Equal(resp.Cleared, []string{a}) {
		t.Fatalf("cleared %v, want only the push job's %s", resp.Cleared, a)
	}
}

// A runner the forge deleted unused, idle past its TTL or ended without a
// job, is cleared: the forge showed it online and idle as it deleted it.
func TestIdleRemovedRunnerIsCleared(t *testing.T) {
	t.Parallel()
	r := copyRig(t)
	ja, jb := r.addJob(repoPub), r.addJob(repoPub)
	if err := r.broker.Tick(bg); err != nil {
		t.Fatal(err)
	}
	resp := r.work("alpha", 2, nil, nil, nil)
	idle, quit := offerOf(t, resp, ja.ID).Grant.RunnerName, offerOf(t, resp, jb.ID).Grant.RunnerName
	r.work("alpha", 0, nil, []string{idle, quit}, nil)
	r.forge.SetOnline(idle, true)
	r.forge.SetOnline(quit, true)
	// Another pool's runners win the race for both jobs.
	r.forge.SetJobStatus(repoPub, ja.ID, "in_progress")
	r.forge.SetJobStatus(repoPub, jb.ID, "in_progress")
	r.work("alpha", 0, nil, []string{idle}, []string{quit})
	r.clk.Add(time.Second)
	if err := r.broker.Tick(bg); err != nil {
		t.Fatal(err)
	}
	if got := r.work("alpha", 0, nil, []string{idle}, nil).Cleared; !slices.Equal(got, []string{quit}) {
		t.Fatalf("cleared %v, want %s, which ended without a job", got, quit)
	}
	var stop []string
	for i := 0; i < 30 && !slices.Contains(stop, idle); i++ {
		r.clk.Add(5 * time.Second)
		if err := r.broker.Tick(bg); err != nil {
			t.Fatal(err)
		}
		stop = r.work("alpha", 0, nil, []string{idle}, nil).Stop
	}
	if !slices.Contains(stop, idle) {
		t.Fatalf("%s never stopped as idle", idle)
	}
	if got := r.work("alpha", 0, nil, nil, []string{idle}).Cleared; !slices.Equal(got, []string{quit, idle}) {
		t.Fatalf("cleared %v, want %s and %s", got, quit, idle)
	}
}

// A lent device's runner is never Trusted or cleared, even on its own
// repo's job: the copy rules are for the owner's devices.
func TestLentRunnerIsNeverTrusted(t *testing.T) {
	t.Parallel()
	r := copyRig(t)
	j := r.addJob(repoApp)
	if err := r.broker.Tick(bg); err != nil {
		t.Fatal(err)
	}
	ctx := core.WithCallerLend(bg, core.Lend{Trust: core.TrustTrusted, Repos: []string{repoApp}})
	work := func(free int, running, ended []string) core.WorkResponse {
		t.Helper()
		resp, err := r.broker.Work(ctx, core.WorkRequest{Device: "bob-pc", Free: free, Labels: WorkerLabels("bob-pc", nil),
			Platforms: []core.Platform{linuxX64}, Running: running, Ended: ended})
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}
	name := offerOf(t, work(1, nil, nil), j.ID).Grant.RunnerName
	work(0, []string{name}, nil)
	if err := r.forge.Take(name, j.ID); err != nil {
		t.Fatal(err)
	}
	r.clk.Add(time.Second)
	if err := r.broker.Tick(bg); err != nil {
		t.Fatal(err)
	}
	if resp := work(0, []string{name}, nil); len(resp.Confirm) != 1 || resp.Confirm[0].Trusted {
		t.Fatalf("confirm %+v, want one, not trusted", resp.Confirm)
	}
	if got := work(0, nil, []string{name}).Cleared; len(got) != 0 {
		t.Fatalf("cleared %v, want none on a lent device", got)
	}
}

// A runner that takes a fork's job between the broker's idle read and its
// delete is never cleared, whether it finished the job (the delete finds
// it gone) or still runs it (the delete is refused and the next check
// catches the fork).
func TestRunnerThatTookAForkJobIsNotCleared(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		ended   bool // the worker reported it ended: the verdict deletes it
		finish  bool
		catches bool // the fork is caught and the device quarantined
	}{
		{"idle removal, fork job finished", false, true, false},
		{"idle removal, fork job running", false, false, true},
		{"verdict, fork job finished", true, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := copyRig(t)
			j := r.addJob(repoPub)
			if err := r.broker.Tick(bg); err != nil {
				t.Fatal(err)
			}
			name := offerOf(t, r.work("alpha", 1, nil, nil, nil), j.ID).Grant.RunnerName
			r.work("alpha", 0, nil, []string{name}, nil)
			r.forge.SetOnline(name, true)
			r.forge.SetJobStatus(repoPub, j.ID, "in_progress")
			fork := r.addJob(repoPub, func(j *core.Job) { j.FromFork, j.Event = true, core.EventPullRequest })
			took := false
			r.forge.OnRemoveIdle(func(n string) {
				if n != name || took {
					return
				}
				took = true
				if err := r.forge.Take(n, fork.ID); err != nil {
					t.Error(err)
				}
				if tc.finish {
					r.forge.Finish(n)
				}
			})
			running, ended := []string{name}, []string(nil)
			if tc.ended {
				running, ended = nil, []string{name}
			}
			r.work("alpha", 0, nil, running, ended)
			var resp core.WorkResponse
			for i := 0; i < 30; i++ {
				r.clk.Add(5 * time.Second)
				if err := r.broker.Tick(bg); err != nil {
					t.Fatal(err)
				}
				resp = r.work("alpha", 0, nil, running, nil)
				if tc.ended || slices.Contains(resp.Stop, name) {
					break
				}
			}
			if !took {
				t.Fatal("the broker never deleted the runner")
			}
			if !tc.ended {
				if !slices.Contains(resp.Stop, name) {
					t.Fatalf("%s was never stopped", name)
				}
				resp = r.work("alpha", 0, nil, nil, []string{name})
			}
			if len(resp.Cleared) != 0 {
				t.Fatalf("cleared %v after a fork job ran on %s", resp.Cleared, name)
			}
			if n := len(r.broker.Status().Runners); n != 0 {
				t.Fatalf("broker still tracks %d runners", n)
			}
			if q := r.device("alpha").Quarantined; q != tc.catches {
				t.Fatalf("quarantined %v, want %v", q, tc.catches)
			}
		})
	}
}

// No offer carries both the cache and a copy of it, whatever the repo's
// settings, its opt-out, the job or the device.
func TestOfferNeverHasBothCaches(t *testing.T) {
	t.Parallel()
	for _, info := range []core.RepoInfo{{ForkPolicy: "off"}, {ForkPolicy: "approve_all"}, {Public: true, ForkPolicy: "off"},
		{Public: true, ForkPolicy: "approve_all"}} {
		for _, opt := range []bool{false, true} {
			for _, lend := range []string{"", core.TrustTrusted} {
				repo := pubRepo()
				repo.NoCacheCopy = opt
				r := newRig(t, repo)
				info.Repo, info.DefaultBranch = repoPub, "main"
				r.forge.SetRepo(info)
				j := r.addJob(repoPub)
				if err := r.broker.Tick(bg); err != nil {
					t.Fatal(err)
				}
				r.broker.mu.Lock()
				rec := &grantRec{Name: r.broker.newNameLocked("alpha"), Kind: core.KindRunner, Device: "alpha", Lend: lend,
					Forge: "github", Repo: repoPub, Job: j, Platform: linuxX64, Labels: j.Labels, Granted: r.clk.Now(), pending: true}
				r.broker.grants[rec.Name] = rec
				r.broker.mu.Unlock()
				o, ok := r.broker.realize(bg, core.WorkRequest{Device: "alpha"}, rec, r.clk.Now())
				if !ok || (o.Cache && o.CacheCopy) {
					t.Fatalf("%+v opt-out %v lend %q: ok %v Cache %v CacheCopy %v", info, opt, lend, ok, o.Cache, o.CacheCopy)
				}
			}
		}
	}
}

// A runner the broker saw busy on a job it never identified is not cleared
// as unused when the forge later shows it registered and idle: its job
// stays unknown, so the device is quarantined.
func TestRunnerSeenBusyIsNotClearedAsUnused(t *testing.T) {
	t.Parallel()
	r := copyRig(t)
	j := r.addJob(repoPub)
	if err := r.broker.Tick(bg); err != nil {
		t.Fatal(err)
	}
	name := offerOf(t, r.work("alpha", 1, nil, nil, nil), j.ID).Grant.RunnerName
	r.work("alpha", 0, nil, []string{name}, nil)
	r.forge.SetOnline(name, true)
	fork := r.addJob(repoPub, func(j *core.Job) { j.FromFork, j.Event = true, core.EventPullRequest })
	if err := r.forge.Take(name, fork.ID); err != nil {
		t.Fatal(err)
	}
	r.forge.HideJob(name, true)
	r.clk.Add(time.Second)
	if err := r.broker.Tick(bg); err != nil {
		t.Fatal(err)
	}
	r.forge.Idle(name)
	r.forge.SetJobStatus(repoPub, fork.ID, "completed")
	r.work("alpha", 0, nil, nil, []string{name})
	r.clk.Add(time.Second)
	if err := r.broker.Tick(bg); err != nil {
		t.Fatal(err)
	}
	r.broker.mu.Lock()
	rec := r.broker.grants[name]
	unused := rec != nil && rec.Unused
	r.broker.mu.Unlock()
	if rec == nil || unused {
		t.Fatalf("grant %+v right after the verdict, want it kept, not unused, until its job is known", rec)
	}
	var cleared []string
	for i := 0; i < 8; i++ {
		r.clk.Add(5 * time.Second)
		if err := r.broker.Tick(bg); err != nil {
			t.Fatal(err)
		}
		cleared = append(cleared, r.work("alpha", 0, nil, nil, nil).Cleared...)
	}
	if len(cleared) != 0 || !r.device("alpha").Quarantined {
		t.Fatalf("cleared %v, quarantined %v; want none cleared and the device quarantined", cleared, r.device("alpha").Quarantined)
	}
}
