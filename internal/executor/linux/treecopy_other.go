//go:build unix && !linux

package linux

import (
	"errors"
	"os"
)

// cloneFile has no reflink here: copy the bytes.
func cloneFile(out, in *os.File) error { return errors.ErrUnsupported }

// copyData copies all of in to out; holes are written out here.
func (c *treeCopy) copyData(out, in *os.File, size int64) error {
	return c.copyRange(out, in, 0, size)
}
