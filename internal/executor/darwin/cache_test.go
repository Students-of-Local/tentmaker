//go:build !windows

package darwin

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Students-of-Local/tentmaker/internal/core"
	"github.com/Students-of-Local/tentmaker/internal/mobile"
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
		`TENTMAKER_SPM_CLONED_PACKAGES="$TENTMAKER_CACHE_DIR/spm-checkouts"`,
		`CLANG_MODULE_CACHE_PATH="$TENTMAKER_CACHE_DIR/clang-modules"`,
		`SWIFTPM_MODULECACHE_OVERRIDE="$TENTMAKER_CACHE_DIR/clang-modules"`,
		`COCOAPODS_CACHE_DIR="$TENTMAKER_CACHE_DIR/cocoapods"`,
		`GRADLE_USER_HOME="$TENTMAKER_CACHE_DIR/gradle"`,
		`PUB_CACHE="$TENTMAKER_CACHE_DIR/pub"`,
		`HOMEBREW_NO_AUTO_UPDATE=1`,
		`COCOAPODS_DISABLE_STATS=1`,
		`FASTLANE_SKIP_UPDATE_CHECK=1`,
		`NSUnbufferedIO=YES`,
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

func TestAppleSpeedEnvAlwaysSetOnMacOSColdRun(t *testing.T) {
	sc := runnerScript(runnerPin("macos"), "macos", 6, false, false)
	for _, want := range []string{
		"export TENTMAKER_JOBS=6",
		"export HOMEBREW_NO_AUTO_UPDATE=1",
		"export HOMEBREW_NO_INSTALL_CLEANUP=1",
		"export HOMEBREW_NO_ENV_HINTS=1",
		"export COCOAPODS_DISABLE_STATS=1",
		"export FASTLANE_SKIP_UPDATE_CHECK=1",
		"export NSUnbufferedIO=YES",
		"export SWIFT_DETERMINISTIC_HASHING=1",
		"export IDEBuildOperationMaxNumberOfConcurrentCompileTasks=6",
	} {
		if !strings.Contains(sc, want) {
			t.Errorf("cold macOS runner script missing %q:\n%s", want, sc)
		}
	}
	linuxSc := runnerScript(runnerPin("linux"), "linux", 4, false, false)
	if strings.Contains(linuxSc, "HOMEBREW_NO_AUTO_UPDATE") {
		t.Errorf("linux runner script should not emit macOS speed env:\n%s", linuxSc)
	}
}

func TestResolveImagePrefersLocalIOSBaseVMWhenPresent(t *testing.T) {
	v := newTenv(t)
	ctx := context.Background()
	iosDir := mobile.IOSToolchainDir(filepath.Join(v.o.StateDir, "tools"))
	must(t, os.MkdirAll(iosDir, 0o755))
	b, err := json.Marshal(mobile.IOSMeta{
		XcodeVersion: "16.2",
		XcodeMajor:   "16",
		BaseVMName:   "tmbase-ios-xcode-16",
	})
	must(t, err)
	must(t, os.WriteFile(filepath.Join(iosDir, "tentmaker-toolchain.json"), b, 0o644))

	// Falls back to pinned ImageMacOS when tmbase-ios-xcode-16 is absent in Tart.
	if got := v.e.resolveImage(ctx, core.Platform{OS: "macos", Arch: "arm64"}); got != ImageMacOS {
		t.Fatalf("resolveImage without local VM = %q, want %q", got, ImageMacOS)
	}

	// Prefers tmbase-ios-xcode-16 once present in local Tart storage.
	v.f.vms["tmbase-ios-xcode-16"] = true
	if got := v.e.resolveImage(ctx, core.Platform{OS: "macos", Arch: "arm64"}); got != "tmbase-ios-xcode-16" {
		t.Fatalf("resolveImage with local iOS base VM = %q, want tmbase-ios-xcode-16", got)
	}
	// Never overrides linux/arm64.
	if got := v.e.resolveImage(ctx, core.Platform{OS: "linux", Arch: "arm64"}); got != ImageLinux {
		t.Fatalf("resolveImage for linux/arm64 = %q, want %q", got, ImageLinux)
	}
}
