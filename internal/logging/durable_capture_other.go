//go:build !darwin && !linux && !freebsd

package logging

import (
	"errors"
	"os"
)

func captureFreeBytes(string) (uint64, error) {
	return 0, errors.New("durable request capture requires filesystem capacity reporting")
}

func lockCaptureDirectory(*os.File) error {
	return errors.New("durable request capture requires filesystem locking")
}
