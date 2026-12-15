package github

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

// Recheck every page, even when the run's updated_at stays unchanged.
// An unchanged first page must not mask changes or errors on the next.
func TestActionPageRevalidation(t *testing.T) {
	h := newHarness(t)
	h.f.etagJSON(queuedURI, `"runs"`, runList(mkRun(1, "acme/app", t0, "same")))
	h.f.etagJSON(inProgressURI, `"empty"`, runList())
	var first []map[string]any
	for i := 1; i <= perPage; i++ {
		first = append(first, mkJob(int64(i), 1, "queued", t0, "linux"))
	}
	h.f.etagJSON(jobsURI(1), `"first"`, jobList(first...))
	second := strings.TrimSuffix(jobsURI(1), "1") + "2"
	h.f.etagJSON(second, `"second"`, jobList(mkJob(101, 1, "queued", t0)))
	read := func(want int) {
		t.Helper()
		got, err := h.c.QueuedJobs(t.Context(), "acme/app")
		if err != nil || len(got) != want || got[0].Labels[0] != "linux" || got[want-1].ID != int64(want) {
			t.Fatalf("got %d jobs, want %d, err %v", len(got), want, err)
		}
		got[0].Labels[0] = "mutated"
	}
	read(101)
	h.f.etagJSON(second, `"changed"`, jobList())
	read(100)
	if h.f.count("GET", jobsURI(1)) != 2 || h.f.count("GET", second) != 2 {
		t.Fatal("did not revalidate both pages")
	}
	h.f.etagJSON(second, `"invalid"`, map[string]any{"jobs": "bad"})
	for range 2 {
		if got, err := h.c.QueuedJobs(t.Context(), "acme/app"); err == nil || len(got) != 0 {
			t.Fatalf("malformed page returned %d jobs, err %v", len(got), err)
		}
	}
	h.f.etagJSON(second, `"recovered"`, jobList(mkJob(101, 1, "queued", t0)))
	read(101)
}

// Replay 30 active runs with 18 jobs each, including completed step
// details. Exclude network time and keep the response bodies out of the timer.
func backlogClient(tb testing.TB) *Client {
	tb.Helper()
	pages := map[string][]byte{}
	put := func(path string, v any) {
		b, err := json.Marshal(v)
		if err != nil {
			tb.Fatal(err)
		}
		pages[path] = b
	}
	var runs []map[string]any
	for id := int64(1); id <= 30; id++ {
		runs = append(runs, mkRun(id, "acme/app", t0, "u"))
		var jobs []map[string]any
		for j := int64(0); j < 18; j++ {
			job := mkJob(id*100+j, id, "queued", t0, "self-hosted", "tentmaker", "linux")
			if j < 11 {
				job["status"] = "completed"
				var steps []map[string]any
				for n := range 8 {
					steps = append(steps, map[string]any{"name": fmt.Sprintf("Step %d", n), "status": "completed", "conclusion": "success", "number": n, "started_at": ts(t0), "completed_at": ts(t0)})
				}
				job["steps"] = steps
			}
			jobs = append(jobs, job)
		}
		put(jobsURI(id), jobList(jobs...))
	}
	put(queuedURI, runList(runs...))
	put(inProgressURI, runList())
	return New(Options{Token: func(context.Context) (string, error) { return "test", nil }, Now: func() time.Time { return t0 },
		HTTP: &http.Client{Transport: scanTransport(func(r *http.Request) (*http.Response, error) {
			body, ok := pages[r.URL.RequestURI()]
			if !ok {
				return nil, fmt.Errorf("unexpected path %s", r.URL.Path)
			}
			status := 200
			if r.Header.Get("If-None-Match") == `"page"` {
				status = 304
				body = nil
			}
			return &http.Response{StatusCode: status, Header: http.Header{"Etag": {`"page"`}}, Body: io.NopCloser(bytes.NewReader(body))}, nil
		})}})
}

func scanBacklog(tb testing.TB, c *Client) {
	tb.Helper()
	jobs, err := c.QueuedJobs(tb.Context(), "acme/app")
	if err != nil || len(jobs) != 210 {
		tb.Fatalf("jobs=%d err=%v", len(jobs), err)
	}
	for i, j := range jobs {
		if j.ID != int64((i/7+1)*100+11+i%7) {
			tb.Fatalf("job %d: %d", i, j.ID)
		}
	}
}

