//go:build !unix

package importer

import "os"

func fileOwner(os.FileInfo) (uid, gid int, ok bool) { return 0, 0, false }

func isPrivateUserGroup(int, int) bool { return false }
