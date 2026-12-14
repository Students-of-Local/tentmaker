package github

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/Students-of-Local/tentmaker/internal/core"
)

// A 403 that is a short secondary limit on every try is still a rate
// limit when the tries run out, not the bare 403 a permission refusal is.
func TestShortRateLimitsExhaustedStayRateLimited(t *testing.T) {
	h := newHarness(t)
	h.f.on("GET", "/repos/acme/app/actions/runners/5", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "2")
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprint(w, `{"message":"You have exceeded a secondary rate limit"}`)
	})
	_, err := h.c.Runner(context.Background(), "acme/app", 5)
	var rl *core.RateLimitError
	if !errors.Is(err, core.ErrRateLimited) || !errors.As(err, &rl) || statusOf(err) != 403 {
		t.Fatalf("want a 403 matching core.ErrRateLimited, got %v", err)
	}
	if rl.Forge != "github" || !rl.Until.Equal(h.c.now().Add(2*time.Second)) {
		t.Fatalf("rate limit %+v", rl)
	}
}

// A permission 403 is final and never reads as a rate limit.
func TestPermission403IsNotRateLimited(t *testing.T) {
	h := newHarness(t)
	h.f.json("GET", "/repos/acme/app/actions/runners/5", 403, map[string]any{"message": "Must have admin rights to Repository."})
	_, err := h.c.Runner(context.Background(), "acme/app", 5)
	if err == nil || errors.Is(err, core.ErrRateLimited) || statusOf(err) != 403 {
		t.Fatalf("want a plain 403, got %v", err)
	}
	if h.f.count("GET", "/repos/acme/app/actions/runners/5") != 1 {
		t.Fatal("retried a permission refusal")
	}
}

// A rate limit while CheckRepo reads the token's permissions fails the
// check; it is never reported as a missing permission.
func TestCheckRepoRateLimitIsNotAProblem(t *testing.T) {
	for _, sub := range []string{
		"/repos/acme/app/actions/permissions/fork-pr-workflows-private-repos",
		"/repos/acme/app/actions/runners?per_page=1",
	} {
		t.Run(sub, func(t *testing.T) {
			h := newHarness(t)
			h.f.json("GET", "/repos/acme/app", 200, map[string]any{"private": true, "visibility": "private", "default_branch": "main", "permissions": map[string]any{"admin": true}})
			h.f.json("GET", "/repos/acme/app/actions/permissions/fork-pr-workflows-private-repos", 200, map[string]any{"run_workflows_from_fork_pull_requests": false})
			h.f.json("GET", "/repos/acme/app/actions/runs?per_page=1", 200, map[string]any{})
			h.f.json("GET", "/repos/acme/app/actions/runners?per_page=1", 200, map[string]any{})
			h.f.on("GET", sub, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("X-RateLimit-Remaining", "0")
				w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(t0.Add(10*time.Minute).Unix(), 10))
				w.WriteHeader(http.StatusForbidden)
				fmt.Fprint(w, `{"message":"API rate limit exceeded"}`)
			})
			info, err := h.c.CheckRepo(context.Background(), "acme/app")
			if !errors.Is(err, core.ErrRateLimited) {
				t.Fatalf("want core.ErrRateLimited, got %v (problems %q)", err, info.Problems)
			}
		})
	}
}

// Rerun treats a 403 as "the run is still going"; a rate limited 403 must
// not pass for that.
func TestSendRateLimited403IsNotExpected(t *testing.T) {
	h := newHarness(t)
	h.f.on("POST", "/x", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-RateLimit-Remaining", "0")
		w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(t0.Add(time.Hour).Unix(), 10))
		w.WriteHeader(http.StatusForbidden)
	})
	if _, err := h.c.send(context.Background(), "POST", "/x", nil, http.StatusForbidden); !errors.Is(err, core.ErrRateLimited) {
		t.Fatalf("want core.ErrRateLimited, got %v", err)
	}
}

