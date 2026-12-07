//go:build !unix

package signallive

import (
	"fmt"
	"os"
)

func validateExistingPrivateDir(dir string) error {
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return fmt.Errorf("temp root %s is not a real directory", dir)
	}
	return nil
}

func ensurePrivateDir(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	return validateExistingPrivateDir(dir)
}
