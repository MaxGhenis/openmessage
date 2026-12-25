package cmd

import (
	"runtime"
	"testing"
)

// hasUnixModes is false on Windows, where Go reports every directory as 0777
// and every writable file as 0666: Windows keeps no Unix permission bits, and
// the data directory is private through its profile ACL instead. Tests check
// 0600/0700 modes only where they exist.
var hasUnixModes = runtime.GOOS != "windows"

// skipShellScriptOnWindows skips a test whose fixture is a "#!/bin/sh"
// script run directly, which Windows cannot execute.
func skipShellScriptOnWindows(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("runs a #!/bin/sh fixture script, which Windows cannot execute")
	}
}
