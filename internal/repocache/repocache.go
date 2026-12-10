// Package repocache keeps each repo's persistent build cache on a device:
// Go's build and module caches, npm, pip and cargo downloads, and the tool
// cache setup actions fill. Jobs used to start with all of them empty, so
// every job downloaded and compiled everything again.
//
// Layout: <root>/<key>/, one folder per repo, where <root> is owned by the
// daemon (root) with mode 0700, so no job can walk from one repo's cache to
// another's. A repo's folder belongs to the CI user and reaches a job only
// through a bind mount the executor sets up for that job. The folder name is
// a hash of the forge and repo, so names never nest (GitLab's group/sub/name
// can't land inside group/sub's cache).
//
// Each repo may also have a container store (podman's images, layers and
// build cache) at <root>/.containers/<key>/storage. Every folder above it is
// the daemon's, so a job can't swap a path on the way to it for a symlink:
// the executor bind-mounts it by path. It counts toward the repo's size and
// leaves with the repo.
//
// The total is capped. After a job, the store measures that repo's folders
// and deletes whole repos, least recently used first, until the total fits;
// a repo with a job on the host is never deleted.
//
// A job the daemon can't trust yet gets a private copy instead, at
// <root>/.copies/<runner>/. The copy is promoted (swapped in for the repo's
// folder) once the job is verified, or dropped. Copies are transient: they
// never count toward the cap and are never evicted.
package repocache

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Students-of-Local/tentmaker/internal/config"
	"github.com/Students-of-Local/tentmaker/internal/core"
)

// DefaultMax is the cap when Options.Max is zero (config cache_max).
const DefaultMax = 10 << 30

const indexName = "index.json"

// containersName is the root-owned folder in Root that holds each repo's
// container store. It never matches keyRe.
const containersName = ".containers"

// copiesName is the root-owned folder in Root that holds the private
// copies jobs run on. It never matches keyRe.
const copiesName = ".copies"

var keyRe = regexp.MustCompile(`^[0-9a-f]{32}$`)

// Options configure a Store.
type Options struct {
	Root string // <cache_dir>/repos
	Max  int64  // total bytes; 0 means DefaultMax, below 0 means no cache
	// Chown hands a repo's folder to the CI user (Lchown in production).
	Chown func(path string, uid, gid int) error
	// InUse returns the keys of repos that have a job on the host. The store
	// calls it under its lock, right before it deletes anything, so a job
	// that registers itself before Prepare is never evicted under its feet.
	// An error means no eviction.
	InUse func() (map[string]bool, error)
	Now   func() time.Time
	// Owner is the uid that must own Root (the daemon's: root). Tests set
	// their own; -1 means os.Geteuid().
	Owner int
	// CopyTree copies each of srcs into the folder dst (cp -a in
	// production). Without it Copy fails.
	CopyTree func(ctx context.Context, srcs []string, dst string) error
	// FreeDisk returns the free bytes on path's file system. Without it
	// Copy fails.
	FreeDisk func(path string) (int64, error)
	// MinFree is how many bytes must stay free after a copy.
	MinFree int64
}

// Store is one device's repo caches.
type Store struct {
	o  Options
	mu sync.Mutex
	// copying counts the copies being taken of each key.
	copying map[string]int
	// reserved is the bytes the copies being taken will need.
	reserved int64
}

type entry struct {
	Forge    string    `json:"forge"`
	Repo     string    `json:"repo"`
	LastUsed time.Time `json:"last_used"`
	Bytes    int64     `json:"bytes"`
}

type index struct {
	Repos map[string]*entry `json:"repos"`
}

