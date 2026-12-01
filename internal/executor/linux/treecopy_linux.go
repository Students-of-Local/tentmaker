package linux

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

// cloneFile makes out share in's blocks (a reflink) where the file system
// can. An error means copy the bytes instead.
func cloneFile(out, in *os.File) error {
	return unix.IoctlFileClone(int(out.Fd()), int(in.Fd()))
}

// copyData copies in's data to out and leaves its holes as holes, so a
// sparse file a job made huge takes no more room in the copy than in the
// source. size is in's length when it was opened.
func (c *treeCopy) copyData(out, in *os.File, size int64) error {
	fd := int(in.Fd())
	for off := int64(0); off < size; {
		data, err := unix.Seek(fd, off, unix.SEEK_DATA)
		if errors.Is(err, unix.ENXIO) {
			break // only a hole is left
		}
		if err != nil {
			return err
		}
		if data >= size {
			break
		}
		hole, err := unix.Seek(fd, data, unix.SEEK_HOLE)
		if err != nil {
			return err
		}
		end := min(hole, size)
		if err := c.copyRange(out, in, data, end-data); err != nil {
			return err
		}
		off = end
	}
	return out.Truncate(size)
}