func TestRateLimitWait(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	h := func(kv ...string) http.Header {
		out := http.Header{}
		for i := 0; i < len(kv); i += 2 {
			out.Set(kv[i], kv[i+1])
		}
		return out
	}
	for _, tc := range []struct {
		name   string
		status int
		h      http.Header
		body   string
		wait   time.Duration
		ok     bool
	}{
		{"primary", 403, h("X-RateLimit-Remaining", "0", "X-RateLimit-Reset", "1000720"), `{"message":"API rate limit exceeded"}`, 720 * time.Second, true},
		{"secondary retry-after", 403, h("Retry-After", "90"), `{"message":"secondary rate limit"}`, 90 * time.Second, true},
		{"secondary message only", 403, h(), `{"message":"You have exceeded a secondary rate limit"}`, time.Minute, true},
		{"429 no headers", 429, h(), ``, time.Minute, true},
		{"permission", 403, h("X-RateLimit-Remaining", "4999"), `{"message":"Resource not accessible by personal access token"}`, 0, false},
		{"404", 404, h("Retry-After", "5"), ``, 0, false},
	} {
		wait, ok := RateLimitWait(tc.status, tc.h, []byte(tc.body), now)
		if wait != tc.wait || ok != tc.ok {
			t.Errorf("%s: %v %v, want %v %v", tc.name, wait, ok, tc.wait, tc.ok)
		}
	}
}

func reading(left int, reset time.Time) http.Header {
	h := make(http.Header)
	h.Set("X-RateLimit-Remaining", strconv.Itoa(left))
	h.Set("X-RateLimit-Reset", strconv.FormatInt(reset.Unix(), 10))
	h.Set("X-RateLimit-Limit", "5000")
	return h
}

// The brokers showed 4699 left with a later reset even while the queue
// endpoint was refusing reads. Reproduce both arrival orders.
func TestEarlierLiveResetPacesPolling(t *testing.T) {
	for _, lowFirst := range []bool{false, true} {
		h := newHarness(t)
		c := h.c
		early, late := t0.Add(17*time.Minute), t0.Add(39*time.Minute)
		low, high := reading(300, early), reading(4699, late)
		if lowFirst {
			low, high = high, low
		}
		c.noteRate(high, 0)
		c.noteRate(low, 0)
		s := c.APIStats()
		if c.CheapPolls() || c.PollDelay() != 40800*time.Millisecond || s.RateLeft != 300 || !s.RateReset.Equal(early) || c.checkRate() != nil {
			t.Fatalf("low first %t: stats %+v, delay %v", lowFirst, s, c.PollDelay())
		}
		c.noteRate(reading(0, early), c.rateSeq)
		c.noteRate(reading(4800, late), c.rateSeq)
		if !errors.Is(c.checkRate(), core.ErrRateLimited) || c.PollDelay() != 17*time.Minute || c.APIStats().RateLeft != 0 {
			t.Fatal("a later reset hid exhaustion")
		}
		h.advance(17 * time.Minute)
		c.noteRate(reading(0, early), 0)
		if !c.CheapPolls() || c.PollDelay() != 0 || c.APIStats().RateLeft != 4800 || c.checkRate() != nil {
			t.Fatal("expired observation displaced live balance")
		}
	}
}

func TestDistinctResetsHoldIndependentDeadlines(t *testing.T) {
	h := newHarness(t)
	c := h.c
	c.noteRate(reading(0, t0.Add(20*time.Second)), 0)
	c.noteRate(reading(50, t0.Add(3*time.Minute)), 0)
	c.limitedUntil = t0.Add(30 * time.Second)
	if c.PollDelay() != time.Minute || c.CheapPolls() || c.checkRate() == nil {
		t.Fatal("a short cooldown erased the longer poll delay")
	}
	h.advance(20 * time.Second)
	if c.checkRate() == nil {
		t.Fatal("explicit wait lost at first reset")
	}
	h.advance(10 * time.Second)
	if c.checkRate() != nil || c.PollDelay() != time.Minute || c.APIStats().RateLeft != 50 {
		t.Fatal("low positive balance must still allow grants")
	}
}

