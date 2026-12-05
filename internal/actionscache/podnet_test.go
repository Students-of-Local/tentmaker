package actionscache

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/baney75/tentmaker/internal/core"
)

func newPodnetClient(t *testing.T, h *harness, asPodnet bool) *http.Client {
	t.Helper()
	tag := PodnetJob
	if !asPodnet {
		tag = "tm-other-1"
	}
	return &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				// Route host.containers.internal to the test server's loopback listener.
				target := h.svc.Addr()
				c, err := (&net.Dialer{}).DialContext(ctx, "tcp", target)
				if err != nil {
					return nil, err
				}
				la := c.LocalAddr().(*net.TCPAddr)
				h.mu.Lock()
				h.ports[uint16(la.Port)] = tag
				h.mu.Unlock()
				return c, nil
			},
		},
	}
}

func newPodnetHarness(t *testing.T) *harness {
	t.Helper()
	h := newHarness(t, Options{})
	// Wrap JobOf so PodnetJob passes through (newHarness checks jobs list).
	orig := h.svc.o.JobOf
	h.svc.o.JobOf = func(remote, local netip.AddrPort, jobs []string) (string, bool) {
		h.mu.Lock()
		tag := h.ports[remote.Port()]
		h.mu.Unlock()
		if tag == PodnetJob {
			return PodnetJob, true
		}
		return orig(remote, local, jobs)
	}
	return h
}

func podnetPost(t *testing.T, client *http.Client, host, method string, body any) (*http.Response, []byte) {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodPost, "http://"+host+cachePrefix+method, bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	req.Host = host
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	out, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp, out
}

// A container connecting through podnet with Host: host.containers.internal
// saves and restores entries against the active job's repo cache, and every
// signed blob URL keeps host.containers.internal so the container can reach it.
func TestPodnetContainerCacheRoundTrip(t *testing.T) {
	h := newPodnetHarness(t)
	h.job("tm-box-1", BranchScope("main"), BranchScope("main"), Write, token(rw("refs/heads/main")))
	client := newPodnetClient(t, h, true)
	const host = PodnetHost + ":7437"
	payload := []byte("container cached artifact payload 1234567890")

	resp, raw := podnetPost(t, client, host, "CreateCacheEntry", createReq{Key: "npm-linux-abc", Version: "v1"})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("create status %d: %s", resp.StatusCode, raw)
	}
	var cr createResp
	if err := json.Unmarshal(raw, &cr); err != nil || !cr.OK {
		t.Fatalf("create failed: %+v (%s)", cr, raw)
	}
	if !strings.HasPrefix(cr.SignedUploadURL, "http://"+host+uploadPrefix) {
		t.Fatalf("upload URL = %q, want http://%s%s...", cr.SignedUploadURL, host, uploadPrefix)
	}
	putReq, err := http.NewRequest(http.MethodPut, cr.SignedUploadURL, bytes.NewReader(payload))
	if err != nil {
		t.Fatal(err)
	}
	putResp, err := client.Do(putReq)
	if err != nil {
		t.Fatal(err)
	}
	putResp.Body.Close()
	if putResp.StatusCode != http.StatusCreated {
		t.Fatalf("upload status %d, want 201", putResp.StatusCode)
	}

	resp, raw = podnetPost(t, client, host, "FinalizeCacheEntryUpload", finalizeReq{
		Key: "npm-linux-abc", Version: "v1", SizeBytes: flexInt64(len(payload)),
	})
	var fr finalizeResp
	if err := json.Unmarshal(raw, &fr); err != nil || !fr.OK {
		t.Fatalf("finalize failed (%d): %s", resp.StatusCode, raw)
	}

	resp, raw = podnetPost(t, client, host, "GetCacheEntryDownloadURL", downloadReq{Key: "npm-linux-abc", Version: "v1"})
	var dr downloadResp
	if err := json.Unmarshal(raw, &dr); err != nil || !dr.OK {
		t.Fatalf("lookup failed (%d): %s", resp.StatusCode, raw)
	}
	if !strings.HasPrefix(dr.SignedDownloadURL, "http://"+host+blobPrefix) {
		t.Fatalf("download URL = %q, want http://%s%s...", dr.SignedDownloadURL, host, blobPrefix)
	}
	getResp, err := client.Get(dr.SignedDownloadURL)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(getResp.Body)
	getResp.Body.Close()
	if getResp.StatusCode != http.StatusOK || !bytes.Equal(got, payload) {
		t.Fatalf("download %d %q, want %q", getResp.StatusCode, got, payload)
	}
}

