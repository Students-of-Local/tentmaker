//go:build unix

package linux

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"

	"golang.org/x/sys/unix"
)

// testHookAfterStat, when set, runs after copyAt has looked at an entry
// and before it opens it, so a test can swap the entry the way a job
// racing the copy would.
var testHookAfterStat func(path string)

var (
	clone     = cloneFile       // tests that need the bytes copied swap it
	copyChunk = int64(64 << 20) // bytes moved between context and room checks
)

// entryCost is what each folder, file and link costs against room: about
// an inode and a block, so a tree of empty entries can't skip the checks.
const entryCost = 4096

// treeCopy is one copyNoFollow run.
type treeCopy struct {
	ctx   context.Context
	room  func() error
	since int64 // bytes written since room last passed
}

// charge counts n bytes written, then checks the context, and room once
// copyChunk bytes have been written since it last passed.
func (c *treeCopy) charge(n int64) error {
	c.since += n
	if err := c.ctx.Err(); err != nil {
		return err
	}
	if c.room != nil && c.since >= copyChunk {
		if err := c.room(); err != nil {
			return err
		}
		c.since = 0
	}
	return nil
}

// copyNoFollow copies each of srcs into the folder dst. It runs as root
// over a tree the runner user can change while it runs, so it never
// follows a symlink in a source: each folder and file is opened relative
// to its parent's descriptor with O_NOFOLLOW, and its type is checked
// again on the open descriptor. An entry swapped for a link or another
// type mid-copy fails the copy; it never reaches a file outside the
// source. Links are copied as links. Owners, permission bits (not setuid,
// setgid or sticky) and modification times are kept; anything but files,
// folders and links is skipped, and hard links become separate files.
// Holes stay holes on Linux, and a reflink shares blocks where it can.
// room, when set, runs before every copyChunk bytes written (each entry
// counts entryCost); its error
// fails the copy, so a growing source can't fill the disk. dst is the
// caller's and out of the runner's reach, so it is written by path.
func copyNoFollow(ctx context.Context, srcs []string, dst string, room func() error) error {
	c := &treeCopy{ctx: ctx, room: room}
	for _, src := range srcs {
		parent, err := unix.Open(filepath.Dir(src), unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if err != nil {
			return fmt.Errorf("open %s: %w", filepath.Dir(src), err)
		}
		err = c.copyAt(parent, filepath.Base(src), src, filepath.Join(dst, filepath.Base(src)))
		unix.Close(parent)
		if err != nil {
			return err
		}
	}
	return nil
}

// copyAt copies the entry name in the folder open at dirfd (shown as from
// in errors) to the path to. An entry gone before it is opened is skipped,
// as cp does: a job of the repo deletes and renames as it builds.
func (c *treeCopy) copyAt(dirfd int, name, from, to string) error {
	if err := c.charge(entryCost); err != nil {
		return err
	}
	var st unix.Stat_t
	if err := unix.Fstatat(dirfd, name, &st, unix.AT_SYMLINK_NOFOLLOW); errors.Is(err, unix.ENOENT) {
		return nil
	} else if err != nil {
		return fmt.Errorf("stat %s: %w", from, err)
	}
	if testHookAfterStat != nil {
		testHookAfterStat(from)
	}
	switch st.Mode & unix.S_IFMT {
	case unix.S_IFLNK:
		l, err := readlinkAt(dirfd, name)
		if errors.Is(err, unix.ENOENT) {
			return nil
		} else if err != nil {
			return fmt.Errorf("readlink %s: %w", from, err)
		}
		if err := os.Symlink(l, to); err != nil {
			return err
		}
		return os.Lchown(to, int(st.Uid), int(st.Gid))
	case unix.S_IFDIR:
		return c.copyDirAt(dirfd, name, from, to)
	case unix.S_IFREG:
		return c.copyFileAt(dirfd, name, from, to)
	}
	return nil // sockets, fifos, devices: never cache content
}

func (c *treeCopy) copyDirAt(dirfd int, name, from, to string) error {
	fd, err := unix.Openat(dirfd, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if errors.Is(err, unix.ENOENT) {
		return nil
	} else if err != nil {
		return fmt.Errorf("open %s: %w", from, err)
	}
	d := os.NewFile(uintptr(fd), from)
	defer d.Close()
	fi, err := d.Stat()
	if err != nil {
		return err
	}
	if !fi.IsDir() {
		return fmt.Errorf("%s changed while it was copied", from)
	}
	if err := os.Mkdir(to, 0o700); err != nil {
		return err
	}
	for { // in batches, so a huge folder's names never sit in memory at once
		names, err := d.Readdirnames(1024)
		for _, n := range names {
			if err := c.copyAt(fd, n, filepath.Join(from, n), filepath.Join(to, n)); err != nil {
				return err
			}
		}
		if errors.Is(err, io.EOF) {
			return setMeta(to, fi)
		} else if err != nil {
			return fmt.Errorf("read %s: %w", from, err)
		}
	}
}

func (c *treeCopy) copyFileAt(dirfd int, name, from, to string) error {
	// O_NONBLOCK: a fifo swapped in for the file must not hang the open.
	fd, err := unix.Openat(dirfd, name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if errors.Is(err, unix.ENOENT) {
		return nil
	} else if err != nil {
		return fmt.Errorf("open %s: %w", from, err)
	}
	if err := unix.SetNonblock(fd, false); err != nil {
		unix.Close(fd)
		return err
	}
	in := os.NewFile(uintptr(fd), from)
	defer in.Close()
	fi, err := in.Stat()
	if err != nil {
		return err
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("%s changed while it was copied", from)
	}
	out, err := os.OpenFile(to, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if clone(out, in) != nil {
		if err := c.copyData(out, in, fi.Size()); err != nil {
			out.Close()
			return fmt.Errorf("copy %s: %w", from, err)
		}
	}
	if err := out.Close(); err != nil {
		return err
	}
	return setMeta(to, fi)
}

// copyRange copies n bytes at off from in to out, copyChunk at a time,
// checking ctx and room between chunks. It stops quietly where in ends.
func (c *treeCopy) copyRange(out, in *os.File, off, n int64) error {
	_, err1 := in.Seek(off, io.SeekStart)
	_, err2 := out.Seek(off, io.SeekStart)
	if err := errors.Join(err1, err2); err != nil {
		return err
	}
	for n > 0 {
		if err := c.charge(0); err != nil {
			return err
		}
		k, err := io.CopyN(out, in, min(n, copyChunk))
		c.since += k
		n -= k
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// setMeta gives the copy at to the owner, permission bits and modification
// time of fi. Owner first: a chown clears the bits a chmod set.
func setMeta(to string, fi os.FileInfo) error {
	if s, ok := fi.Sys().(*syscall.Stat_t); ok {
		if err := os.Lchown(to, int(s.Uid), int(s.Gid)); err != nil {
			return err
		}
	}
	if err := os.Chmod(to, fi.Mode().Perm()); err != nil {
		return err
	}
	return os.Chtimes(to, fi.ModTime(), fi.ModTime())
}

func readlinkAt(dirfd int, name string) (string, error) {
	for n := 256; ; n *= 2 {
		b := make([]byte, n)
		k, err := unix.Readlinkat(dirfd, name, b)
		if err != nil {
			return "", err
		}
		if k < n {
			return string(b[:k]), nil
		}
		if n >= 1<<16 {
			return "", errors.New("link target too long")
		}
	}
}
