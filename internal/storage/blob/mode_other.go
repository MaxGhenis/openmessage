//go:build !windows

package blob

// reportedPrivateFileMode is the permission os.Stat reports for a blob after
// Chmod(privateFileMode).
const reportedPrivateFileMode = privateFileMode
