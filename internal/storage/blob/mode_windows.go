//go:build windows

package blob

// reportedPrivateFileMode is the permission os.Stat reports for a blob after
// Chmod(privateFileMode). Windows keeps no Unix permission bits: Chmod only
// sets or clears the read-only attribute, and a writable file always reads
// back as 0666. Privacy there comes from the profile directory's ACL.
const reportedPrivateFileMode = 0o666
