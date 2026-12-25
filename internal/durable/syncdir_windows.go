//go:build windows

package durable

import (
	"fmt"
	"os"
)

// syncDir does not flush on Windows (see SyncDir); it reports a path that is
// gone or not a directory, as the Unix open would.
func syncDir(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return &os.PathError{Op: "sync", Path: path, Err: fmt.Errorf("not a directory")}
	}
	return nil
}
