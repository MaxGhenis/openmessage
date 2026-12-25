// Package durable holds the filesystem steps that make a rename or create
// survive a crash, for the platforms that need them.
package durable

// SyncDir makes the directory entries in path durable: a file created,
// renamed or removed there stays so after a crash. Call it after the change,
// on each directory whose entries changed (both sides of a cross-directory
// rename).
//
// On Unix it fsyncs the directory. Windows has no equivalent a regular user
// can call: FlushFileBuffers needs a handle with write access, which a
// directory opened for reading lacks ("Access is denied"), and NTFS journals
// directory changes itself. SQLite does not sync directories on Windows for
// the same reason. There SyncDir only checks that path is still a directory,
// so a caller that syncs a directory someone removed still hears about it.
func SyncDir(path string) error {
	return syncDir(path)
}
