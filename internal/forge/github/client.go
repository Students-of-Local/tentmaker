// Package github is Tentmaker's GitHub Actions forge: it finds queued jobs,
// grants single-use JIT runners, watches and deletes them, reads and sets a
// repo's fork policy, serves checks mode (commit statuses, files, archives),
// and migrates workflows to the pool.
//
// The client is careful with the rate limit: list calls are ETag-conditional
// GETs (a 304 costs nothing and reuses the cached body), jobs of an
// in-progress run are refetched at most every 15 s unless the run changed,
// the default branch is read at most every 10 minutes, and once the limit
// runs low PollDelay paces the broker's polls so the rest lasts until the
// reset. It never sleeps toward a reset: a call while the limit is used up
// fails at once with core.ErrRateLimited.
//
// The token never leaves this process except in the Authorization header of
// a request to BaseURL. It is never logged and never part of an error.
package github

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Students-of-Local/tentmaker/internal/core"
	"github.com/Students-of-Local/tentmaker/internal/httpsafe"
)

const (
	// DefaultBaseURL is the public GitHub API.
	DefaultBaseURL = "https://api.github.com"
	// HTTPTimeout bounds every request.
	HTTPTimeout = 30 * time.Second
	// RunMaxAge: runs older than this are ignored.
	RunMaxAge = 24 * time.Hour
	// InProgressRecheck: jobs of an in-progress run are refetched at most
	// this often unless the run's updated_at changed.
	InProgressRecheck = 15 * time.Second
	// RateFloor: PollDelay paces polls so they leave this many requests
	// for status posts, grants and deletes; below it, polls go every
	// PacedMax.
	RateFloor = 200
	// PacedMax is the longest PollDelay while any of the limit is left, so
	// a low limit slows pickups but never stops them.
	PacedMax = time.Minute
	// PollCost is how many billed requests PollDelay budgets for one poll:
	// the PR list, a branch head and a status read that all changed.
	PollCost = 4
	// InlineWait is the longest rate limit wait a call sleeps through
	// itself; a longer one fails the call with core.ErrRateLimited and
	// every call until then fails at once, without a request.
	InlineWait = 5 * time.Second
	// DefaultBranchTTL: PendingCommits reads the repo's default branch at
	// most this often. The repo object's ETag changes on every push to any
	// branch, so reading it each poll is a billed request each poll.
	DefaultBranchTTL = 10 * time.Minute
	// CheapPollMin: CheapPolls is false below this many remaining
	// requests, or below a quarter of the limit when that is more (1250 of
	// a token's 5000, 400 of a workflow GITHUB_TOKEN's 1000); the broker
	// then polls at its slow, backed-off pace again.
	CheapPollMin = 2 * RateFloor
	// Tries is how many times a request is sent before giving up.
	Tries = 3
	// GrantTTL is how long Tentmaker treats a JIT config as usable.
	GrantTTL = time.Hour
	// RunnerGroupID is the default runner group.
	RunnerGroupID = 1

	maxPages  = 10
	perPage   = 100
	maxBody   = 32 << 20
	apiVer    = "2022-11-28"
	userAgent = "tentmaker"
)

// Options configures a Client.
type Options struct {
	BaseURL string                                    // default https://api.github.com
	Token   func(ctx context.Context) (string, error) // asked once, again after a 401
	HTTP    *http.Client                              // default: 30 s timeout
	Now     func() time.Time
	Log     *slog.Logger
}

// Client talks to the GitHub REST API. It implements core.Forge and
// core.StatusForge. It is safe for concurrent use.
type Client struct {
	base     string
	tokenFn  func(ctx context.Context) (string, error)
	http     *http.Client
	now      func() time.Time
	log      *slog.Logger
	sleep    func(ctx context.Context, d time.Duration) error // a seam for tests
	backoff  func(try int) time.Duration                      // a seam for tests
	mu       sync.Mutex
	token    string
	etags    map[string]*etagEntry
	runJobs  map[int64]runJobsEntry
	jobReads chan struct{} // shared across repositories, queue scans and runner identification

	rateSeq       uint64 // version when a request started, compared per reset
	rates         [8]rateWindow
	exhausted     rateWindow // longest zero balance, even if all slots are in use
	overflowUntil time.Time  // pace conservatively for additional low balances
	// limitedUntil: a rate limit answer said to wait this long; calls fail
	// at once until then.
	limitedUntil time.Time
	defBranch    map[string]defBranchEntry // repo path -> default branch
	stats        core.APIStats
}

