//go:build !unix

package importer

import (
	"fmt"
	"os"
)

func isOwnedTempDir(os.FileInfo) bool {
	return true
}

func platformProcessAlive(int) bool {
	return false
}

func openRegularFile(path string) (*os.File, os.FileInfo, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, nil, fmt.Errorf("expected regular file for %s, got mode %s", path, info.Mode())
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, err
	}
	statInfo, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, nil, err
	}
	if !statInfo.Mode().IsRegular() {
		_ = f.Close()
		return nil, nil, fmt.Errorf("expected regular file for %s, got mode %s", path, statInfo.Mode())
	}
	return f, statInfo, nil
}
