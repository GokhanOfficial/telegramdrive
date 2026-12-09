package chunkcache

import (
	"errors"
	"os"
	"syscall"
)

func lockDirectory(dir *os.File) error {
	return syscall.Flock(int(dir.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
}

// Use filesystem blocks available to unprivileged users.
func diskSpace(dir *os.File) (available, blockSize uint64, err error) {
	var stat syscall.Statfs_t
	if err := syscall.Fstatfs(int(dir.Fd()), &stat); err != nil {
		return 0, 0, err
	}
	block := stat.Frsize
	if block <= 0 {
		block = stat.Bsize
	}
	if block <= 0 {
		return 0, 0, errors.New("invalid filesystem block size")
	}
	return stat.Bavail, uint64(block), nil
}
