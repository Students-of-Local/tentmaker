//go:build unix && !linux

package linux

import (
	"errors"
	"os"
)

// cloneFile has no reflink here: copy the bytes.
func cloneFile(out, in *os.File) error { return errors.ErrUnsupported }