// A non-podnet caller sending Host: host.containers.internal is refused with
// 403, preserving the DNS-rebinding fence.
func TestPodnetHostRefusedFromNonPodnetConnection(t *testing.T) {
	h := newPodnetHarness(t)
	h.job("tm-other-1", BranchScope("main"), BranchScope("main"), Write, token(rw("refs/heads/main")))
	client := newPodnetClient(t, h, false)
	resp, raw := podnetPost(t, client, PodnetHost+":7437", "GetCacheEntryDownloadURL", downloadReq{Key: "k", Version: "v1"})
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("non-podnet Host=%s got %d (%s), want 403", PodnetHost, resp.StatusCode, raw)
	}
}

// When two jobs share a device, podnet fails closed: mixed refs narrow to
// read-only on the default branch (no writes, no PR-branch reads), and
// differing repos get no cache at all.
func TestPodnetMultiJobIsolation(t *testing.T) {
	h := newPodnetHarness(t)
	// Seed main and feat entries via direct per-job connections.
	jMain := h.job("tm-box-1", BranchScope("main"), BranchScope("main"), Write, token(rw("refs/heads/main")))
	if ok, msg := jMain.save("main-key", "v1", []byte("main-data"), 1<<20); !ok {
		t.Fatalf("seed main: %s", msg)
	}
	jFeat := h.job("tm-box-2", RefScope("pull_request", "feat"), BranchScope("main"), Write, token(rw("refs/pull/head/feat")))
	if ok, msg := jFeat.save("feat-key", "v1", []byte("feat-data"), 1<<20); !ok {
		t.Fatalf("seed feat: %s", msg)
	}

	client := newPodnetClient(t, h, true)
	const host = PodnetHost + ":7437"

	// Mixed refs running together: default branch readable, PR branch hidden, writes denied.
	_, raw := podnetPost(t, client, host, "GetCacheEntryDownloadURL", downloadReq{Key: "main-key", Version: "v1"})
	var dr downloadResp
	if err := json.Unmarshal(raw, &dr); err != nil || !dr.OK {
		t.Fatalf("mixed-ref podnet could not read default branch: %s", raw)
	}
	_, raw = podnetPost(t, client, host, "GetCacheEntryDownloadURL", downloadReq{Key: "feat-key", Version: "v1"})
	dr = downloadResp{}
	if err := json.Unmarshal(raw, &dr); err != nil || dr.OK {
		t.Fatalf("mixed-ref podnet read a PR branch entry: %s", raw)
	}
	_, raw = podnetPost(t, client, host, "CreateCacheEntry", createReq{Key: "sneaky-write", Version: "v1"})
	var cr createResp
	if err := json.Unmarshal(raw, &cr); err != nil || cr.OK || !strings.HasPrefix(cr.Message, denied) {
		t.Fatalf("mixed-ref podnet allowed write: %s", raw)
	}

	// Differing repos: fail closed to 404.
	if err := h.svc.Grant(Binding{
		Job: "tm-box-2", Repo: core.CacheRepo{Forge: "github", Repo: "baney75/other"},
		Ref: BranchScope("main"), Default: BranchScope("main"), Access: Write, Store: h.store, Confirmed: true,
	}); err != nil {
		t.Fatal(err)
	}
	resp, raw := podnetPost(t, client, host, "GetCacheEntryDownloadURL", downloadReq{Key: "main-key", Version: "v1"})
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("cross-repo podnet got %d (%s), want 404", resp.StatusCode, raw)
	}
}

func TestProcPeersMatchesPodnetCgroup(t *testing.T) {
	dir := t.TempDir()
	proc := filepath.Join(dir, "proc")
	cg := filepath.Join(dir, "cg")
	write := func(p, s string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(proc, "net", "tcp"), strings.Join([]string{
		"  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode",
		"   0: 0100007F:9C40 0100007F:1D0C 01 00000000:00000000 00:00000000 00:00000000  1001        0 7777 1 0 20 4 30 10 -1",
	}, "\n")+"\n")
	write(filepath.Join(proc, "net", "tcp6"), "  sl  local_address remote_address st\n")
	write(filepath.Join(cg, "job-a", "cgroup.procs"), "100\n")
	write(filepath.Join(cg, "podnet", "cgroup.procs"), "300\n")
	if err := os.MkdirAll(filepath.Join(proc, "300", "fd"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("socket:[7777]", filepath.Join(proc, "300", "fd", fmt.Sprint(0))); err != nil {
		t.Fatal(err)
	}
	p := ProcPeers{
		Proc:         proc,
		Cgroup:       func(j string) string { return filepath.Join(cg, j) },
		PodnetCgroup: func() string { return filepath.Join(cg, "podnet") },
	}
	got, ok := p.JobOf(netip.MustParseAddrPort("127.0.0.1:40000"), netip.MustParseAddrPort("127.0.0.1:7436"), []string{"job-a"})
	if !ok || got != PodnetJob {
		t.Fatalf("JobOf = %q %v, want %q true", got, ok, PodnetJob)
	}
}
