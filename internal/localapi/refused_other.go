//go:build !windows

package localapi

func isPlatformConnectionRefused(error) bool { return false }
