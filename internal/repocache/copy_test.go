package repocache

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// copyTree is a CopyTree that copies in Go, like cp -a without owners.
func copyTree(_ context.Context, srcs []string, dst string) error {
	for _, src := range srcs {
		to := filepath.Join(dst, filepath.Base(src))
		if data, err := os.ReadFile(src); err == nil {
			if err := os.WriteFile(to, data, 0o600); err != nil {
				return err
			}
		} else if err := os.CopyFS(to, os.DirFS(src)); err != nil {
			return err
		}
	}
	return nil
}

func copyStore(t *testing.T, max int64, inUse func() (map[string]bool, error)) (*Store, string) {
	t.Helper()
	if inUse == nil {
		inUse = func() (map[string]bool, error) { return map[string]bool{}, nil }
	}
	s, root := newStore(t, max, inUse)
	s.o.CopyTree = copyTree
	s.o.FreeDisk = func(string) (int64, error) { return 1 << 40, nil }
	return s, root
}

func write(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func exists(path string) bool { _, err := os.Lstat(path); return err == nil }

func TestPromoteSwapsAndKeepsActionsDir(t *testing.T) {
	for _, tc := range []struct {
		name     string
		swap     func(shared, cp string) (string, error)
		noShared bool // the repo's folder was evicted before promotion
	}{
		{name: "exchange", swap: exchange},
		{name: "two renames", swap: swapByRename},
		{name: "shared folder gone", swap: exchange, noShared: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			swapDirs = tc.swap
			defer func() { swapDirs = exchange }()
			s, root := copyStore(t, 1<<30, nil)
			c := repo("acme/app")
			shared, err := s.Prepare(c, os.Getuid(), os.Getgid())
			if err != nil {
				t.Fatal(err)
			}
			write(t, filepath.Join(shared, "go", "old"), "old")
			ar, err := s.ActionsRoot(c, true)
			if err != nil {
				t.Fatal(err)
			}
			ar.Close()
			write(t, filepath.Join(shared, ActionsDir, "entry"), "kept")
			cp, err := s.Copy(context.Background(), c, "runner-1", os.Getuid(), os.Getgid())
			if err != nil {
				t.Fatal(err)
			}
			if cp != filepath.Join(root, copiesName, "runner-1") {
				t.Fatalf("copy at %s", cp)
			}
			if !exists(filepath.Join(cp, "go", "old")) || exists(filepath.Join(cp, ActionsDir)) {
				t.Fatal("the copy must hold the cache but not the Actions cache")
			}
			// The job changes its copy and plants an Actions folder.
			if err := os.Remove(filepath.Join(cp, "go", "old")); err != nil {
				t.Fatal(err)
			}
			write(t, filepath.Join(cp, "go", "new"), "new")
			write(t, filepath.Join(cp, ActionsDir, "evil"), "planted")
			if tc.noShared {
				if err := os.RemoveAll(shared); err != nil {
					t.Fatal(err)
				}
			}
			if err := s.Promote(c, "runner-1"); err != nil {
				t.Fatal(err)
			}
			if !exists(filepath.Join(shared, "go", "new")) || exists(filepath.Join(shared, "go", "old")) {
				t.Fatal("the repo's folder is not the promoted copy")
			}
			if exists(filepath.Join(shared, ActionsDir, "evil")) {
				t.Fatal("the Actions folder the job planted survived")
			}
			if got := exists(filepath.Join(shared, ActionsDir, "entry")); got == tc.noShared {
				t.Fatalf("shared Actions entry present = %v", got)
			}
			if ents, _ := os.ReadDir(filepath.Join(root, copiesName)); len(ents) != 0 {
				t.Fatalf("leftovers in .copies: %v", ents)
			}
		})
	}
}

func TestPromoteTwiceLastWins(t *testing.T) {
	s, _ := copyStore(t, 1<<30, nil)
	c := repo("acme/app")
	shared, err := s.Prepare(c, os.Getuid(), os.Getgid())
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(shared, "base"), "base")
	for _, n := range []string{"runner-a", "runner-b"} {
		cp, err := s.Copy(context.Background(), c, n, os.Getuid(), os.Getgid())
		if err != nil {
			t.Fatal(err)
		}
		write(t, filepath.Join(cp, n), n)
	}
	for _, n := range []string{"runner-a", "runner-b"} {
		if err := s.Promote(c, n); err != nil {
			t.Fatal(err)
		}
	}
	if !exists(filepath.Join(shared, "runner-b")) || !exists(filepath.Join(shared, "base")) {
		t.Fatal("the last promotion did not win")
	}
	if exists(filepath.Join(shared, "runner-a")) {
		t.Fatal("the two copies were merged")
	}
}

