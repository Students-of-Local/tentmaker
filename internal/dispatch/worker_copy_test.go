package dispatch

import (
	"strings"
	"testing"
	"time"

	"github.com/Students-of-Local/tentmaker/internal/core"
	fakeexec "github.com/Students-of-Local/tentmaker/internal/executor/fake"
)

func copyOffer(repo string) core.WorkOffer {
	return core.WorkOffer{CacheCopy: true, Job: core.Job{Forge: "github", Repo: repo, Name: "test"}}
}

// cacherOnly keeps repo caches but is no core.CacheCopier.
type cacherOnly struct {
	core.Executor
	core.RepoCacher
}

// copyWorker adds worker alpha, whose executor keeps repo caches and makes
// copies of them, reaching the broker through src (nil: directly).
func copyWorker(r *rig, src func(core.WorkSource) core.WorkSource) *wrig {
	wr := &wrig{name: "alpha", budget: &budget{d: admit(4)}, dir: r.t.TempDir(), runs: &recorder{}}
	wr.sources = []core.WorkSource{r.broker}
	if src != nil {
		wr.sources[0] = src(r.broker)
	}
	wr.ex = fakeexec.New("fake-alpha", 0, linuxX64)
	wr.ex.SetCachesRepos(true)
	wr.ex.SetCopiesCaches(true)
	wr.w = r.newWorker(wr)
	r.workers = append(r.workers, wr)
	return wr
}