func TestLateAndSequentialQuotaCorrections(t *testing.T) {
	h := newHarness(t)
	c := h.c
	reset := t0.Add(time.Hour)
	c.noteRate(reading(800, reset), 0)
	partial := reading(700, reset)
	partial.Del("X-RateLimit-Limit")
	c.noteRate(partial, c.rateSeq)
	if c.CheapPolls() || c.APIStats().RateLimit != 5000 {
		t.Fatal("incomplete reading dropped a known pacing threshold")
	}
	late := reading(650, reset)
	late.Set("X-RateLimit-Limit", "1000")
	c.noteRate(late, 0)
	if c.CheapPolls() || c.APIStats().RateLeft != 650 {
		t.Fatal("overlapping lower balance erased pressure")
	}
	c.noteRate(reading(3000, reset), 0)
	if c.CheapPolls() {
		t.Fatal("overlapping reply raised remaining balance")
	}
	c.noteRate(reading(3000, reset), c.rateSeq)
	if !c.CheapPolls() {
		t.Fatal("fresh correction ignored")
	}
	c.noteRate(reading(0, reset), c.rateSeq)
	c.noteRate(reading(3000, reset), c.rateSeq)
	if c.checkRate() == nil {
		t.Fatal("exhausted window reopened")
	}
}

func TestRateWindowOverflow(t *testing.T) {
	h := newHarness(t)
	c := h.c
	for i := 1; i <= 8; i++ {
		c.noteRate(reading(4000+i, t0.Add(time.Duration(i)*time.Minute)), c.rateSeq)
	}
	if s := c.APIStats(); s.RateLeft != 4008 {
		t.Fatalf("cheap reading: %+v", s)
	}
	overflow := t0.Add(9 * time.Minute)
	c.noteRate(reading(300, overflow), c.rateSeq)
	for i := 0; i < 9; i++ {
		s := c.APIStats()
		if c.PollDelay() != time.Minute || c.CheapPolls() || s.RateLeft != -1 || !s.RateReset.Equal(overflow) || c.checkRate() != nil {
			t.Fatalf("minute %d: %+v, delay %v", i, s, c.PollDelay())
		}
		h.advance(time.Minute)
	}
	if !c.CheapPolls() || c.PollDelay() != 0 {
		t.Fatal("overflow did not expire")
	}
	for i := 1; i <= 10; i++ {
		c.noteRate(reading(0, c.now().Add(time.Duration(i)*time.Minute)), c.rateSeq)
	}
	c.noteRate(reading(4000, c.now().Add(11*time.Minute)), c.rateSeq)
	h.advance(9 * time.Minute)
	if c.checkRate() == nil || c.PollDelay() != time.Minute || c.APIStats().RateLeft != 0 {
		t.Fatal("lost longest exhausted deadline")
	}
	h.advance(time.Minute)
	if c.checkRate() != nil || !c.CheapPolls() {
		t.Fatal("exhaustion did not expire")
	}
}

func TestInvalidQuotaHeadersDoNotReplacePressure(t *testing.T) {
	h := newHarness(t)
	c := h.c
	c.noteRate(reading(30, t0.Add(time.Minute)), 0)
	for _, key := range []string{"X-RateLimit-Reset", "X-RateLimit-Remaining"} {
		for _, value := range []string{"", "n/a", "-1"} {
			hdr := reading(0, t0.Add(time.Hour))
			hdr.Set(key, value)
			c.noteRate(hdr, c.rateSeq)
			if c.checkRate() != nil || c.APIStats().RateLeft != 30 {
				t.Fatalf("%s=%q changed balance", key, value)
			}
		}
	}
	h.f.json("GET", "/repos/acme/app/actions/runners/6", 403, map[string]string{"message": "Must have admin rights"})
	if _, err := c.Runner(t.Context(), "acme/app", 6); err == nil || errors.Is(err, core.ErrRateLimited) || c.checkRate() != nil || c.PollDelay() != time.Minute {
		t.Fatalf("permission refusal changed live pacing: %v", err)
	}
	h.f.on("GET", "/repos/acme/app/actions/runners/5", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-RateLimit-Reset", "invalid")
		w.Header().Set("Retry-After", "90")
		w.WriteHeader(http.StatusForbidden)
	})
	_, err := c.Runner(t.Context(), "acme/app", 5)
	if !errors.Is(err, core.ErrRateLimited) || c.PollDelay() != 90*time.Second {
		t.Fatal("lost valid Retry-After")
	}
}

