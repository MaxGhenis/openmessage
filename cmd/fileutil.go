package cmd

import (
	"errors"
	"os"
)

// fileSizeOrZero returns the size of path, or zero when it does not exist.
func fileSizeOrZero(path string) (int64, error) {
	info, err := os.Stat(path)
	if os.IsNotExist(err) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	return info.Size(), nil
}

// minSQLiteFileBytes is SQLite's smallest page. A WAL-mode store always holds
// at least its first page in the main file, because the switch to WAL mode
// writes page 1 there.
const minSQLiteFileBytes = 512

var errTruncatedStore = errors.New("the store's main file holds less than one SQLite page, as after an interrupted copy; compact stops before SQLite opens it, because SQLite deletes a write-ahead log beside a main file it takes for empty, even when it only reads, so keep the -wal and restore the store from a backup")