// A copy has its own trust key: while a device holds copies of a repo,
// only that repo's copy jobs start, and a copy goes only where every job is
// one of them, to an executor that makes copies. A copy job gets no Actions
// cache. Tests 17 and 19 of the copy spec; "old broker" is part of 18.
func TestCopyHoldIsExclusive(t *testing.T) {
	t.Parallel()
	ex := fakeexec.New("fake", 0, linuxX64)
	ex.SetCachesRepos(true)
	ex.SetCopiesCaches(true)
	ex.SetActionsCache(t.TempDir())
	e := &execInfo{ex: ex, name: "fake"}
	pub, pubCopy := core.CacheRepo{Forge: "github", Repo: repoPub}, core.CacheRepo{Forge: "github", Repo: repoPub, Copy: true}
	copyJob := &jobRec{Forge: "github", Repo: repoPub, Trust: trustKey(pubCopy), Cached: true, Copy: true}
	both, fork, drained := cacheOffer(repoPub, true, false), copyOffer(repoPub), copyOffer(repoPub)
	both.CacheCopy, fork.Job.FromFork, drained.Drain = true, true, true
	for _, tc := range []struct {
		name string
		held *core.CacheRepo
		jobs []*jobRec
		ran  string // trust key of a job run since the reset
		off  core.WorkOffer
		want string // copy, direct, cold or declined
	}{
		{"empty device", nil, nil, "", copyOffer(repoPub), "copy"},
		{"held copy: its copy job", &pubCopy, nil, trustKey(pubCopy), copyOffer(repoPub), "copy"},
		{"held copy: a direct job of it", &pubCopy, nil, "", cacheOffer(repoPub, true, false), "declined"},
		{"held copy: a cold job of it", &pubCopy, nil, "", cacheOffer(repoPub, false, false), "declined"},
		{"held copy: another repo's copy job", &pubCopy, nil, "", copyOffer(repoApp), "declined"},
		{"running copy job: a direct job of it", nil, []*jobRec{copyJob}, "", cacheOffer(repoPub, true, false), "declined"},
		{"running copy job: its copy job", nil, []*jobRec{copyJob}, "", copyOffer(repoPub), "copy"},
		{"held direct: a copy job of it", &pub, nil, "", copyOffer(repoPub), "declined"},
		{"beside a cold job of its repo", nil, []*jobRec{{Forge: "github", Repo: repoPub}}, "", copyOffer(repoPub), "cold"},
		{"after a direct job of its repo", nil, nil, trustKey(pub), copyOffer(repoPub), "cold"},
		{"drained", nil, nil, "", drained, "cold"},
		{"a fork's job", nil, nil, "", fork, "cold"},
		{"Cache and CacheCopy: the direct cache", nil, nil, "", both, "direct"},
		{"old broker", nil, nil, "", cacheOffer(repoPub, false, false), "cold"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := &Worker{o: WorkerOptions{ActionsCache: newFakeActions()}}
			w.st.Held, w.st.Jobs = tc.held, tc.jobs
			if tc.ran != "" {
				w.ranLocked(tc.ran)
			}
			off := tc.off
			off.Job.Event, off.Actions = "push", &core.ActionsOffer{DefaultBranch: "main"}
			c, ok := w.cacheDecisionLocked(e, off)
			got := map[bool]string{true: "copy", false: "direct"}[c.Copy]
			if !ok {
				got = "declined"
			} else if c.IsZero() {
				got = "cold"
			}
			if got != tc.want {
				t.Fatalf("got %s (%+v), want %s", got, c, tc.want)
			}
			if a := w.actionsLocked(e, off, core.KindRunner, c); (a != nil) != (got == "direct") {
				t.Fatalf("actions %+v for a %s job", a, got)
			}
		})
	}
	for name, ce := range map[string]core.Executor{"not a CacheCopier": cacherOnly{ex, ex},
		"no copies": func() core.Executor { x := fakeexec.New("f", 0, linuxX64); x.SetCachesRepos(true); return x }()} {
		w := &Worker{}
		if c, ok := w.cacheDecisionLocked(&execInfo{ex: ce, name: "x"}, copyOffer(repoPub)); !ok || !c.IsZero() {
			t.Fatalf("%s: cache %+v ok %v, want cold", name, c, ok)
		}
	}

	// End to end: the worker holds a copy and says so in OnlyRepo, and the
	// broker offers it only the repo's copy jobs, drained (cold) while
	// another repo's job waits.
	r := copyRig(t)
	var src *source
	wr := copyWorker(r, func(b core.WorkSource) core.WorkSource { src = &source{inner: b}; return src })
	r.addJob(repoPub)
	r.tick()
	first := started(wr.ex)
	if spec, _ := wr.ex.Spec(first[0]); len(first) != 1 || !spec.Cache.Copy || spec.ActionsCache != "" {
		t.Fatalf("starts %v, cache %+v actions %q, want one copy job", first, spec.Cache, spec.ActionsCache)
	}
	r.addJob(repoApp)
	r.addJob(repoPub)
	r.run(6*time.Second, time.Second)
	if o := src.last().OnlyRepo; o == nil || o.Repo != repoPub || !o.Copy {
		t.Fatalf("OnlyRepo %+v, want a copy of %s", o, repoPub)
	}
	wr.w.mu.Lock()
	h := wr.w.st.Held
	wr.w.mu.Unlock()
	if h == nil || !h.Copy {
		t.Fatalf("held %+v, want a copy", h)
	}
	for _, n := range started(wr.ex)[1:] {
		if spec, _ := wr.ex.Spec(n); spec.Grant.Repo != repoPub || !spec.Cache.IsZero() {
			t.Fatalf("%s of %s started with %+v under a copy hold", n, spec.Grant.Repo, spec.Cache)
		}
	}
	if len(started(wr.ex)) != 2 {
		t.Fatalf("starts %v, want the second copy job", started(wr.ex))
	}
}

// A lent device's worker clears CacheCopy from every offer, even an
// owner-trust lend whose broker sent it. Test 18 of the copy spec.
func TestWorkerNoCopyOnALentDevice(t *testing.T) {
	t.Parallel()
	for _, lent := range []bool{false, true} {
		r := copyRig(t)
		wr := copyWorker(r, func(b core.WorkSource) core.WorkSource {
			if !lent {
				return b
			}
			return &ownerBrokerLentWorker{inner: b, lend: core.Lend{Trust: core.TrustOwner}}
		})
		r.addJob(repoPub)
		r.tick()
		names := started(wr.ex)
		if len(names) != 1 {
			t.Fatalf("lent %v: starts %v", lent, names)
		}
		if spec, _ := wr.ex.Spec(names[0]); spec.Cache.Copy == lent || spec.Cache.IsZero() != lent {
			t.Fatalf("lent %v: cache %+v", lent, spec.Cache)
		}
	}
}

