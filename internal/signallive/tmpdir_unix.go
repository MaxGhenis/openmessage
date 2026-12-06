//go:build unix

package signallive

import (
	"fmt"
	"os"
	"syscall"
)

// ensurePrivateDir verifies that dir is a non-symlink directory owned by the
// current user and restricted to 0700, creating it if absent.
func ensurePrivateDir(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return fmt.Errorf("temp root %s is not a real directory", dir)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("temp root %s missing ownership metadata", dir)
	}
	if int(stat.Uid) != os.Getuid() {
		return fmt.Errorf("temp root %s is owned by uid %d, want %d", dir, stat.Uid, os.Getuid())
	}
	if info.Mode().Perm()&0o077 != 0 {
		if err := os.Chmod(dir, 0o700); err != nil {
			return fmt.Errorf("restrict temp root %s permissions: %w", dir, err)
		}
	}
	return nil
}
