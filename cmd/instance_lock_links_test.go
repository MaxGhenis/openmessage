package cmd

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestInstanceLockPreservesLinkedFile(t *testing.T) {
	dir := t.TempDir()
	fixture := filepath.Join(dir, "fixture.txt")
	const contents = "ordinary fixture contents"
	if err := os.WriteFile(fixture, []byte(contents), 0o640); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(fixture)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, instanceLockName)
	if err := os.Link(fixture, path); err != nil {
		t.Fatal(err)
	}
	if lock, err := acquireInstanceLock(path, instanceLockRecord{}); err == nil {
		lock.Close()
		t.Fatal("accepted a lock file with two names")
	}
	got, err := os.ReadFile(fixture)
	if err != nil || string(got) != contents {
		t.Fatalf("linked contents = %q, %v", got, err)
	}
	after, err := os.Stat(fixture)
	if err != nil {
		t.Fatal(err)
	}
	if after.Mode() != before.Mode() {
		t.Fatalf("linked file mode changed from %v to %v", before.Mode(), after.Mode())
	}
}

func TestInstanceLockContentionAndReacquire(t *testing.T) {
	path := filepath.Join(t.TempDir(), instanceLockName)
	first, err := acquireInstanceLock(path, instanceLockRecord{PID: 123})
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	if second, err := acquireInstanceLock(path, instanceLockRecord{PID: 456}); !errors.Is(err, errInstanceLockHeld) {
		if second != nil {
			second.Close()
		}
		t.Fatalf("contended lock = %v, want lock held", err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	second, err := acquireInstanceLock(path, instanceLockRecord{PID: 456})
	if err != nil {
		t.Fatal(err)
	}
	if err := second.Close(); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if hasUnixModes && info.Mode().Perm() != 0o600 {
		t.Fatalf("lock permissions = %o, want 0600", info.Mode().Perm())
	}
}
