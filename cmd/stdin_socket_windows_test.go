package cmd

import (
	"os"
	"testing"
)

// stdinSocket returns nil on Windows, which has no socket pairs. Node gives a
// child a named pipe there.
func stdinSocket(*testing.T) *os.File { return nil }
