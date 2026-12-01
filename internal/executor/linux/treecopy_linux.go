package linux

import (
	"os"

	"golang.org/x/sys/unix"
)

// cloneFile makes out share in's blocks (a reflink) where the file system
// can. An error means copy the bytes instead.
func cloneFile(out, in *os.File) error {
	return unix.IoctlFileClone(int(out.Fd()), int(in.Fd()))
}
