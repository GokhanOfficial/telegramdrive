//go:build !linux

package chunkcache

import (
	"errors"
	"os"
)

var errUnsupported = errors.New("download disk cache is supported on Linux")

func lockDirectory(*os.File) error {
	return errUnsupported
}

func diskSpace(*os.File) (uint64, uint64, error) {
	return 0, 0, errUnsupported
}
