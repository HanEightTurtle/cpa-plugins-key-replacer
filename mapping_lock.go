package main

import (
	"errors"
	"fmt"
	"os"
	"time"
)

const (
	mappingLockAttempts = 20
	mappingLockInterval = 50 * time.Millisecond
	mappingLockTimeout  = mappingLockAttempts * mappingLockInterval
)

var errMappingLockBusy = errors.New("the mapping directory is locked by another process")

type mappingDirectoryLock struct {
	info    os.FileInfo
	release func()
}

// Lock the directory's identity without creating files in read-only configs.
// A missing directory is locked immediately after the first create makes it.
func lockMappingDirectory(dir string) (*mappingDirectoryLock, error) {
	file, err := os.Open(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	info, err := file.Stat()
	if err != nil {
		file.Close()
		return nil, err
	}
	if !info.IsDir() {
		file.Close()
		return nil, fmt.Errorf("config_path %q must be a directory", dir)
	}

	unlock, err := lockMappingDirectoryFile(file)
	if err != nil {
		file.Close()
		return nil, fmt.Errorf("lock mapping directory %q: %w", dir, err)
	}
	lock := &mappingDirectoryLock{info: info, release: func() {
		unlock()
		file.Close()
	}}
	current, err := os.Stat(dir)
	if err == nil && !os.SameFile(info, current) {
		err = fmt.Errorf("mapping directory %q was replaced while acquiring its lock", dir)
	}
	if err != nil {
		lock.close()
		return nil, err
	}
	return lock, nil
}

func (lock *mappingDirectoryLock) close() {
	if lock != nil {
		lock.release()
	}
}