// New returns a Store. It touches nothing until a method is called.
func New(o Options) *Store {
	if o.Max == 0 {
		o.Max = DefaultMax
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Owner < 0 {
		o.Owner = os.Geteuid()
	}
	if o.InUse == nil {
		o.InUse = func() (map[string]bool, error) { return nil, errors.New("no in-use source") }
	}
	return &Store{o: o, copying: map[string]int{}}
}

// Enabled reports whether the store keeps caches at all.
func (s *Store) Enabled() bool { return s != nil && s.o.Max > 0 && s.o.Root != "" }

// Key is the folder name for a repo: the first 128 bits of the SHA-256 of
// the lowercased forge and repo. Forges compare repo names without case.
func Key(c core.CacheRepo) (string, error) {
	if c.IsZero() {
		return "", errors.New("no repo named")
	}
	for _, v := range []string{c.Forge, c.Repo} {
		if strings.ContainsAny(v, "\x00\n") || len(v) > 512 {
			return "", fmt.Errorf("bad cache name %q", trunc(v, 60))
		}
	}
	sum := sha256.Sum256([]byte(strings.ToLower(c.Forge) + "\x00" + strings.ToLower(c.Repo)))
	return hex.EncodeToString(sum[:16]), nil
}

// Path returns where repo c's cache lives on the host.
func (s *Store) Path(c core.CacheRepo) (string, error) {
	k, err := Key(c)
	if err != nil {
		return "", err
	}
	return filepath.Join(s.o.Root, k), nil
}

// ensureRoot makes Root a real folder owned by the daemon with mode 0700,
// or says why it can't be used.
func (s *Store) ensureRoot() error {
	if err := os.MkdirAll(filepath.Dir(s.o.Root), 0o755); err != nil {
		return err
	}
	if err := os.Mkdir(s.o.Root, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	fi, err := os.Lstat(s.o.Root)
	if err != nil {
		return err
	}
	if !fi.IsDir() {
		return fmt.Errorf("%s is not a folder", s.o.Root)
	}
	if uid, ok := ownerOf(fi); ok && uid != s.o.Owner {
		return fmt.Errorf("%s is owned by uid %d, not %d; refusing to share caches through it", s.o.Root, uid, s.o.Owner)
	}
	if fi.Mode().Perm() != 0o700 {
		if err := os.Chmod(s.o.Root, 0o700); err != nil {
			return err
		}
	}
	return nil
}

// Prepare makes repo c's folder (owned by uid:gid, mode 0700), marks the
// repo used now and returns the folder. Call it after the job is
// registered with InUse.
func (s *Store) Prepare(c core.CacheRepo, uid, gid int) (string, error) {
	if !s.Enabled() {
		return "", errors.New("the repo cache is off")
	}
	k, err := Key(c)
	if err != nil {
		return "", err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ensureRoot(); err != nil {
		return "", fmt.Errorf("repo cache: %w", err)
	}
	dir := filepath.Join(s.o.Root, k)
	if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return "", fmt.Errorf("repo cache: %w", err)
	}
	fi, err := os.Lstat(dir)
	if err != nil {
		return "", fmt.Errorf("repo cache: %w", err)
	}
	if !fi.IsDir() {
		return "", fmt.Errorf("repo cache: %s is not a folder", dir)
	}
	if s.o.Chown != nil {
		if err := s.o.Chown(dir, uid, gid); err != nil {
			return "", fmt.Errorf("repo cache: chown %s: %w", dir, err)
		}
	}
	idx := s.load()
	e := idx.Repos[k]
	if e == nil {
		e = &entry{}
		idx.Repos[k] = e
	}
	e.Forge, e.Repo, e.LastUsed = c.Forge, c.Repo, s.o.Now().UTC()
	if err := s.save(idx); err != nil {
		return "", fmt.Errorf("repo cache: %w", err)
	}
	return dir, nil
}

// Done records repo c's size after a job and evicts. It returns the repos
// it deleted.
func (s *Store) Done(c core.CacheRepo) ([]string, error) {
	if !s.Enabled() {
		return nil, nil
	}
	k, err := Key(c)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	idx := s.load()
	if e := idx.Repos[k]; e != nil {
		e.Bytes = s.repoUsage(k)
	}
	return s.evictLocked(idx)
}

// Evict deletes least recently used repos until the total fits the cap.
func (s *Store) Evict() ([]string, error) {
	if !s.Enabled() {
		return nil, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.evictLocked(s.load())
}

func (s *Store) evictLocked(idx *index) ([]string, error) {
	// Folders the index doesn't know (a lost index) are measured and go
	// first; index entries with no folder are dropped.
	ents, err := os.ReadDir(s.o.Root)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	onDisk := map[string]bool{}
	for _, d := range ents {
		if keyRe.MatchString(d.Name()) {
			onDisk[d.Name()] = true
		}
	}
	if cents, err := os.ReadDir(filepath.Join(s.o.Root, containersName)); err == nil {
		for _, d := range cents {
			if keyRe.MatchString(d.Name()) {
				onDisk[d.Name()] = true
			}
		}
	}
	for k := range onDisk {
		if idx.Repos[k] == nil {
			idx.Repos[k] = &entry{Bytes: s.repoUsage(k)}
		}
	}
	var total int64
	keys := make([]string, 0, len(idx.Repos))
	for k, e := range idx.Repos {
		if !onDisk[k] {
			delete(idx.Repos, k)
			continue
		}
		total += e.Bytes
		keys = append(keys, k)
	}
	var evicted []string
	if total > s.o.Max {
		inUse, err := s.o.InUse()
		if err != nil {
			_ = s.save(idx)
			return nil, fmt.Errorf("repo cache: can't tell which repos have jobs, so nothing is evicted: %w", err)
		}
		sort.Slice(keys, func(a, b int) bool {
			ea, eb := idx.Repos[keys[a]], idx.Repos[keys[b]]
			if !ea.LastUsed.Equal(eb.LastUsed) {
				return ea.LastUsed.Before(eb.LastUsed)
			}
			return keys[a] < keys[b]
		})
		name := func(k string) string {
			if r := idx.Repos[k].Repo; r != "" {
				return r
			}
			return k
		}
		// Container stores go first, least recently used first: their
		// images can be pulled again, and a repo's own store must not push
		// its build cache out.
		for _, k := range keys {
			if total <= s.o.Max {
				break
			}
			dir := s.containersKeyDir(k)
			if _, err := os.Lstat(dir); inUse[k] || s.copying[k] > 0 || err != nil {
				continue
			}
			n := usage(dir)
			if err := os.RemoveAll(dir); err != nil {
				_ = s.save(idx)
				return evicted, fmt.Errorf("repo cache: evict %s's container store: %w", k, err)
			}
			total -= n
			e := idx.Repos[k]
			if e.Bytes -= n; e.Bytes < 0 {
				e.Bytes = 0
			}
			if _, err := os.Lstat(filepath.Join(s.o.Root, k)); errors.Is(err, fs.ErrNotExist) {
				evicted = append(evicted, name(k))
				delete(idx.Repos, k)
			} else {
				evicted = append(evicted, name(k)+" (container store)")
			}
		}
		for _, k := range keys {
			if total <= s.o.Max {
				break
			}
			if inUse[k] || s.copying[k] > 0 || idx.Repos[k] == nil {
				continue
			}
			e := idx.Repos[k]
			for _, dir := range []string{filepath.Join(s.o.Root, k), s.containersKeyDir(k)} {
				if err := os.RemoveAll(dir); err != nil {
					_ = s.save(idx)
					return evicted, fmt.Errorf("repo cache: evict %s: %w", k, err)
				}
			}
			total -= e.Bytes
			evicted = append(evicted, name(k))
			delete(idx.Repos, k)
		}
	}
	return evicted, s.save(idx)
}

// Usage is the total the index knows, in bytes.
func (s *Store) Usage() int64 {
	if !s.Enabled() {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var n int64
	for _, e := range s.load().Repos {
		n += e.Bytes
	}
	return n
}

// Size is what the index last measured for repo c's cache, 0 when it
// doesn't know.
func (s *Store) Size(c core.CacheRepo) int64 {
	if !s.Enabled() {
		return 0
	}
	k, err := Key(c)
	if err != nil {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if e := s.load().Repos[k]; e != nil {
		return e.Bytes
	}
	return 0
}

// load reads the index; a missing or unreadable one starts empty (the
// folders on disk are measured again at the next eviction).
func (s *Store) load() *index {
	idx := &index{Repos: map[string]*entry{}}
	data, err := os.ReadFile(filepath.Join(s.o.Root, indexName))
	if err != nil {
		return idx
	}
	if json.Unmarshal(data, idx) != nil || idx.Repos == nil {
		return &index{Repos: map[string]*entry{}}
	}
	for k, e := range idx.Repos {
		if !keyRe.MatchString(k) || e == nil {
			delete(idx.Repos, k)
		}
	}
	return idx
}

func (s *Store) save(idx *index) error {
	data, err := json.MarshalIndent(idx, "", "  ")
	if err != nil {
		return err
	}
	return config.WriteAtomic(filepath.Join(s.o.Root, indexName), append(data, '\n'), 0o600)
}

// repoUsage is what repo k takes: its folder and its container store.
func (s *Store) repoUsage(k string) int64 {
	return usage(filepath.Join(s.o.Root, k)) + usage(s.containersKeyDir(k))
}

// usage is the disk space a tree takes. It never follows a symlink.
func usage(dir string) int64 {
	var n int64
	_ = filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if fi, err := d.Info(); err == nil {
			n += diskBytes(fi)
		}
		return nil
	})
	return n
}

func trunc(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

// ActionsDir is the folder in a repo's cache that holds its GitHub Actions
// cache entries (internal/actionscache). It is the daemon's, mode 0700,
// inside a folder the CI user owns and cached jobs see through their bind
// mount: a job can rename or delete it but never read or change what is in
// it, so the entries count toward cache_max and leave with the repo when it
// is evicted.
const ActionsDir = ".tentmaker-actions"

// ErrNoActionsDir means the repo has no Actions cache folder yet (and
// ActionsRoot was not asked to make one).
var ErrNoActionsDir = errors.New("the repo has no actions cache yet")

// ActionsBudget is how many bytes one repo's Actions cache entries may
// hold: half of the cap, so they never push the repo's build caches out.
func (s *Store) ActionsBudget() int64 {
	if !s.Enabled() {
		return 0
	}
	return s.o.Max / 2
}

// ActionsRoot opens repo c's Actions cache folder as an os.Root, making it
// when create is set and the repo's folder exists (Prepare made it). Every
// step goes through the root-owned store root, so a symlink a job puts
// where the folder was can't point the daemon anywhere else, and the
// folder must be a real directory owned by the daemon with mode 0700, or
// it is refused. The caller closes the root.
func (s *Store) ActionsRoot(c core.CacheRepo, create bool) (*os.Root, error) {
	if !s.Enabled() {
		return nil, errors.New("the repo cache is off")
	}
	k, err := Key(c)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ensureRoot(); err != nil {
		return nil, fmt.Errorf("repo cache: %w", err)
	}
	top, err := os.OpenRoot(s.o.Root)
	if err != nil {
		return nil, fmt.Errorf("repo cache: %w", err)
	}
	defer top.Close()
	repoRoot, err := top.OpenRoot(k)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, ErrNoActionsDir
	}
	if err != nil {
		return nil, fmt.Errorf("repo cache: %w", err)
	}
	defer repoRoot.Close()
	if create {
		if err := repoRoot.Mkdir(ActionsDir, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
			return nil, fmt.Errorf("repo cache: %w", err)
		}
	}
	ar, err := repoRoot.OpenRoot(ActionsDir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, ErrNoActionsDir
	}
	if err != nil {
		return nil, fmt.Errorf("repo cache: actions folder: %w", err)
	}
	fi, err := ar.Stat(".")
	if err == nil {
		err = s.checkActionsDir(fi)
	}
	if err != nil {
		ar.Close()
		return nil, fmt.Errorf("repo cache: actions folder of %s: %w", c.Repo, err)
	}
	return ar, nil
}

func (s *Store) checkActionsDir(fi fs.FileInfo) error {
	if !fi.IsDir() {
		return errors.New("not a folder")
	}
	if uid, ok := ownerOf(fi); ok && uid != s.o.Owner {
		return fmt.Errorf("owned by uid %d, not %d", uid, s.o.Owner)
	}
	if fi.Mode().Perm() != 0o700 {
		return fmt.Errorf("mode %v, not 0700", fi.Mode().Perm())
	}
	return nil
}

func (s *Store) containersKeyDir(k string) string {
	return filepath.Join(s.o.Root, containersName, k)
}

// Warm reports whether repo c's cache folder holds anything: a job that
// starts now finds an earlier job's cache. It reads one name and follows
// no link.
func (s *Store) Warm(c core.CacheRepo) bool {
	if !s.Enabled() {
		return false
	}
	k, err := Key(c)
	if err != nil {
		return false
	}
	f, err := os.Open(filepath.Join(s.o.Root, k))
	if err != nil {
		return false
	}
	defer f.Close()
	names, _ := f.Readdirnames(1)
	return len(names) > 0
}

// imagesIndexes are podman's image lists in a store, one per graph driver.
// An empty list is "[]"; one image takes hundreds of bytes.
var imagesIndexes = []string{"overlay-images/images.json", "vfs-images/images.json"}

// minImagesIndex is the smallest image list that names an image.
const minImagesIndex = 16

// ContainersWarm reports whether repo c's container store holds at least
// one image. The store belongs to the job user, so it is read through an
// os.Root: a link can't point the daemon outside it, and only the list's
// size is read, never its contents.
func (s *Store) ContainersWarm(c core.CacheRepo) bool {
	if !s.Enabled() {
		return false
	}
	p, err := s.ContainersPath(c)
	if err != nil {
		return false
	}
	root, err := os.OpenRoot(p)
	if err != nil {
		return false
	}
	defer root.Close()
	for _, name := range imagesIndexes {
		if fi, err := root.Lstat(name); err == nil && fi.Mode().IsRegular() && fi.Size() >= minImagesIndex {
			return true
		}
	}
	return false
}

// ContainersPath is where repo c's container store is (or would be) on the
// host. It makes nothing.
func (s *Store) ContainersPath(c core.CacheRepo) (string, error) {
	k, err := Key(c)
	if err != nil {
		return "", err
	}
	return filepath.Join(s.containersKeyDir(k), "storage"), nil
}

// PrepareContainers makes repo c's container store, owned by uid:gid with
// mode 0700, marks the repo used now and returns the store. The two
// folders above it (.containers and the key) are the daemon's with mode
// 0700 and are checked like Root, so no job can put a symlink anywhere on
// the path; the store itself must be a real folder. Call it after the job
// is registered with InUse.
func (s *Store) PrepareContainers(c core.CacheRepo, uid, gid int) (string, error) {
	if !s.Enabled() {
		return "", errors.New("the repo cache is off")
	}
	k, err := Key(c)
	if err != nil {
		return "", err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ensureRoot(); err != nil {
		return "", fmt.Errorf("repo cache: %w", err)
	}
	for _, dir := range []string{filepath.Join(s.o.Root, containersName), s.containersKeyDir(k)} {
		if err := s.ensureOwnDir(dir); err != nil {
			return "", fmt.Errorf("repo cache: %w", err)
		}
	}
	store := filepath.Join(s.containersKeyDir(k), "storage")
	if err := os.Mkdir(store, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return "", fmt.Errorf("repo cache: %w", err)
	}
	fi, err := os.Lstat(store)
	if err != nil {
		return "", fmt.Errorf("repo cache: %w", err)
	}
	if !fi.IsDir() {
		return "", fmt.Errorf("repo cache: %s is not a folder", store)
	}
	if s.o.Chown != nil {
		if err := s.o.Chown(store, uid, gid); err != nil {
			return "", fmt.Errorf("repo cache: chown %s: %w", store, err)
		}
	}
	idx := s.load()
	e := idx.Repos[k]
	if e == nil {
		e = &entry{}
		idx.Repos[k] = e
	}
	e.Forge, e.Repo, e.LastUsed = c.Forge, c.Repo, s.o.Now().UTC()
	if err := s.save(idx); err != nil {
		return "", fmt.Errorf("repo cache: %w", err)
	}
	return store, nil
}

// ensureOwnDir makes dir a real folder owned by the daemon with mode 0700,
// or says why it can't be used.
func (s *Store) ensureOwnDir(dir string) error {
	if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	fi, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !fi.IsDir() {
		return fmt.Errorf("%s is not a folder", dir)
	}
	if uid, ok := ownerOf(fi); ok && uid != s.o.Owner {
		return fmt.Errorf("%s is owned by uid %d, not %d", dir, uid, s.o.Owner)
	}
	if fi.Mode().Perm() != 0o700 {
		return os.Chmod(dir, 0o700)
	}
	return nil
}

// ErrCopyBusy means another copy of the repo is being taken, so a promotion
// now could swap the folder out from under it.
var ErrCopyBusy = errors.New("another copy of the repo is being taken")

// ErrRepoBusy means a job on the host has the repo's folder mounted, so a
// promotion now would delete the folder under it.
var ErrRepoBusy = errors.New("a job on the host is using the repo's folder")

// ErrCopyMismatch means runner name's copy was not taken from this repo, or
// its record is gone.
var ErrCopyMismatch = errors.New("the copy was not taken from this repo")

// keyFile records which repo a copy was taken from. It sits beside the copy
// in the root-owned .copies, out of the job's reach.
func keyFile(cp string) string { return cp + ".key" }

// ErrNoRoom means a copy would leave less than MinFree bytes free.
var ErrNoRoom = errors.New("not enough free disk for a copy of the repo cache")

// CopyPath is where runner name's copy lives on the host. It makes nothing.
func (s *Store) CopyPath(name string) (string, error) {
	if !core.NamePattern.MatchString(name) {
		return "", fmt.Errorf("bad runner name %q", trunc(name, 60))
	}
	return filepath.Join(s.o.Root, copiesName, name), nil
}

// Copy copies repo c's folder, all but its Actions cache, to runner name's
// copy, hands the copy to uid:gid with mode 0700, marks the repo used now
// and returns the copy. Copies taken at the same time see the same
// snapshot. A failed copy leaves nothing behind, not even an earlier copy
// with this name. A job that runs on a copy is not registered with InUse:
// InUse names jobs that mount the repo's own folder.
func (s *Store) Copy(ctx context.Context, c core.CacheRepo, name string, uid, gid int) (string, error) {
	if !s.Enabled() {
		return "", errors.New("the repo cache is off")
	}
	if s.o.CopyTree == nil || s.o.FreeDisk == nil {
		return "", errors.New("repo cache: no way to copy or to measure free disk")
	}
	k, err := Key(c)
	if err != nil {
		return "", err
	}
	dst, err := s.CopyPath(name)
	if err != nil {
		return "", err
	}
	shared := filepath.Join(s.o.Root, k)
	s.mu.Lock()
	need, err := s.startCopyLocked(c, k, shared)
	s.mu.Unlock()
	if err != nil {
		if ok, cerr := s.checkCopies(); ok && cerr == nil {
			_ = os.Remove(keyFile(dst))
			_ = os.RemoveAll(dst)
		}
		return "", fmt.Errorf("repo cache: %w", err)
	}
	defer func() {
		s.mu.Lock()
		if s.copying[k]--; s.copying[k] <= 0 {
			delete(s.copying, k)
		}
		s.reserved -= need
		s.mu.Unlock()
	}()
	if err := s.copyInto(ctx, shared, dst, uid, gid); err != nil {
		_ = os.Remove(keyFile(dst))
		_ = os.RemoveAll(dst)
		return "", fmt.Errorf("repo cache: %w", err)
	}
	if err := os.WriteFile(keyFile(dst), []byte(k), 0o600); err != nil {
		_ = os.Remove(keyFile(dst))
		_ = os.RemoveAll(dst)
		return "", fmt.Errorf("repo cache: %w", err)
	}
	return dst, nil
}

// startCopyLocked checks the folders a copy goes through and that the copy
// leaves MinFree free after the copies already being taken, marks the repo
// used, counts the copy, reserves the bytes it needs and returns them.
func (s *Store) startCopyLocked(c core.CacheRepo, k, shared string) (int64, error) {
	if err := s.ensureRoot(); err != nil {
		return 0, err
	}
	if err := s.ensureOwnDir(filepath.Join(s.o.Root, copiesName)); err != nil {
		return 0, err
	}
	if fi, err := os.Lstat(shared); err == nil && !fi.IsDir() {
		return 0, fmt.Errorf("%s is not a folder", shared)
	} else if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return 0, err
	}
	idx := s.load()
	e := idx.Repos[k]
	var need int64
	if e != nil {
		need = e.Bytes
	}
	if need == 0 {
		need = usage(shared)
	}
	free, err := s.o.FreeDisk(s.o.Root)
	if err != nil {
		return 0, fmt.Errorf("measure free disk: %w", err)
	}
	if free-need-s.reserved < s.o.MinFree {
		return 0, fmt.Errorf("%w: %d bytes free, %d held for copies under way, the copy needs %d and %d must stay free", ErrNoRoom, free, s.reserved, need, s.o.MinFree)
	}
	if e == nil {
		e = &entry{}
		idx.Repos[k] = e
	}
	e.Forge, e.Repo, e.LastUsed = c.Forge, c.Repo, s.o.Now().UTC()
	if err := s.save(idx); err != nil {
		return 0, err
	}
	s.copying[k]++
	s.reserved += need
	return need, nil
}

func (s *Store) copyInto(ctx context.Context, shared, dst string, uid, gid int) error {
	// A leftover with this name is from an earlier job; it goes.
	if err := os.Remove(keyFile(dst)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err := os.RemoveAll(dst); err != nil {
		return err
	}
	if err := os.Mkdir(dst, 0o700); err != nil {
		return err
	}
	ents, err := os.ReadDir(shared)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	var srcs []string
	for _, d := range ents {
		if d.Name() != ActionsDir {
			srcs = append(srcs, filepath.Join(shared, d.Name()))
		}
	}
	if len(srcs) > 0 {
		if err := s.o.CopyTree(ctx, srcs, dst); err != nil {
			return fmt.Errorf("copy %s: %w", shared, err)
		}
	}
	if s.o.Chown != nil {
		if err := s.o.Chown(dst, uid, gid); err != nil {
			return fmt.Errorf("chown %s: %w", dst, err)
		}
	}
	return nil
}

// Promote makes runner name's copy repo c's folder. The repo's Actions
// cache moves into the copy first, and any one the job planted there is
// deleted. The swap is one step where the platform has it, and two renames
// under the store's lock where it doesn't. The last promotion wins; nothing
// is merged. It returns ErrCopyBusy while another copy of the repo is
// being taken, ErrRepoBusy while InUse names the repo (drop the promoting
// job from InUse first), and ErrCopyMismatch when the copy was not taken
// from repo c.
func (s *Store) Promote(c core.CacheRepo, name string) error {
	if !s.Enabled() {
		return errors.New("the repo cache is off")
	}
	k, err := Key(c)
	if err != nil {
		return err
	}
	cp, err := s.CopyPath(name)
	if err != nil {
		return err
	}
	shared := filepath.Join(s.o.Root, k)
	s.mu.Lock()
	old, err := s.promoteLocked(k, shared, cp)
	if err == nil {
		idx := s.load()
		if e := idx.Repos[k]; e != nil {
			e.Forge, e.Repo, e.LastUsed = c.Forge, c.Repo, s.o.Now().UTC()
		} else {
			idx.Repos[k] = &entry{Forge: c.Forge, Repo: c.Repo, LastUsed: s.o.Now().UTC()}
		}
		err = s.save(idx)
	}
	s.mu.Unlock()
	if err != nil {
		return fmt.Errorf("repo cache: %w", err)
	}
	if old != "" {
		if err := os.RemoveAll(old); err != nil {
			return fmt.Errorf("repo cache: promoted, but the old folder stays until a reset: %w", err)
		}
	}
	return nil
}

// promoteLocked swaps cp in for shared and returns where the old folder
// went, "" when there was none.
func (s *Store) promoteLocked(k, shared, cp string) (string, error) {
	if s.copying[k] > 0 {
		return "", ErrCopyBusy
	}
	inUse, err := s.o.InUse()
	if err != nil {
		return "", err
	}
	if inUse[k] {
		return "", ErrRepoBusy
	}
	if err := s.ensureRoot(); err != nil {
		return "", err
	}
	if _, err := s.checkCopies(); err != nil {
		return "", err
	}
	if b, err := os.ReadFile(keyFile(cp)); err != nil || string(b) != k {
		return "", ErrCopyMismatch
	}
	if err := os.Remove(keyFile(cp)); err != nil {
		return "", err
	}
	if fi, err := os.Lstat(cp); err != nil {
		return "", err
	} else if !fi.IsDir() {
		return "", fmt.Errorf("%s is not a folder", cp)
	}
	planted := filepath.Join(cp, ActionsDir)
	if err := os.RemoveAll(planted); err != nil {
		return "", err
	}
	fi, err := os.Lstat(shared)
	if errors.Is(err, fs.ErrNotExist) {
		return "", os.Rename(cp, shared)
	}
	if err != nil {
		return "", err
	}
	if !fi.IsDir() {
		return "", fmt.Errorf("%s is not a folder", shared)
	}
	actions := filepath.Join(shared, ActionsDir)
	moved := false
	if _, err := os.Lstat(actions); err == nil {
		if err := os.Rename(actions, planted); err != nil {
			return "", err
		}
		moved = true
	}
	old, err := swapDirs(shared, cp)
	if err != nil && moved {
		_ = os.Rename(planted, actions)
	}
	return old, err
}

// swapDirs is exchange; tests set it to swapByRename.
var swapDirs = exchange

// swapByRename swaps cp in for shared with two renames, so it must run
// under the store's lock. It returns where the old folder went.
func swapByRename(shared, cp string) (string, error) {
	old := cp + ".old" // runner names never hold a dot
	if err := os.RemoveAll(old); err != nil {
		return "", err
	}
	if err := os.Rename(shared, old); err != nil {
		return "", err
	}
	if err := os.Rename(cp, shared); err != nil {
		_ = os.Rename(old, shared)
		return "", err
	}
	return old, nil
}

// checkCopies refuses a Root or .copies that is not a real folder (a
// symlink to somewhere else) or that another uid owns. It reports whether
// .copies exists.
func (s *Store) checkCopies() (bool, error) {
	for _, dir := range []string{s.o.Root, filepath.Join(s.o.Root, copiesName)} {
		fi, err := os.Lstat(dir)
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if !fi.IsDir() {
			return false, fmt.Errorf("%s is not a folder", dir)
		}
		if uid, ok := ownerOf(fi); ok && uid != s.o.Owner {
			return false, fmt.Errorf("%s is owned by uid %d, not %d", dir, uid, s.o.Owner)
		}
	}
	return true, nil
}

// DropCopy deletes runner name's copy. A missing copy is not an error.
func (s *Store) DropCopy(name string) error {
	cp, err := s.CopyPath(name)
	if err != nil {
		return err
	}
	if ok, err := s.checkCopies(); err != nil || !ok {
		return err
	}
	for _, p := range []string{keyFile(cp), cp, cp + ".old"} {
		if err := os.RemoveAll(p); err != nil {
			return fmt.Errorf("repo cache: drop copy: %w", err)
		}
	}
	return nil
}

// DropCopies deletes every copy, including ones no job names any more.
func (s *Store) DropCopies() error {
	ok, err := s.checkCopies()
	if err != nil || !ok {
		return err
	}
	dir := filepath.Join(s.o.Root, copiesName)
	ents, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, d := range ents {
		if err := os.RemoveAll(filepath.Join(dir, d.Name())); err != nil {
			return fmt.Errorf("repo cache: drop copies: %w", err)
		}
	}
	return nil
}
