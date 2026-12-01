package linux

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// A sparse file stays sparse, so a job's huge file of holes doesn't get
// root to write it out: room never runs.
func TestCopyNoFollowKeepsHoles(t *testing.T) {
	noClone(t)
	base := t.TempDir()
	src := filepath.Join(base, "repo", "go-build")
	must(t, os.MkdirAll(src, 0o700))
	f, err := os.Create(filepath.Join(src, "big"))
	must(t, err)
	const size, at = 64 << 30, 1 << 30
	must(t, f.Truncate(size))
	_, err = f.WriteAt([]byte("data"), at)
	must(t, err)
	must(t, f.Close())
	dst := filepath.Join(base, "copy")
	must(t, os.Mkdir(dst, 0o700))
	err = copyNoFollow(context.Background(), []string{src}, dst, func() error { return errors.New("wrote holes out") })
	if err != nil {
		t.Fatal(err)
	}
	big := filepath.Join(dst, "go-build", "big")
	fi, err := os.Stat(big)
	must(t, err)
	if fi.Size() != size {
		t.Fatalf("copy is %d bytes, want %d", fi.Size(), size)
	}
	if used := fi.Sys().(*syscall.Stat_t).Blocks * 512; used > 1<<20 {
		t.Fatalf("copy uses %d bytes on disk, want the source's few", used)
	}
	g, err := os.Open(big)
	must(t, err)
	defer g.Close()
	b := make([]byte, 4)
	_, err = g.ReadAt(b, at)
	must(t, err)
	if string(b) != "data" {
		t.Fatalf("copy has %q at %d, want %q", b, at, "data")
	}
}