type defBranchEntry struct {
	name string
	at   time.Time
}

type etagEntry struct {
	etag     string
	body     []byte
	pageOnce sync.Once
	page     *actionPage
	pageErr  error
}

type runJobsEntry struct {
	repo      string
	fetched   time.Time
	updatedAt string
	jobs      []apiJob
}

var (
	_ core.Forge       = (*Client)(nil)
	_ core.StatusForge = (*Client)(nil)
	_ core.CheapPoller = (*Client)(nil)
	_ core.PollPacer   = (*Client)(nil)
	_ core.APICounter  = (*Client)(nil)

	_ core.RunnerRemover = (*Client)(nil)
)

// New returns a Client.
func New(o Options) *Client {
	c := &Client{
		base:      strings.TrimRight(o.BaseURL, "/"),
		tokenFn:   o.Token,
		http:      httpsafe.Guard(o.HTTP),
		now:       o.Now,
		log:       o.Log,
		etags:     map[string]*etagEntry{},
		runJobs:   map[int64]runJobsEntry{},
		jobReads:  make(chan struct{}, 8),
		defBranch: map[string]defBranchEntry{},
	}
	if c.base == "" {
		c.base = DefaultBaseURL
	}
	if c.http.Timeout == 0 {
		c.http.Timeout = HTTPTimeout
	}
	if c.now == nil {
		c.now = time.Now
	}
	if c.log == nil {
		c.log = slog.New(slog.DiscardHandler)
	}
	if c.tokenFn == nil {
		c.tokenFn = TokenFromGH
	}
	c.stats.Since = c.now()
	c.sleep = sleepCtx
	c.backoff = func(try int) time.Duration {
		d := time.Second << try // 1 s, 2 s, 4 s
		return d/2 + rand.N(d)  // jittered: 0.5x to 1.5x
	}
	return c
}

// Name is "github".
func (c *Client) Name() string { return "github" }

func sleepCtx(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// APIError is a non-success HTTP status. It carries the method, the path
// without its query, the status and GitHub's message; never the token.
type APIError struct {
	Method  string
	Path    string
	Status  int
	Message string
}

func (e *APIError) Error() string {
	s := fmt.Sprintf("github: %s %s: HTTP %d", e.Method, e.Path, e.Status)
	if e.Message != "" {
		s += ": " + e.Message
	}
	return s
}

// Is lets errors.Is(err, core.ErrNotFound) match a 404.
func (e *APIError) Is(target error) bool {
	return target == core.ErrNotFound && e.Status == http.StatusNotFound
}

func statusOf(err error) int {
	var ae *APIError
	if errors.As(err, &ae) {
		return ae.Status
	}
	return 0
}

type response struct {
	status int
	header http.Header
	body   []byte
	entry  *etagEntry // exact representation confirmed by this response
}

type request struct {
	method      string
	path        string // starts with "/", may carry a query
	body        any
	conditional bool
	accept      string
	noRedirect  bool
}

func (c *Client) getToken(ctx context.Context) (string, error) {
	c.mu.Lock()
	t := c.token
	c.mu.Unlock()
	if t != "" {
		return t, nil
	}
	t, err := c.tokenFn(ctx)
	if err != nil {
		return "", fmt.Errorf("github: no token: %w", err)
	}
	t = strings.TrimSpace(t)
	if t == "" {
		return "", errors.New("github: no token: the token source returned nothing")
	}
	c.mu.Lock()
	c.token = t
	c.mu.Unlock()
	return t, nil
}

// redact removes the token from s, in case a lower layer echoed it.
func (c *Client) redact(s string) string {
	c.mu.Lock()
	t := c.token
	c.mu.Unlock()
	if t != "" {
		s = strings.ReplaceAll(s, t, "[redacted]")
	}
	return s
}

func cleanPath(p string) string {
	if i := strings.IndexByte(p, '?'); i >= 0 {
		return p[:i]
	}
	return p
}

// RateLimitError is a call refused because the rate limit is used up. It
// matches core.ErrRateLimited.
type RateLimitError = core.RateLimitError

// checkRate refuses a call, without sending it, while a rate limit answer's
// wait runs or the primary limit reads 0 before its reset.
func (c *Client) checkRate() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	until := c.limitedUntil
	if c.exhausted.reset.After(until) {
		until = c.exhausted.reset
	}
	if now.Before(until) {
		c.stats.RateLimited++
		return &RateLimitError{Forge: "github", Until: until}
	}
	return nil
}