// A copy job's copy is settled as the job ends: promoted when the broker
// vouched for the job and nothing else ran beside it, a failed job's too,
// before its sandbox is kept; discarded when the job was stopped, or when
// its sandbox is kept before the verdict. A direct job has no copy. Test
// cases 2 to 6 of the copy spec, and 14's restart mid-job.
func TestCopySettledWhenItsJobEnds(t *testing.T) {
	t.Parallel()
	stopped := "the job was stopped: stopped by the broker"
	for _, tc := range []struct {
		name, repo, why          string // why: the discard's, "" for a promotion, "-" for no copy
		catch                    string // fork, unidentified or evict: the job is stopped
		pr, keep, early, restart bool   // early: it ends before the broker saw its job
	}{
		{name: "exits", repo: repoPub},
		{name: "same-repo pull request", repo: repoPub, pr: true},
		{name: "exits after a daemon restart", repo: repoPub, restart: true},
		{name: "fails, sandbox kept", repo: repoPub, keep: true},
		{name: "fails before its verdict, sandbox kept", repo: repoPub, keep: true, early: true, why: "its sandbox was kept for debugging"},
		{name: "fork caught", repo: repoPub, catch: "fork", why: stopped},
		{name: "unidentified", repo: repoPub, catch: "unidentified", why: stopped},
		{name: "evicted", repo: repoPub, catch: "evict", why: "the job was stopped: evicted: test"},
		{name: "direct job", repo: repoApp, why: "-"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pr := pubRepo()
			if tc.keep {
				pr.Debug.KeepFailed = keepRepo(repoPub, "10m").Debug.KeepFailed
			}
			r := newRig(t, pr, runnerRepo(repoApp))
			r.forge.SetRepo(core.RepoInfo{Repo: repoPub, DefaultBranch: "main", Public: true, ForkPolicy: "approve_all"})
			r.forge.SetRepo(core.RepoInfo{Repo: repoApp, DefaultBranch: "main", ForkPolicy: "off"})
			wr := copyWorker(r, nil)
			j := r.addJob(tc.repo, func(j *core.Job) {
				if tc.pr {
					j.Event = core.EventPullRequest
				}
			})
			r.tick()
			names := started(wr.ex)
			if len(names) != 1 {
				t.Fatalf("starts %v", names)
			}
			name := names[0]
			switch tc.catch {
			case "fork":
				j = r.addJob(tc.repo, func(j *core.Job) { j.FromFork, j.Event = true, core.EventPullRequest })
			case "unidentified":
				r.forge.HideJob(name, true)
			}
			if err := r.forge.Take(name, j.ID); err != nil {
				t.Fatal(err)
			}
			if !tc.early {
				r.run(6*time.Second, time.Second)
			}
			if tc.restart {
				wr.w = r.newWorker(wr)
			}
			switch tc.catch {
			case "evict":
				wr.budget.set(core.Decision{Evict: true, Reasons: []string{"test"}})
			case "":
				if tc.keep {
					wr.ex.SetLog(name, []byte(failedDiag))
				}
				r.forge.Finish(name)
				wr.ex.Exit(name)
			}
			r.run(40*time.Second, time.Second)
			promote, settled := wr.ex.Settled(name)
			if settled != (tc.why != "-") || promote != (tc.why == "") {
				t.Fatalf("settled %v promote %v", settled, promote)
			}
			logs := r.logs.String()
			if tc.why != "-" && !strings.Contains(logs, copyLog(name, tc.why)) {
				t.Fatalf("no settle logged with why %q:\n%s", tc.why, logs)
			}
			if tc.keep {
				d, k := strings.Index(logs, `"cache copy `), strings.Index(logs, "failed job's sandbox kept")
				if !wr.ex.Kept(name) || k < 0 || (d > k) != tc.early {
					t.Fatalf("kept %v; settled at %d, kept at %d: only a copy still waiting goes after the keep", wr.ex.Kept(name), d, k)
				}
			}
		})
	}
}
