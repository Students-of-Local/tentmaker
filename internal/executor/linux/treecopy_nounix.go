//go:build !unix

package linux

import (
	"context"
	"errors"
)

// copyNoFollow needs descriptor-relative opens; without them a copy fails
// and the job runs cold.
func copyNoFollow(ctx context.Context, srcs []string, dst string) error {
	return errors.ErrUnsupported
}
