//go:build darwin || linux || freebsd

package logging

import (
	"golang.org/x/sys/unix"
	"os"
)

func captureFreeBytes(path string) (uint64, error) {
	var info unix.Statfs_t
	if err := unix.Statfs(path, &info); err != nil {
		return 0, err
	}
	return uint64(info.Bavail) * uint64(info.Bsize), nil
}

func lockCaptureDirectory(file *os.File) error {
	return unix.Flock(int(file.Fd()), unix.LOCK_EX|unix.LOCK_NB)
}
