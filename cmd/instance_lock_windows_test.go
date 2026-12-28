package cmd

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/windows"
)

// Check the identity of the opened handle without writing through it.
func TestInstanceLockOpenPinsReparsePoint(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "fixture")
	if err := os.WriteFile(target, []byte("fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, instanceLockName)
	if err := os.Symlink(target, path); err != nil {
		if errors.Is(err, windows.ERROR_PRIVILEGE_NOT_HELD) {
			t.Skip("creating the symlink requires Developer Mode or symlink privilege")
		}
		t.Fatal(err)
	}
	f, err := openInstanceLockFile(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var data windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(windows.Handle(f.Fd()), &data); err != nil {
		t.Fatal(err)
	}
	if data.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT == 0 {
		t.Fatal("expected a handle to the reparse point")
	}
}

// Compare against a sibling created under a known owner-only inheritable ACL.
// A Unix mode reported by os.Stat cannot verify this Windows property.
func TestInstanceLockInheritsPrivateDirectoryDACL(t *testing.T) {
	dir := t.TempDir()
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	sd, err := windows.SecurityDescriptorFromString("D:P(A;OICI;FA;;;" + user.User.Sid.String() + ")")
	if err != nil {
		t.Fatal(err)
	}
	acl, _, err := sd.DACL()
	if err != nil {
		t.Fatal(err)
	}
	err = windows.SetNamedSecurityInfo(dir, windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, acl, nil)
	if err != nil {
		t.Fatal(err)
	}
	sibling := filepath.Join(dir, "reference")
	if err := os.WriteFile(sibling, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, instanceLockName)
	lock, err := acquireInstanceLock(path, instanceLockRecord{})
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	getDACL := func(path string) string {
		t.Helper()
		sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
		if err != nil {
			t.Fatal(err)
		}
		acl, _, err := sd.DACL()
		if err != nil || acl == nil || acl.AceCount != 1 {
			t.Fatalf("expected a single inherited permission entry for %s (err %v)", path, err)
		}
		return sd.String()
	}
	if getDACL(path) != getDACL(sibling) {
		t.Fatal("lock DACL differs from the inherited private DACL")
	}
}
