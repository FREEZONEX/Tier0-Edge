//go:build darwin || linux

package nativeupgrade

import "syscall"

func programFreeBytes(path string) (uint64, error) {
	var disk syscall.Statfs_t
	e := syscall.Statfs(path, &disk)
	return disk.Bavail * uint64(disk.Bsize), e
}
