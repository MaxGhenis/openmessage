//go:build !(unix || windows)

package importer

import "os"

func openSignalImportLockFile(string) (*os.File, error) {
	return nil, nil
}

func tryLockSignalImportFile(*os.File) error {
	return nil
}

func unlockSignalImportFile(*os.File) error {
	return nil
}
