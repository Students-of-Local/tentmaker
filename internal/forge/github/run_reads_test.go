package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Students-of-Local/tentmaker/internal/core"
)

type scanTransport func(*http.Request) (*http.Response, error)

func (f scanTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func scanClient(n int, read scanTransport) *Client {
	return New(Options{
		Token: func(context.Context) (string, error) { return "test", nil },
		HTTP: &http.Client{Transport: scanTransport(func(r *http.Request) (*http.Response, error) {
			if strings.HasSuffix(r.URL.Path, "/runs") {
				var runs []map[string]any
				if r.URL.Query().Get("status") == "queued" {
					count := n
					if strings.Contains(r.URL.Path, "/acme/other/") {
						count = 1
					}
					for id := 1; id <= count; id++ {
						runs = append(runs, mkRun(int64(id), "acme/app", t0, "u"))
					}
				}
				return scanReply(200, runList(runs...)), nil
			}
			return read(r)
		})},
		Now: func() time.Time { return t0 },
	})
}

func scanReply(status int, data any) *http.Response {
	b, err := json.Marshal(data)
	if err != nil {
		panic(err)
	}
	return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(string(b)))}
}

func TestRunReadsSharedLimitAndCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const count = 60
		gate := make(chan struct{})
		var calls atomic.Int32
		c := scanClient(count, func(r *http.Request) (*http.Response, error) {
			calls.Add(1)
			<-gate
			var id int64
			if _, err := fmt.Sscanf(r.URL.Path, "/repos/acme/app/actions/runs/%d/jobs", &id); err != nil {
				return nil, err
			}
			return scanReply(200, jobList(mkJob(100-id, id, "queued", t0))), nil
		})
		var err error
		var jobs []core.Job
		go func() { jobs, err = c.QueuedJobs(t.Context(), "acme/app") }()
		synctest.Wait()
		if got := calls.Load(); got != 8 {
			t.Errorf("blocked backlog admitted %d reads, want 8", got)
		}
		ctx, cancel := context.WithCancel(t.Context())
		var other error
		go func() { _, other = c.RunningJobs(ctx, "acme/other") }()
		synctest.Wait()
		if got := calls.Load(); got != 8 {
			t.Errorf("second scan bypassed shared cap: %d reads", got)
		}
		cancel()
		synctest.Wait()
		if !errors.Is(other, context.Canceled) {
			t.Errorf("waiting scan did not return cancellation: %v", other)
		}
		close(gate)
		synctest.Wait()
		if err != nil || len(jobs) != count || calls.Load() != count {
			t.Fatalf("jobs=%d calls=%d err=%v", len(jobs), calls.Load(), err)
		}
		for i, j := range jobs {
			if j.ID != int64(100-count+i) || j.RunID != 100-j.ID || j.FromFork {
				t.Fatalf("position %d: %+v", i, j)
			}
		}
	})
}

func TestRunReadsFailClosedOnSecondPage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		var stopped atomic.Bool
		c := scanClient(3, func(r *http.Request) (*http.Response, error) {
			if strings.HasSuffix(r.URL.Path, "/3/jobs") {
				return scanReply(200, jobList(mkJob(30, 3, "queued", t0))), nil
			}
			if strings.HasSuffix(r.URL.Path, "/2/jobs") {
				<-r.Context().Done()
				stopped.Store(true)
				return nil, r.Context().Err()
			}
			if r.URL.Query().Get("page") == "2" {
				<-release
				return scanReply(404, map[string]string{"message": "gone"}), nil
			}
			return scanReply(200, jobList(make([]map[string]any, perPage)...)), nil
		})
		c.runJobs[999] = runJobsEntry{repo: "acme/app"}
		var jobs []core.Job
		var err error
		go func() { jobs, err = c.QueuedJobs(t.Context(), "acme/app") }()
		synctest.Wait()
		if len(c.runJobs[3].jobs) != 1 {
			t.Fatal("missing successful sibling before page failure")
		}
		close(release)
		synctest.Wait()
		if jobs != nil || statusOf(err) != 404 || !stopped.Load() {
			t.Fatalf("partial=%v err=%v sibling stopped=%v", jobs, err, stopped.Load())
		}
		if _, ok := c.runJobs[999]; !ok {
			t.Fatal("pruned cache on failed scan")
		}
	})
}

func TestRunReadsPreserveRunningOrder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		first := make(chan struct{})
		c := scanClient(2, func(r *http.Request) (*http.Response, error) {
			if strings.HasSuffix(r.URL.Path, "/2/jobs") {
				return scanReply(200, jobList(mkJob(20, 2, "in_progress", t0))), nil
			}
			<-first
			return scanReply(200, jobList(mkJob(10, 1, "in_progress", t0))), nil
		})
		var jobs []core.Job
		var err error
		go func() { jobs, err = c.RunningJobs(t.Context(), "acme/app") }()
		synctest.Wait() // Run 2 has finished while run 1 remains blocked.
		close(first)
		synctest.Wait()
		if err != nil || len(jobs) != 2 || jobs[0].ID != 10 || jobs[1].ID != 20 {
			t.Fatalf("jobs=%+v err=%v", jobs, err)
		}
	})
}