func TestPromoteRefusedWhileCopying(t *testing.T) {
	s, _ := copyStore(t, 1<<30, nil)
	c := repo("acme/app")
	shared, err := s.Prepare(c, os.Getuid(), os.Getgid())
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(shared, "base"), "base")
	if _, err := s.Copy(context.Background(), c, "runner-a", os.Getuid(), os.Getgid()); err != nil {
		t.Fatal(err)
	}
	started, release := make(chan struct{}), make(chan struct{})
	s.o.CopyTree = func(ctx context.Context, srcs []string, dst string) error {
		close(started)
		<-release
		return copyTree(ctx, srcs, dst)
	}
	done := make(chan error)
	go func() {
		_, err := s.Copy(context.Background(), c, "runner-b", os.Getuid(), os.Getgid())
		done <- err
	}()
	<-started
	if err := s.Promote(c, "runner-a"); !errors.Is(err, ErrCopyBusy) {
		t.Fatalf("Promote during a copy: %v, want ErrCopyBusy", err)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if err := s.Promote(c, "runner-a"); err != nil {
		t.Fatalf("Promote after the copy: %v", err)
	}
}

func TestCopyRefusedBelowMinFreeDisk(t *testing.T) {
	for _, tc := range []struct {
		name    string
		free    int64
		freeErr error
		minFree int64
		cpErr   error
		refused bool
		noRoom  bool
	}{
		{name: "room", free: 10 << 20, minFree: 1 << 20},
		{name: "min free kept", free: 4 << 20, minFree: 1 << 20},
		{name: "below min free", free: 3<<20 - 1, minFree: 1 << 20, refused: true, noRoom: true},
		{name: "smaller than the cache", free: 1 << 20, refused: true, noRoom: true},
		{name: "free disk unknown", freeErr: errors.New("statfs failed"), refused: true},
		{name: "cp fails partway", free: 10 << 20, cpErr: errors.New("cp: disk full"), refused: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := copyStore(t, 1<<30, nil)
			s.o.MinFree = tc.minFree
			s.o.FreeDisk = func(string) (int64, error) { return tc.free, tc.freeErr }
			s.o.CopyTree = func(ctx context.Context, srcs []string, dst string) error {
				if err := copyTree(ctx, srcs, dst); err != nil || tc.cpErr == nil {
					return err
				}
				return tc.cpErr
			}
			c := repo("acme/app")
			shared, err := s.Prepare(c, os.Getuid(), os.Getgid())
			if err != nil {
				t.Fatal(err)
			}
			fill(t, shared, 2<<20) // 2 MiB on disk, not measured yet
			cp, err := s.Copy(context.Background(), c, "runner-1", os.Getuid(), os.Getgid())
			if (err != nil) != tc.refused || errors.Is(err, ErrNoRoom) != tc.noRoom {
				t.Fatalf("Copy: %v, want refused=%v noRoom=%v", err, tc.refused, tc.noRoom)
			}
			p, _ := s.CopyPath("runner-1")
			if tc.refused && (cp != "" || exists(p)) {
				t.Fatal("a refused copy left a folder")
			}
			if len(s.copying) != 0 {
				t.Fatalf("copying %v after Copy returned", s.copying)
			}
		})
	}
}

func TestCopiesAreNotCountedOrEvicted(t *testing.T) {
	s, root := copyStore(t, 5<<20, func() (map[string]bool, error) { return map[string]bool{}, nil })
	for _, n := range []string{"acme/old", "acme/new"} {
		d, err := s.Prepare(repo(n), os.Getuid(), os.Getgid())
		if err != nil {
			t.Fatal(err)
		}
		fill(t, d, 2<<20)
		if _, err := s.Done(repo(n)); err != nil {
			t.Fatal(err)
		}
	}
	before := s.Usage()
	cp, err := s.Copy(context.Background(), repo("acme/new"), "runner-1", os.Getuid(), os.Getgid())
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(cp, "big"), string(make([]byte, 2<<20)))
	if got, err := s.Evict(); err != nil || len(got) != 0 {
		t.Fatalf("evicted %v (%v) because of a copy", got, err)
	}
	if s.Usage() != before || !exists(filepath.Join(cp, "big")) {
		t.Fatalf("usage %d, want %d; the copy must not count or be evicted", s.Usage(), before)
	}
	// Once promoted, the copy counts and the least recently used repo goes.
	if err := s.Promote(repo("acme/new"), "runner-1"); err != nil {
		t.Fatal(err)
	}
	got, err := s.Done(repo("acme/new"))
	if err != nil || len(got) != 1 || got[0] != "acme/old" {
		t.Fatalf("evicted %v (%v), want [acme/old]", got, err)
	}
	if !exists(filepath.Join(root, copiesName)) {
		t.Fatal("eviction removed .copies")
	}
}

