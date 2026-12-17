//go:build !unix

package importer

import "os"

func fileOwner(os.FileInfo) (uid int, ok bool) { return 0, false }