// A reply sent before a sibling used the last request can arrive after it.
func TestRunReadsLateResponseCannotRestoreExhaustedBudget(t *testing.T) {
	h := newHarness(t)
	reply := func(n int, reset time.Time) {
		header := make(http.Header)
		header.Set("X-RateLimit-Remaining", fmt.Sprint(n))
		header.Set("X-RateLimit-Reset", fmt.Sprint(reset.Unix()))
		h.c.noteRate(header, 0)
	}
	reset := t0.Add(time.Minute)
	reply(399, reset)
	reply(400, reset)
	if h.c.CheapPolls() || h.c.PollDelay() <= 0 {
		t.Fatal("late response disabled paced polling")
	}
	reply(0, reset)
	reply(1, reset)
	if !errors.Is(h.c.checkRate(), core.ErrRateLimited) {
		t.Fatal("late response lifted the exhausted budget")
	}
	h.advance(time.Minute)
	reply(4999, reset.Add(time.Hour))
	reply(0, reset)
	stats := h.c.APIStats()
	if err := h.c.checkRate(); err != nil || !h.c.CheapPolls() || stats.RateLeft != 4999 || !stats.RateReset.Equal(reset.Add(time.Hour)) {
		t.Fatalf("previous window replaced the new budget: %v", err)
	}
}

// Cancel during the response body read, as a failing sibling can do.
type cancelDuringRead struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (b cancelDuringRead) Read([]byte) (int, error) {
	b.cancel()
	return 0, context.Canceled
}
func (b cancelDuringRead) Close() error {
	b.cancel()
	return b.ReadCloser.Close()
}

func TestRunReadsCanceledRateLimitStillPacesClient(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	c := scanClient(1, func(r *http.Request) (*http.Response, error) {
		res := scanReply(429, map[string]string{"message": "rate limit"})
		res.Header.Set("Retry-After", "60")
		res.Header.Set("X-RateLimit-Remaining", "4500")
		res.Body = cancelDuringRead{res.Body, cancel}
		return res, nil
	})
	_, err := c.QueuedJobs(ctx, "acme/app")
	if !errors.Is(err, context.Canceled) || !errors.Is(c.checkRate(), core.ErrRateLimited) || c.PollDelay() != time.Minute {
		t.Fatalf("scan=%v, cooldown=%v", err, c.PollDelay())
	}
}

func TestRunReadsCancelFailedStatusSibling(t *testing.T) {
	for _, failed := range []string{"queued", "in_progress"} {
		t.Run(failed, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				waiting := make(chan struct{})
				var stopped atomic.Bool
				c := scanClient(1, nil)
				c.http.Timeout = 2 * time.Minute
				c.http.Transport = scanTransport(func(r *http.Request) (*http.Response, error) {
					if r.URL.Query().Get("status") == failed {
						<-waiting
						return scanReply(404, map[string]string{"message": "gone"}), nil
					}
					close(waiting)
					select {
					case <-r.Context().Done():
						stopped.Store(true)
						return nil, r.Context().Err()
					case <-time.After(time.Minute):
						return scanReply(200, runList()), nil
					}
				})
				jobs, err := c.QueuedJobs(t.Context(), "acme/app")
				if jobs != nil || statusOf(err) != 404 || !stopped.Load() || c.APIStats().Requests != 1 {
					t.Fatalf("jobs=%v, err=%v, canceled sibling=%v, requests=%d", jobs, err, stopped.Load(), c.APIStats().Requests)
				}
			})
		})
	}
}

// Only overlapping requests should be prevented from revising a nonzero
// balance upward. A subsequent independent reply can correct the estimate.
func TestRunReadsFreshQuotaAfterOverlap(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		var calls atomic.Int32
		c := scanClient(1, func(r *http.Request) (*http.Response, error) {
			left := "400"
			switch calls.Add(1) {
			case 1:
				<-release
			case 2:
				left = "399"
			}
			res := scanReply(200, jobList())
			res.Header.Set("X-RateLimit-Remaining", left)
			res.Header.Set("X-RateLimit-Limit", "1000")
			res.Header.Set("X-RateLimit-Reset", fmt.Sprint(t0.Add(time.Minute).Unix()))
			return res, nil
		})
		read := func() {
			if _, err := c.RunningJobs(t.Context(), "acme/app"); err != nil {
				t.Error(err)
			}
		}
		go read()
		synctest.Wait()
		read()
		close(release)
		synctest.Wait()
		if c.CheapPolls() {
			t.Fatal("stale increase disabled pacing")
		}
		read()
		if !c.CheapPolls() || calls.Load() != 3 {
			t.Fatal("new reading ignored")
		}
	})
}

func TestRunReadsShortCooldownSurvivesCanceledSleep(t *testing.T) {
	now := t0
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	c := scanClient(1, func(r *http.Request) (*http.Response, error) {
		res := scanReply(429, map[string]string{"message": "limit"})
		res.Header.Set("Retry-After", "3")
		res.Header.Set("X-RateLimit-Remaining", "4500")
		return res, nil
	})
	c.now = func() time.Time { return now }
	c.sleep = func(context.Context, time.Duration) error {
		now = now.Add(time.Second)
		cancel()
		return ctx.Err()
	}
	_, err := c.QueuedJobs(ctx, "acme/app")
	if !errors.Is(err, context.Canceled) || c.PollDelay() != 2*time.Second || !errors.Is(c.checkRate(), core.ErrRateLimited) {
		t.Fatalf("error=%v remaining=%v", err, c.PollDelay())
	}
	now = now.Add(2 * time.Second)
	if err := c.checkRate(); err != nil {
		t.Fatal(err)
	}
}