func TestCopiesRefusesSymlinkedCopiesDir(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks need privileges on Windows")
	}
	s, root := copyStore(t, 1<<30, nil)
	c := repo("acme/app")
	shared, err := s.Prepare(c, os.Getuid(), os.Getgid())
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(shared, "base"), "base")
	victim := t.TempDir()
	write(t, filepath.Join(victim, "runner-1", "keep"), "keep")
	if err := os.Symlink(victim, filepath.Join(root, copiesName)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Copy(context.Background(), c, "runner-2", os.Getuid(), os.Getgid()); err == nil {
		t.Fatal("Copy went through a symlinked .copies")
	}
	if err := s.Promote(c, "runner-1"); err == nil {
		t.Fatal("Promote went through a symlinked .copies")
	}
	if err := s.DropCopy("runner-1"); err == nil {
		t.Fatal("DropCopy went through a symlinked .copies")
	}
	if err := s.DropCopies(); err == nil {
		t.Fatal("DropCopies went through a symlinked .copies")
	}
	if !exists(filepath.Join(victim, "runner-1", "keep")) || exists(filepath.Join(victim, "runner-2")) {
		t.Fatal("the store wrote or deleted through the symlink")
	}
	for _, bad := range []string{"../x", "Runner", "a", "a/b"} {
		if _, err := s.CopyPath(bad); err == nil {
			t.Fatalf("CopyPath accepted %q", bad)
		}
	}
}

func TestDropCopiesRemovesOrphans(t *testing.T) {
	s, root := copyStore(t, 1<<30, nil)
	c := repo("acme/app")
	shared, err := s.Prepare(c, os.Getuid(), os.Getgid())
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(shared, "base"), "base")
	if err := s.DropCopies(); err != nil {
		t.Fatalf("DropCopies with no .copies: %v", err)
	}
	for _, n := range []string{"runner-1", "runner-2"} {
		if _, err := s.Copy(context.Background(), c, n, os.Getuid(), os.Getgid()); err != nil {
			t.Fatal(err)
		}
	}
	write(t, filepath.Join(root, copiesName, "orphan-1", "x"), "x")
	write(t, filepath.Join(root, copiesName, "runner-9.old", "x"), "x")
	if err := s.DropCopy("runner-1"); err != nil {
		t.Fatal(err)
	}
	if p, _ := s.CopyPath("runner-1"); exists(p) {
		t.Fatal("DropCopy left the copy")
	}
	if err := s.DropCopies(); err != nil {
		t.Fatal(err)
	}
	if ents, _ := os.ReadDir(filepath.Join(root, copiesName)); len(ents) != 0 {
		t.Fatalf("DropCopies left %v", ents)
	}
	if !exists(filepath.Join(shared, "base")) {
		t.Fatal("DropCopies touched the repo's folder")
	}
}

func TestPromoteRefusedWhileRepoInUse(t *testing.T) {
	c := repo("acme/app")
	k, err := Key(c)
	if err != nil {
		t.Fatal(err)
	}
	var busy bool
	var inUseErr error
	s, _ := copyStore(t, 1<<30, func() (map[string]bool, error) {
		return map[string]bool{k: busy}, inUseErr
	})
	shared, err := s.Prepare(c, os.Getuid(), os.Getgid())
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(shared, "live"), "a trusted job builds here")
	cp, err := s.Copy(context.Background(), c, "runner-a", os.Getuid(), os.Getgid())
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(cp, "copied"), "copy")
	busy = true
	if err := s.Promote(c, "runner-a"); !errors.Is(err, ErrRepoBusy) {
		t.Fatalf("Promote while a job mounts the folder: %v, want ErrRepoBusy", err)
	}
	busy, inUseErr = false, errors.New("no job list")
	if err := s.Promote(c, "runner-a"); err == nil {
		t.Fatal("Promote went ahead without knowing which repos are in use")
	}
	if !exists(filepath.Join(shared, "live")) || exists(filepath.Join(shared, "copied")) {
		t.Fatal("a refused promotion changed the repo's folder")
	}
	inUseErr = nil
	if err := s.Promote(c, "runner-a"); err != nil {
		t.Fatalf("Promote once the job is gone: %v", err)
	}
	if !exists(filepath.Join(shared, "copied")) {
		t.Fatal("the copy was not promoted")
	}
}