func TestOverlappingBalanceAndLimitInEitherOrder(t *testing.T) {
	for _, smallFirst := range []bool{false, true} {
		c := newHarness(t).c
		reset := t0.Add(time.Hour)
		a, b := reading(650, reset), reading(800, reset)
		a.Set("X-RateLimit-Limit", "1000")
		if !smallFirst {
			a, b = b, a
		}
		c.noteRate(a, 0)
		c.noteRate(b, 0)
		s := c.APIStats()
		if c.CheapPolls() || c.PollDelay() != 32*time.Second || s.RateLeft != 650 || s.RateLimit != 5000 {
			t.Fatalf("small first %t: %+v, delay %v", smallFirst, s, c.PollDelay())
		}
	}
}

func TestOverflowAndExplicitCooldown(t *testing.T) {
	for _, wait := range []time.Duration{9 * time.Minute, 11 * time.Minute} {
		h := newHarness(t)
		c := h.c
		c.limitedUntil = t0.Add(wait)
		for i := 1; i <= 10; i++ {
			c.noteRate(reading(0, t0.Add(time.Duration(i)*time.Minute)), 0)
		}
		early, late := min(wait, 10*time.Minute), max(wait, 10*time.Minute)
		h.advance(early)
		if !errors.Is(c.checkRate(), core.ErrRateLimited) || c.PollDelay() != late-early || c.CheapPolls() {
			t.Fatalf("resumed after %v, want %v", early, late)
		}
		h.advance(late - early)
		if c.checkRate() != nil || c.PollDelay() != 0 || !c.CheapPolls() {
			t.Fatalf("still blocked after %v", late)
		}
	}
}

func TestMalformedLimitAndReset(t *testing.T) {
	c := newHarness(t).c
	reset := t0.Add(time.Hour)
	bad := reading(700, reset)
	c.noteRate(bad, 0)
	bad.Set("X-RateLimit-Limit", "100")
	c.noteRate(bad, c.rateSeq)
	if c.CheapPolls() || c.APIStats().RateLimit != 5000 {
		t.Error("impossible limit lowered the pacing threshold")
	}
	ms := reading(0, reset)
	ms.Set("X-RateLimit-Reset", strconv.FormatInt(reset.UnixMilli(), 10))
	c.noteRate(ms, c.rateSeq)
	if d, ok := RateLimitWait(403, ms, nil, t0); !ok || d != time.Second || c.checkRate() != nil {
		t.Errorf("millisecond reset caused a long block: %v", d)
	}
}

func TestCompetingPositiveBalances(t *testing.T) {
	for _, reverse := range []bool{false, true} {
		h := newHarness(t)
		a, b := reading(300, t0.Add(17*time.Minute)), reading(800, t0.Add(39*time.Minute))
		if reverse {
			a, b = b, a
		}
		h.c.noteRate(a, 0)
		h.c.noteRate(b, 0)
		if h.c.PollDelay() != 40800*time.Millisecond || h.c.APIStats().RateLeft != 300 {
			t.Fatal("lost the tighter delay")
		}
		h.advance(17 * time.Minute)
		if h.c.PollDelay() != 8800*time.Millisecond || h.c.APIStats().RateLeft != 800 {
			t.Fatal("lost the remaining live window")
		}
	}
}
