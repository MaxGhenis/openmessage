//go:build !unix

package cmd

import (
	"errors"

	"github.com/rs/zerolog"
)

// RunCompact is not available on Windows yet: compaction walks the data
// directory with openat(O_NOFOLLOW), which has no direct Windows equivalent.
func RunCompact(_ zerolog.Logger, _ ...string) error {
	return errors.New("compact is not supported on Windows yet")
}
