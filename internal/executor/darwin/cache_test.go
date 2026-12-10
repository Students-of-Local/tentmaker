//go:build !windows

package darwin

import (
	"context"
	"strings"
	"testing"

	"github.com/baney75/tentmaker/internal/core"
)

func TestDarwinRepoCacheExclusiveMountAndRelease(t *testing.T) {
	v := newTenv(t)
	ctx := context.Background()
	if !v.e.CachesRepos() {
		t.Fatal("expected darwin executor to enable repo caching by default")
	}

	s1 := spec("job-ios-1", "", "macos")
	s1.Cache = core.CacheRepo{Forge: "github", Repo: "acme/ios-app"}
	must(t, v.e.Start(ctx, s1))

	run1 := strings.Join(v.f.spawn(0).c.Args, " ")
	if !strings.Contains(run1, "--dir=tentmaker-cache:") {
		t.Fatalf("first VM lacks VirtioFS cache mount:\n%s", run1)
	}
	script1 := v.f.spawn(1).c.Args[5]
	for _, want := range []string{
		`TENTMAKER_DERIVED_DATA="$TENTMAKER_CACHE_DIR/derived-data"`,
		`SWIFTPM_CACHE_PATH="$TENTMAKER_CACHE_DIR/swiftpm"`,
		`COCOAPODS_CACHE_DIR="$TENTMAKER_CACHE_DIR/cocoapods"`,
		`GRADLE_USER_HOME="$TENTMAKER_CACHE_DIR/gradle"`,
		`PUB_CACHE="$TENTMAKER_CACHE_DIR/pub"`,
	} {
		if !strings.Contains(script1, want) {
			t.Errorf("runner script lacks %q:\n%s", want, script1)
		}
	}

	// Second concurrent VM for the same repo must NOT mount :rw concurrently.
	s2 := spec("job-ios-2", "", "macos")
	s2.Cache = s1.Cache
	must(t, v.e.Start(ctx, s2))
	run2 := strings.Join(v.f.spawn(2).c.Args, " ")
	if strings.Contains(run2, "--dir=tentmaker-cache:") {
		t.Fatalf("second concurrent VM mounted same repo cache concurrently:\n%s", run2)
	}

	// Copy-mode job also runs without mounting the shared repo cache.
	v.f.spawn(1).proc.exit(0)
	waitState(t, v.e, "job-ios-1", core.ExecExited)
	s3 := spec("job-copy", "", "macos")
	s3.Cache = core.CacheRepo{Forge: "github", Repo: "acme/ios-app", Copy: true}
	must(t, v.e.Start(ctx, s3))
	run3 := strings.Join(v.f.spawn(4).c.Args, " ")
	if strings.Contains(run3, "--dir=tentmaker-cache:") {
		t.Fatalf("copy-mode VM mounted repo cache directly:\n%s", run3)
	}

	// After job-ios-1 finished, the lock is released so a fresh trusted job gets it again.
	v.f.spawn(3).proc.exit(0)
	waitState(t, v.e, "job-ios-2", core.ExecExited)
	v.f.spawn(5).proc.exit(0)
	waitState(t, v.e, "job-copy", core.ExecExited)

	s4 := spec("job-ios-3", "", "macos")
	s4.Cache = s1.Cache
	must(t, v.e.Start(ctx, s4))
	run4 := strings.Join(v.f.spawn(6).c.Args, " ")
	if !strings.Contains(run4, "--dir=tentmaker-cache:") {
		t.Fatalf("subsequent VM did not reclaim released repo cache:\n%s", run4)
	}
	v.f.spawn(7).proc.exit(0)
	waitState(t, v.e, "job-ios-3", core.ExecExited)
}

func TestDarwinRepoCacheDisabledWhenCacheMaxNegative(t *testing.T) {
	v := newTenv(t)
	v.o.CacheMax = -1
	v.e = New(v.o)
	if v.e.CachesRepos() {
		t.Fatal("expected CachesRepos() == false when CacheMax < 0")
	}
}