type rateWindow struct {
	left, limit int
	reset       time.Time
	seq         uint64
}

func (w rateWindow) delay(now time.Time) time.Duration {
	remaining := w.reset.Sub(now)
	if remaining <= 0 || w.left >= CheapFloor(w.limit) {
		return 0
	}
	if w.left == 0 {
		return remaining
	}
	d := PacedMax
	if spare := w.left - RateFloor; spare > 0 {
		d = remaining / time.Duration(spare) * PollCost
	}
	return min(d, PacedMax, remaining)
}

// Different endpoints may report different live resets. Pace by the
// longest delay, then resume using the other readings as each expires.
// Caller holds c.mu.
func (c *Client) pacingLocked() (rateWindow, time.Duration) {
	now := c.now()
	best := rateWindow{left: -1}
	var delay time.Duration
	for _, w := range c.rates {
		if w.reset.After(now) {
			if d := w.delay(now); d > delay || (d == delay && w.seq > best.seq) {
				best, delay = w, d
			}
		}
	}
	if d := min(PacedMax, c.overflowUntil.Sub(now)); d > delay {
		best, delay = rateWindow{left: -1, reset: c.overflowUntil}, d
	}
	if d := c.exhausted.reset.Sub(now); d > 0 && d >= delay {
		best, delay = c.exhausted, d
	}
	return best, max(delay, c.limitedUntil.Sub(now))
}

// PollDelay implements core.PollPacer.
func (c *Client) PollDelay() time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	_, delay := c.pacingLocked()
	return delay
}

// APIStats implements core.APICounter.
func (c *Client) APIStats() core.APIStats {
	c.mu.Lock()
	defer c.mu.Unlock()
	s := c.stats
	s.Billed = s.Requests - s.NotModified
	w, _ := c.pacingLocked()
	s.RateLeft, s.RateLimit, s.RateReset = w.left, w.limit, w.reset
	return s
}

// CheapPolls implements core.CheapPoller.
func (c *Client) CheapPolls() bool {
	return c.PollDelay() == 0
}

// CheapFloor is CheapPollMin or a quarter of limit, whichever is more:
// below it, polls are paced (PollDelay). The bench waits for this much plus
// its own need before it starts (scripts/bench quota).
func CheapFloor(limit int) int {
	if limit/4 > CheapPollMin {
		return limit / 4
	}
	return CheapPollMin
}

// GitHub reports Unix seconds. Discard impossible dates (for example,
// milliseconds read as seconds) instead of pinning a broker for years.
func primaryReset(h http.Header, now time.Time) time.Time {
	sec, err := strconv.ParseInt(h.Get("X-RateLimit-Reset"), 10, 64)
	if err != nil || sec <= 0 || sec > now.Add(24*time.Hour).Unix() {
		return time.Time{}
	}
	return time.Unix(sec, 0)
}

