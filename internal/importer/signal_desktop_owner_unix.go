//go:build unix

package importer

import (
	"os"
	"os/user"
	"strconv"
	"strings"
	"syscall"
)

func fileOwner(info os.FileInfo) (uid, gid int, ok bool) {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, 0, false
	}
	return int(stat.Uid), int(stat.Gid), true
}

// isPrivateUserGroup reports whether gid is uid's own single-user private group
// (e.g., Ubuntu/Fedora umask 0002 User Private Groups) with no other members.
func isPrivateUserGroup(uid, gid int) bool {
	if uid != gid || gid == 0 {
		return false
	}
	u, err := user.LookupId(strconv.Itoa(uid))
	if err != nil || u.Gid != strconv.Itoa(gid) {
		return false
	}
	raw, err := os.ReadFile("/etc/group")
	if err != nil {
		return false
	}
	gidStr := strconv.Itoa(gid)
	for _, line := range strings.Split(string(raw), "\n") {
		fields := strings.Split(strings.TrimSpace(line), ":")
		if len(fields) < 4 || fields[2] != gidStr {
			continue
		}
		if fields[3] == "" {
			return true
		}
		for _, member := range strings.Split(fields[3], ",") {
			if member != "" && member != u.Username {
				return false
			}
		}
		return true
	}
	return false
}