func TestPromoteRefusesCopyOfAnotherRepo(t *testing.T) {
	s, root := copyStore(t, 1<<30, nil)
	a, b := repo("acme/app"), repo("evil/fork")
	shared, err := s.Prepare(a, os.Getuid(), os.Getgid())
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(shared, "good"), "good")
	cp, err := s.Copy(context.Background(), b, "runner-1", os.Getuid(), os.Getgid())
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(cp, "poison"), "poison")
	if err := s.Promote(a, "runner-1"); !errors.Is(err, ErrCopyMismatch) {
		t.Fatalf("Promote of another repo's copy: %v, want ErrCopyMismatch", err)
	}
	// A copy left with no record, as after a crash, is refused too.
	orphan := filepath.Join(root, copiesName, "runner-2")
	write(t, filepath.Join(orphan, "poison"), "poison")
	if err := s.Promote(a, "runner-2"); !errors.Is(err, ErrCopyMismatch) {
		t.Fatalf("Promote of a copy with no record: %v, want ErrCopyMismatch", err)
	}
	if exists(filepath.Join(shared, "poison")) || !exists(filepath.Join(shared, "good")) {
		t.Fatal("a refused promotion changed the repo's folder")
	}
}

func TestFailedCopyClearsEarlierCopy(t *testing.T) {
	for _, tc := range []struct {
		name    string
		breakIt func(s *Store, root string)
	}{
		{name: "no room", breakIt: func(s *Store, _ string) {
			s.o.FreeDisk = func(string) (int64, error) { return 0, nil }
		}},
		{name: "repo folder is a file", breakIt: func(_ *Store, root string) {
			k, _ := Key(repo("acme/app"))
			write(t, filepath.Join(root, k), "not a folder")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, root := copyStore(t, 1<<30, nil)
			s.o.MinFree = 1
			cp, err := s.Copy(context.Background(), repo("evil/fork"), "runner-1", os.Getuid(), os.Getgid())
			if err != nil {
				t.Fatal(err)
			}
			write(t, filepath.Join(cp, "poison"), "poison")
			tc.breakIt(s, root)
			if _, err := s.Copy(context.Background(), repo("acme/app"), "runner-1", os.Getuid(), os.Getgid()); err == nil {
				t.Fatal("Copy succeeded")
			}
			if exists(cp) || exists(keyFile(cp)) {
				t.Fatal("a failed copy left the earlier copy or its record behind")
			}
		})
	}
}

func TestConcurrentCopiesShareMinFree(t *testing.T) {
	s, _ := copyStore(t, 1<<30, nil)
	s.o.MinFree = 2 << 20
	s.o.FreeDisk = func(string) (int64, error) { return 5 << 20, nil }
	c := repo("acme/app")
	shared, err := s.Prepare(c, os.Getuid(), os.Getgid())
	if err != nil {
		t.Fatal(err)
	}
	fill(t, shared, 2<<20)
	started, release := make(chan struct{}), make(chan struct{})
	s.o.CopyTree = func(ctx context.Context, srcs []string, dst string) error {
		close(started)
		<-release
		return copyTree(ctx, srcs, dst)
	}
	done := make(chan error)
	go func() {
		_, err := s.Copy(context.Background(), c, "runner-a", os.Getuid(), os.Getgid())
		done <- err
	}()
	<-started
	// 5 MiB free, 2 MiB held for runner-a, 2 MiB more would leave 1 MiB.
	if _, err := s.Copy(context.Background(), c, "runner-b", os.Getuid(), os.Getgid()); !errors.Is(err, ErrNoRoom) {
		t.Fatalf("second copy during the first: %v, want ErrNoRoom", err)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if s.reserved != 0 {
		t.Fatalf("reserved %d after every copy returned", s.reserved)
	}
	s.o.CopyTree = copyTree
	if _, err := s.Copy(context.Background(), c, "runner-b", os.Getuid(), os.Getgid()); err != nil {
		t.Fatalf("copy after the first finished: %v", err)
	}
}