func TestActionPageWarmAllocations(t *testing.T) {
	c := backlogClient(t)
	scanBacklog(t, c)
	got := testing.AllocsPerRun(5, func() { scanBacklog(t, c) })
	if got > 5000 {
		t.Fatalf("unchanged queue allocated %.0f objects per scan, want <= 5000", got)
	}
}

func BenchmarkActionPages(b *testing.B) {
	for _, warm := range []bool{true, false} {
		b.Run(fmt.Sprintf("warm=%t", warm), func(b *testing.B) {
			c := backlogClient(b)
			scanBacklog(b, c)
			b.ReportAllocs()
			for b.Loop() {
				if !warm {
					c.forget("/repos/")
				}
				scanBacklog(b, c)
			}
		})
	}
}

// A failed first read has no runJobs entry for forgetRuns to sweep.
func TestActionPageFailedFirstRead(t *testing.T) {
	h := newHarness(t)
	h.f.etagJSON(queuedURI, `"runs"`, runList(mkRun(1, "acme/app", t0, "same")))
	h.f.etagJSON(inProgressURI, `"empty"`, runList())
	first := make([]map[string]any, perPage)
	for i := range first {
		first[i] = mkJob(int64(i+1), 1, "queued", t0)
	}
	h.f.etagJSON(jobsURI(1), `"first"`, jobList(first...))
	second := strings.TrimSuffix(jobsURI(1), "1") + "2"
	h.f.etagJSON(second, `"invalid"`, map[string]any{"jobs": "bad"})
	if _, err := h.c.QueuedJobs(t.Context(), "acme/app"); err == nil {
		t.Fatal("accepted malformed page")
	}
	h.f.etagJSON(queuedURI, `"gone"`, runList())
	if jobs, err := h.c.QueuedJobs(t.Context(), "acme/app"); err != nil || len(jobs) != 0 {
		t.Fatalf("jobs=%v err=%v", jobs, err)
	}
	if h.c.etags[jobsURI(1)] != nil || h.c.etags[second] != nil {
		t.Fatal("failed initial scan left orphaned job pages")
	}
}

func TestActionPageLateRevalidation(t *testing.T) {
	for _, evict := range []bool{false, true} {
		t.Run(fmt.Sprintf("evict=%t", evict), func(t *testing.T) {
			sent, release := make(chan struct{}), make(chan struct{})
			calls := 0
			c := New(Options{Token: func(context.Context) (string, error) { return "test", nil }, HTTP: &http.Client{Transport: scanTransport(func(r *http.Request) (*http.Response, error) {
				calls++
				tag := r.Header.Get("If-None-Match")
				if calls == 2 {
					close(sent)
					<-release
					if tag != `"A"` {
						return nil, fmt.Errorf("delayed request used tag %q", tag)
					}
					return scanReply(304, nil), nil
				}
				id, version := int64(2), `"B"`
				if calls == 1 {
					id, version = 1, `"A"`
				}
				if calls == 3 && evict && tag != "" {
					return nil, fmt.Errorf("evicted tag %q", tag)
				}
				if calls == 4 && tag != `"B"` {
					return nil, fmt.Errorf("lost new tag: %q", tag)
				}
				res := scanReply(200, runList(mkRun(id, "acme/app", t0, "u")))
				res.Header.Set("ETag", version)
				return res, nil
			})}})
			check := func(want int64) {
				runs, err := c.listRuns(t.Context(), "/repos/acme/app", "queued")
				if err != nil || len(runs) != 1 || runs[0].ID != want {
					t.Errorf("want run %d, got %v, err=%v", want, runs, err)
				}
			}
			check(1)
			done := make(chan struct{})
			go func() { defer close(done); check(1) }()
			<-sent
			if evict {
				c.forgetExact(queuedURI)
			} else {
				check(2)
			}
			close(release)
			<-done
			check(2)
			if evict {
				check(2)
			}
		})
	}
}
