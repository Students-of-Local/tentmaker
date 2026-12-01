//go:build linux

package repocache

import (
	"errors"

	"golang.org/x/sys/unix"
)

// exchange swaps cp in for shared in one step, so no one ever sees the
// repo without a folder. The old folder ends up at cp. A file system that
// can't exchange gets the two renames.
func exchange(shared, cp string) (string, error) {
	err := unix.Renameat2(unix.AT_FDCWD, shared, unix.AT_FDCWD, cp, unix.RENAME_EXCHANGE)
	if errors.Is(err, unix.EINVAL) || errors.Is(err, unix.ENOSYS) {
		return swapByRename(shared, cp)
	}
	if err != nil {
		return "", err
	}
	return cp, nil
}