func (c *Client) noteRate(h http.Header, started uint64) {
	n, err := strconv.Atoi(h.Get("X-RateLimit-Remaining"))
	if err != nil || n < 0 {
		return
	}
	limit, err := strconv.Atoi(h.Get("X-RateLimit-Limit"))
	if err != nil || limit < n {
		limit = 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	until := primaryReset(h, now)
	if !until.After(now) {
		return
	}
	var slot *rateWindow
	for i := range c.rates {
		w := &c.rates[i]
		if w.reset.Equal(until) {
			if w.left == 0 {
				return
			}
			// Overlapping replies can tighten either bound independently.
			// A sequential correction can relax both.
			if started < w.seq {
				n = min(n, w.left)
				limit = max(limit, w.limit)
			} else if limit == 0 {
				limit = w.limit
			}
			slot = w
			break
		}
		if !w.reset.After(now) {
			slot = w
		}
	}
	c.rateSeq++
	next := rateWindow{left: n, limit: limit, reset: until, seq: c.rateSeq}
	if n == 0 && until.After(c.exhausted.reset) {
		c.exhausted = next
	}
	if slot != nil {
		*slot = next
	} else if n > 0 && n < CheapFloor(limit) && until.After(c.overflowUntil) {
		c.overflowUntil = until
	}
}

// rateLimited reports whether a 403/429 is a rate limit, and how long to wait.
func (c *Client) rateLimited(status int, h http.Header, body []byte) (time.Duration, bool) {
	return RateLimitWait(status, h, body, c.now())
}

// RateLimitWait reports whether a GitHub answer is a rate limit refusal and
// how long to wait before trying again. GitHub refuses with 403 or 429. The
// primary limit says X-RateLimit-Remaining: 0 and resets at
// X-RateLimit-Reset; a secondary limit says Retry-After, or only "rate
// limit" in the message, and then the wait is at least a minute. Any other
// 403 is a permission refusal and is not a rate limit.
func RateLimitWait(status int, h http.Header, body []byte, now time.Time) (time.Duration, bool) {
	if status != http.StatusTooManyRequests && status != http.StatusForbidden {
		return 0, false
	}
	if s := h.Get("Retry-After"); s != "" {
		if n, err := strconv.Atoi(s); err == nil && n >= 0 {
			return time.Duration(max(n, 1)) * time.Second, true
		}
	}
	if h.Get("X-RateLimit-Remaining") == "0" {
		if d := primaryReset(h, now).Sub(now); d > 0 {
			return d, true
		}
		return time.Second, true
	}
	if status == http.StatusTooManyRequests || bytes.Contains(bytes.ToLower(body), []byte("rate limit")) {
		return core.RateLimitUnknownWait, true
	}
	return 0, false
}

func (c *Client) do(ctx context.Context, r request) (response, error) {
	var payload []byte
	if r.body != nil {
		b, err := json.Marshal(r.body)
		if err != nil {
			return response{}, err
		}
		payload = b
	}
	var lastErr error
	var limited time.Duration // the last answer was a rate limit with this wait
	for try := 0; try < Tries; try++ {
		if try > 0 {
			c.log.Debug("github retry", "method", r.method, "path", cleanPath(r.path), "try", try+1)
		}
		if err := c.checkRate(); err != nil {
			return response{}, err
		}
		resp, wait, err := c.once(ctx, r, payload)
		if err == nil {
			return resp, nil
		}
		lastErr = err
		limited = 0
		if wait > 0 && (resp.status == http.StatusForbidden || resp.status == http.StatusTooManyRequests) {
			limited = wait // once waits on a 403 or 429 only for a rate limit
			// Record even short waits before cancellation or sleep. A sibling
			// can fail while this request is waiting to retry.
			until := c.now().Add(wait)
			c.mu.Lock()
			if until.After(c.limitedUntil) {
				c.limitedUntil = until
			}
			c.mu.Unlock()
			if wait > InlineWait { // Never hold a broker tick for a long reset (issue #23).
				return response{}, &RateLimitError{Forge: "github", Until: until, Err: lastErr}
			}
		}
		if ctx.Err() != nil {
			return response{}, lastErr
		}
		if wait < 0 || try == Tries-1 {
			break
		}
		if wait == 0 {
			wait = c.backoff(try)
		}
		if err := c.sleep(ctx, wait); err != nil {
			return response{}, lastErr
		}
	}
	if limited > 0 {
		// Every try was a short rate limit wait: still a rate limit, not
		// the permission refusal a bare 403 reads as.
		return response{}, &RateLimitError{Forge: "github", Until: c.now().Add(limited), Err: lastErr}
	}
	return response{}, lastErr
}

// once sends one request. On failure it returns how long to wait before
// trying again (0: the usual jittered backoff), or -1 when the error is
// final.
func (c *Client) once(ctx context.Context, r request, payload []byte) (response, time.Duration, error) {
	token, err := c.getToken(ctx)
	if err != nil {
		return response{}, -1, err
	}
	var body io.Reader
	if payload != nil {
		body = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, r.method, c.base+r.path, body)
	if err != nil {
		return response{}, -1, fmt.Errorf("github: %s %s: %s", r.method, cleanPath(r.path), c.redact(err.Error()))
	}
	accept := r.accept
	if accept == "" {
		accept = "application/vnd.github+json"
	}
	req.Header.Set("Accept", accept)
	req.Header.Set("X-GitHub-Api-Version", apiVer)
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Authorization", "Bearer "+token)
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	var cached *etagEntry
	c.mu.Lock()
	started := c.rateSeq
	if r.conditional {
		cached = c.etags[r.path]
	}
	c.mu.Unlock()
	if cached != nil {
		req.Header.Set("If-None-Match", cached.etag)
	}
	hc := c.http
	if r.noRedirect {
		cp := *hc
		cp.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		hc = &cp
	}
	res, err := hc.Do(req)
	if err != nil {
		msg := err.Error()
		var ue *url.Error
		if errors.As(err, &ue) {
			msg = ue.Err.Error()
		}
		return response{}, 0, fmt.Errorf("github: %s %s: %s", r.method, cleanPath(r.path), c.redact(msg))
	}
	defer res.Body.Close()
	c.noteRate(res.Header, started)
	data, err := io.ReadAll(io.LimitReader(res.Body, maxBody))
	if err != nil {
		// A sibling can cancel the body read after GitHub sent Retry-After.
		// Preserve the limit and status so do records the cooldown.
		if wait, limited := c.rateLimited(res.StatusCode, res.Header, nil); limited {
			return response{status: res.StatusCode}, wait, &APIError{Method: r.method, Path: cleanPath(r.path), Status: res.StatusCode}
		}
		return response{}, 0, fmt.Errorf("github: %s %s: read body: %s", r.method, cleanPath(r.path), c.redact(err.Error()))
	}
	c.mu.Lock()
	c.stats.Requests++
	if res.StatusCode == http.StatusNotModified {
		c.stats.NotModified++
	}
	c.mu.Unlock()
	if c.log.Enabled(ctx, slog.LevelDebug) {
		c.log.DebugContext(ctx, "github", "method", r.method, "path", cleanPath(r.path), "status", res.StatusCode)
	}
	out := response{status: res.StatusCode, header: res.Header, body: data}
	switch {
	case res.StatusCode == http.StatusNotModified && cached != nil:
		out.status, out.body, out.entry = http.StatusOK, cached.body, cached
		return out, 0, nil
	case res.StatusCode < 400:
		if r.conditional && res.StatusCode == http.StatusOK {
			if et := res.Header.Get("ETag"); et != "" {
				out.entry = &etagEntry{etag: et, body: data}
				c.mu.Lock()
				c.etags[r.path] = out.entry
				c.mu.Unlock()
			}
		}
		return out, 0, nil
	}
	apiErr := &APIError{Method: r.method, Path: cleanPath(r.path), Status: res.StatusCode, Message: c.redact(message(data))}
	if res.StatusCode == http.StatusUnauthorized {
		c.mu.Lock()
		c.token = "" // the source may have a fresh one next time
		c.mu.Unlock()
		return out, -1, apiErr
	}
	if wait, ok := c.rateLimited(res.StatusCode, res.Header, data); ok {
		c.mu.Lock()
		c.stats.RateLimited++
		c.mu.Unlock()
		c.log.Info("github rate limited", "method", r.method, "path", cleanPath(r.path), "wait", wait.Round(time.Second).String())
		return out, wait, apiErr
	}
	if res.StatusCode >= 500 {
		return out, 0, apiErr
	}
	return out, -1, apiErr
}

// message pulls GitHub's error message out of a body, kept short.
func message(b []byte) string {
	var m struct {
		Message string `json:"message"`
	}
	if json.Unmarshal(b, &m) == nil && m.Message != "" {
		return truncate(m.Message, 200)
	}
	return ""
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}

func (c *Client) getJSON(ctx context.Context, path string, conditional bool, v any) error {
	res, err := c.do(ctx, request{method: http.MethodGet, path: path, conditional: conditional})
	if err != nil {
		return err
	}
	if res.status != http.StatusOK {
		return &APIError{Method: http.MethodGet, Path: cleanPath(path), Status: res.status}
	}
	if err := json.Unmarshal(res.body, v); err != nil {
		return fmt.Errorf("github: GET %s: bad JSON: %v", cleanPath(path), err)
	}
	return nil
}

func (c *Client) send(ctx context.Context, method, path string, body any, ok ...int) (response, error) {
	res, err := c.do(ctx, request{method: method, path: path, body: body})
	if errors.Is(err, core.ErrRateLimited) {
		return res, err // a rate limited 403 is never the 403 a caller expects
	}
	for _, s := range ok {
		if res.status == s || (err != nil && statusOf(err) == s) {
			return res, nil
		}
	}
	if err != nil {
		return res, err
	}
	return res, &APIError{Method: method, Path: cleanPath(path), Status: res.status, Message: c.redact(message(res.body))}
}

// pages GETs path (which must not carry page or per_page) one page at a
// time, calling each with the response; each returns how many items the
// page had. It stops at a short page and fails when maxPages pages are all
// full, so a truncated list is never mistaken for a complete one.
func (c *Client) pages(ctx context.Context, path string, conditional bool, each func(response) (int, error)) error {
	sep := "?"
	if strings.Contains(path, "?") {
		sep = "&"
	}
	for page := 1; page <= maxPages; page++ {
		p := path + sep + "per_page=" + strconv.Itoa(perPage) + "&page=" + strconv.Itoa(page)
		res, err := c.do(ctx, request{method: http.MethodGet, path: p, conditional: conditional})
		if err != nil {
			return err
		}
		if res.status != http.StatusOK {
			return &APIError{Method: http.MethodGet, Path: cleanPath(path), Status: res.status}
		}
		n, err := each(res)
		if err != nil {
			return fmt.Errorf("github: GET %s: bad JSON: %v", cleanPath(path), err)
		}
		if n < perPage {
			return nil
		}
	}
	return fmt.Errorf("github: GET %s: more than %d items; the list is truncated", cleanPath(path), maxPages*perPage)
}

// forgetExact drops the cached body of one path.
func (c *Client) forgetExact(path string) {
	c.mu.Lock()
	delete(c.etags, path)
	c.mu.Unlock()
}

// forget drops cached bodies whose path starts with prefix.
func (c *Client) forget(prefix string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for k := range c.etags {
		if strings.HasPrefix(k, prefix) {
			delete(c.etags, k)
		}
	}
}

// repoPath validates "owner/name" and returns "/repos/owner/name".
func repoPath(repo string) (string, error) {
	owner, name, ok := strings.Cut(repo, "/")
	if !ok || owner == "" || name == "" || strings.Contains(name, "/") || !safeSeg(owner) || !safeSeg(name) {
		return "", fmt.Errorf("github: repo %q must be owner/name", repo)
	}
	return "/repos/" + owner + "/" + name, nil
}

func safeSeg(s string) bool {
	if s == "." || s == ".." {
		return false
	}
	for _, r := range s {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' || r == '.') {
			return false
		}
	}
	return true
}

// escapePath escapes each segment of a repo file path.
func escapePath(p string) (string, error) {
	p = strings.Trim(p, "/")
	if p == "" {
		return "", nil
	}
	segs := strings.Split(p, "/")
	for i, s := range segs {
		if s == "" || s == "." || s == ".." {
			return "", fmt.Errorf("github: bad path %q", p)
		}
		segs[i] = url.PathEscape(s)
	}
	return strings.Join(segs, "/"), nil
}
