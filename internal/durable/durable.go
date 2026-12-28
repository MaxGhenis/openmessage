// Package durable provides platform-specific directory synchronization.
package durable

// SyncDir flushes the directory on Unix. Call it after changing entries,
// on each affected directory. On Windows it only verifies that path is a
// directory. Success there gives no assurance that the most recent create,
// rename, or removal will survive power loss.
func SyncDir(path string) error {
	return syncDir(path)
}
