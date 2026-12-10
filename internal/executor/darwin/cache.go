package darwin

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/Students-of-Local/tentmaker/internal/core"
	"github.com/Students-of-Local/tentmaker/internal/repocache"
)

var _ core.RepoCacher = (*Executor)(nil)

// CachesRepos implements core.RepoCacher.
func (e *Executor) CachesRepos() bool {
	return e.cache != nil && e.cache.Enabled()
}

func (e *Executor) cacheInUse() (map[string]bool, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make(map[string]bool, len(e.cacheHolders))
	for k := range e.cacheHolders {
		out[k] = true
	}
	return out, nil
}

// claimCache acquires an exclusive writer lock on repo's host cache folder
// for job name and returns its path, or "" if the job runs cold. Copy-mode
// jobs and concurrent second VMs of the same repo run cold so two VMs never
// mount one read-write VirtioFS tree simultaneously (e.g. Xcode build.db).
func (e *Executor) claimCache(name string, repo core.CacheRepo) string {
	if repo.IsZero() || repo.Copy || !e.CachesRepos() {
		return ""
	}
	key, err := repocache.Key(repo)
	if err != nil {
		return ""
	}
	e.mu.Lock()
	if holder, busy := e.cacheHolders[key]; busy && holder != name {
		e.mu.Unlock()
		e.log.Info("job runs without its repo cache: another VM holds it", "name", name, "repo", repo.Repo, "holder", holder)
		return ""
	}
	e.cacheHolders[key] = name
	e.cacheRepos[name] = repo
	e.mu.Unlock()

	uid, gid := os.Geteuid(), os.Getegid()
	dir, err := e.cache.Prepare(repo, uid, gid)
	if err != nil {
		e.mu.Lock()
		if e.cacheHolders[key] == name {
			delete(e.cacheHolders, key)
		}
		delete(e.cacheRepos, name)
		e.mu.Unlock()
		e.log.Warn("job runs without its repo cache", "name", name, "repo", repo.Repo, "error", err)
		return ""
	}
	return dir
}

// releaseCache drops name's exclusive cache lock and enforces the repo cache
// size cap. Safe to call more than once.
func (e *Executor) releaseCache(name string) {
	e.mu.Lock()
	repo, ok := e.cacheRepos[name]
	if ok {
		delete(e.cacheRepos, name)
		for k, h := range e.cacheHolders {
			if h == name {
				delete(e.cacheHolders, k)
			}
		}
	}
	e.mu.Unlock()
	if !ok || e.cache == nil {
		return
	}
	if evicted, err := e.cache.Done(repo); err != nil {
		e.log.Warn("repo cache eviction", "error", err)
	} else if len(evicted) > 0 {
		e.log.Info("repo caches evicted", "repos", strings.Join(evicted, " "))
	}
}

// appleSpeedEnvBlock returns shell lines that cut common per-job stalls on
// macOS guests (Homebrew auto-updates/cleanups, CocoaPods analytics, Fastlane
// update checks) and pass the slot CPU cap to Xcode, even on cold runs.
func appleSpeedEnvBlock(guestOS string, workers int) string {
	if guestOS != "macos" {
		return ""
	}
	var b strings.Builder
	b.WriteString("export HOMEBREW_NO_AUTO_UPDATE=1\n")
	b.WriteString("export HOMEBREW_NO_INSTALL_CLEANUP=1\n")
	b.WriteString("export HOMEBREW_NO_ENV_HINTS=1\n")
	b.WriteString("export COCOAPODS_DISABLE_STATS=1\n")
	b.WriteString("export FASTLANE_SKIP_UPDATE_CHECK=1\n")
	b.WriteString("export NSUnbufferedIO=YES\n")
	b.WriteString("export SWIFT_DETERMINISTIC_HASHING=1\n")
	if workers > 0 {
		b.WriteString("export IDEBuildOperationMaxNumberOfConcurrentCompileTasks=")
		b.WriteString(strconv.Itoa(workers))
		b.WriteByte('\n')
	}
	return b.String()
}

// cacheEnvBlock returns shell lines that point mobile and general build
// caches into the mounted VirtioFS repo cache when present inside the guest.
func cacheEnvBlock(guestOS string) string {
	root := "/mnt/shared/tentmaker-cache"
	extra := ""
	if guestOS == "macos" {
		root = "/Volumes/My Shared Files/tentmaker-cache"
		extra = `  export TENTMAKER_SPM_CLONED_PACKAGES="$TENTMAKER_CACHE_DIR/spm-checkouts"
  export CLANG_MODULE_CACHE_PATH="$TENTMAKER_CACHE_DIR/clang-modules"
  export SWIFTPM_MODULECACHE_OVERRIDE="$TENTMAKER_CACHE_DIR/clang-modules"
  mkdir -p "$TENTMAKER_DERIVED_DATA" "$SWIFTPM_CACHE_PATH" "$TENTMAKER_SPM_CLONED_PACKAGES" "$CLANG_MODULE_CACHE_PATH" "$COCOAPODS_CACHE_DIR" "$HOMEBREW_CACHE" 2>/dev/null || true
`
	}
	return `if [ -d "` + root + `" ]; then
  export TENTMAKER_CACHE_DIR="` + root + `"
  export TENTMAKER_DERIVED_DATA="$TENTMAKER_CACHE_DIR/derived-data"
  export SWIFTPM_CACHE_PATH="$TENTMAKER_CACHE_DIR/swiftpm"
  export COCOAPODS_CACHE_DIR="$TENTMAKER_CACHE_DIR/cocoapods"
  export HOMEBREW_CACHE="$TENTMAKER_CACHE_DIR/homebrew"
  export GRADLE_USER_HOME="$TENTMAKER_CACHE_DIR/gradle"
  export ANDROID_USER_HOME="$TENTMAKER_CACHE_DIR/android"
  export PUB_CACHE="$TENTMAKER_CACHE_DIR/pub"
  export GOCACHE="$TENTMAKER_CACHE_DIR/go-build"
  export GOMODCACHE="$TENTMAKER_CACHE_DIR/go-mod"
  export CARGO_HOME="$TENTMAKER_CACHE_DIR/cargo"
  export npm_config_cache="$TENTMAKER_CACHE_DIR/npm"
  export PIP_CACHE_DIR="$TENTMAKER_CACHE_DIR/pip"
  export UV_CACHE_DIR="$TENTMAKER_CACHE_DIR/uv"
  export PNPM_STORE_DIR="$TENTMAKER_CACHE_DIR/pnpm"
  export BUN_INSTALL_CACHE_DIR="$TENTMAKER_CACHE_DIR/bun"
  export XDG_CACHE_HOME="$TENTMAKER_CACHE_DIR/xdg"
` + extra + `fi
`
}

func (e *Executor) initRepoCache() {
	if e.o.CacheDir == "" {
		return
	}
	e.cache = repocache.New(repocache.Options{
		Root:  filepath.Join(e.o.CacheDir, "repos"),
		Max:   e.o.CacheMax,
		Chown: e.t.Lchown,
		InUse: e.cacheInUse,
		Now:   e.o.Now,
		Owner: -1,
	})
}
