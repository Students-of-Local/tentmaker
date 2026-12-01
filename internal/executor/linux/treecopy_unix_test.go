//go:build unix

package linux

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// A folder of the source swapped for a link to a folder outside it, after
// the copy looked at it and before it opened it, fails the copy: nothing
// from outside the source lands in the copy. A link that was there all
// along is copied as a link, and files keep their bytes, bits and times.
func TestCopyNoFollowNeverLeavesTheSource(t *testing.T) {
	ctx := context.Background()
	base := t.TempDir()
	src, outside := filepath.Join(base, "repo"), filepath.Join(base, "secret")
	must(t, os.MkdirAll(filepath.Join(src, "go-build", "x"), 0o700))
	must(t, os.MkdirAll(outside, 0o700))
	must(t, os.WriteFile(filepath.Join(outside, "shadow"), []byte("root only"), 0o600))
	must(t, os.WriteFile(filepath.Join(src, "go-build", "x", "obj"), []byte("obj"), 0o640))
	old := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	must(t, os.Chtimes(filepath.Join(src, "go-build", "x", "obj"), old, old))
	must(t, os.Symlink(outside, filepath.Join(src, "go-build", "link")))

	dst := filepath.Join(base, "copy")
	must(t, os.Mkdir(dst, 0o700))
	must(t, copyNoFollow(ctx, []string{filepath.Join(src, "go-build")}, dst, nil))
	obj := filepath.Join(dst, "go-build", "x", "obj")
	if b, err := os.ReadFile(obj); err != nil || string(b) != "obj" {
		t.Fatalf("copied obj %q, %v", b, err)
	}
	if fi, err := os.Stat(obj); err != nil || fi.Mode().Perm() != 0o640 || !fi.ModTime().Equal(old) {
		t.Fatalf("copied obj %v, %v: want mode 0640 and time %v", fi.Mode(), fi.ModTime(), old)
	}
	if l, err := os.Readlink(filepath.Join(dst, "go-build", "link")); err != nil || l != outside {
		t.Fatalf("copied link %q, %v: want a link to %s", l, err, outside)
	}

	dst2 := filepath.Join(base, "copy2")
	must(t, os.Mkdir(dst2, 0o700))
	x := filepath.Join(src, "go-build", "x")
	testHookAfterStat = func(p string) {
		if p == x {
			must(t, os.RemoveAll(x))
			must(t, os.Symlink(outside, x))
		}
	}
	t.Cleanup(func() { testHookAfterStat = nil })
	if err := copyNoFollow(ctx, []string{filepath.Join(src, "go-build")}, dst2, nil); err == nil {
		t.Fatal("copy of a folder swapped for a link succeeded")
	}
	noShadow(t, dst2)

	// The same for a file swapped for a link to a file outside.
	must(t, os.Remove(x))
	must(t, os.MkdirAll(x, 0o700))
	must(t, os.WriteFile(filepath.Join(x, "obj"), []byte("obj"), 0o600))
	dst3 := filepath.Join(base, "copy3")
	must(t, os.Mkdir(dst3, 0o700))
	obj = filepath.Join(x, "obj")
	testHookAfterStat = func(p string) {
		if p == obj {
			must(t, os.Remove(obj))
			must(t, os.Symlink(filepath.Join(outside, "shadow"), obj))
		}
	}
	if err := copyNoFollow(ctx, []string{filepath.Join(src, "go-build")}, dst3, nil); err == nil {
		t.Fatal("copy of a file swapped for a link succeeded")
	}
	noShadow(t, dst3)
}

// noShadow fails t if the secret file's bytes are anywhere under dir.
func noShadow(t *testing.T, dir string) {
	t.Helper()
	filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if b, _ := os.ReadFile(p); d.Name() == "shadow" || string(b) == "root only" {
			t.Fatalf("%s reached the copy from outside the source", p)
		}
		return nil
	})
}

// An error from room fails the copy part way.
func TestCopyNoFollowStopsWhenRoomFails(t *testing.T) {
	noClone(t)
	old := copyChunk
	copyChunk = 4 << 10
	t.Cleanup(func() { copyChunk = old })
	base := t.TempDir()
	src := filepath.Join(base, "repo", "npm")
	must(t, os.MkdirAll(src, 0o700))
	must(t, os.WriteFile(filepath.Join(src, "blob"), make([]byte, 64<<10), 0o600))
	dst := filepath.Join(base, "copy")
	must(t, os.Mkdir(dst, 0o700))
	full := errors.New("disk nearly full")
	calls := 0
	err := copyNoFollow(context.Background(), []string{src}, dst, func() error {
		if calls++; calls == 3 {
			return full
		}
		return nil
	})
	if !errors.Is(err, full) || calls != 3 {
		t.Fatalf("copy returned %v after %d room checks, want %v on the 3rd", err, calls, full)
	}
}

// noClone makes t's copies write their bytes, as on ext4 (no reflinks).
func noClone(t *testing.T) {
	clone = func(out, in *os.File) error { return errors.ErrUnsupported }
	t.Cleanup(func() { clone = cloneFile })
}

// Empty entries count against room too, and an entry a job deletes before
// the copy opens it is skipped, not a failed copy.
func TestCopyNoFollowChargesEntriesAndSkipsVanished(t *testing.T) {
	old := copyChunk
	copyChunk = 8 * entryCost
	t.Cleanup(func() { copyChunk = old })
	base := t.TempDir()
	src := filepath.Join(base, "repo", "npm")
	must(t, os.MkdirAll(src, 0o700))
	for i := range 64 {
		must(t, os.WriteFile(filepath.Join(src, fmt.Sprint(i)), nil, 0o600))
	}
	gone := filepath.Join(src, "7")
	testHookAfterStat = func(p string) {
		if p == gone {
			must(t, os.Remove(gone))
		}
	}
	t.Cleanup(func() { testHookAfterStat = nil })
	dst := filepath.Join(base, "copy")
	must(t, os.Mkdir(dst, 0o700))
	calls := 0
	must(t, copyNoFollow(context.Background(), []string{src}, dst, func() error { calls++; return nil }))
	if calls < 4 {
		t.Fatalf("room ran %d times for 65 empty entries, want at least 4", calls)
	}
	_, err7 := os.Lstat(filepath.Join(dst, "npm", "7"))
	if _, err8 := os.Lstat(filepath.Join(dst, "npm", "8")); err7 == nil || err8 != nil {
		t.Fatal("want the vanished entry skipped and the rest copied")
	}
}
