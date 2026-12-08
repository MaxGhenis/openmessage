//go:build unix

package googlecookies

import "syscall"

const openNonBlockFlag = syscall.O_NONBLOCK
