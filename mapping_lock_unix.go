//go:build darwin || linux

package main

import (
	"errors"
	"fmt"
	"os"
	"syscall"
	"time"
)

func lockMappingDirectoryFile(file *os.File) (func(), error) {
	var last error
	for attempt := 0; attempt < mappingLockAttempts; attempt++ {
		err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		switch {
		case err == nil:
			// Closing the directory descriptor releases the lock.
			return func() {}, nil
		case errors.Is(err, syscall.EINTR):
			continue
		case errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN):
			last = err
			time.Sleep(mappingLockInterval)
		case errors.Is(err, syscall.ENOTSUP) || errors.Is(err, syscall.EOPNOTSUPP) || errors.Is(err, syscall.ENOLCK):
			// Filesystems without flock support must not turn into a load
			// failure: run without the cross-process lock instead.
			return func() {}, nil
		default:
			return nil, err
		}
	}
	return nil, fmt.Errorf("%w: %v", errMappingLockBusy, last)
}
