package main

import (
	"errors"
	"fmt"
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

func moveMappingNoReplace(source, target string) error {
	err := unix.Renameat2(unix.AT_FDCWD, source, unix.AT_FDCWD, target, unix.RENAME_NOREPLACE)
	if err == nil {
		return nil
	}
	if !errors.Is(err, unix.ENOSYS) && !errors.Is(err, unix.EINVAL) && !errors.Is(err, unix.EOPNOTSUPP) {
		return err
	}
	// Some filesystems reject RENAME_NOREPLACE. A hard link supplies the same
	// atomic no-replace guarantee for files, which is what every caller moves.
	if linkErr := os.Link(source, target); linkErr != nil {
		if errors.Is(linkErr, os.ErrExist) {
			return os.ErrExist
		}
		return err
	}
	return os.Remove(source)
}

func mappingFileID(file *os.File, info os.FileInfo) (string, error) {
	stat := info.Sys().(*syscall.Stat_t)
	fd := int(file.Fd())
	var extra unix.Statx_t
	hasBirth := unix.Statx(fd, "", unix.AT_EMPTY_PATH, unix.STATX_BTIME, &extra) == nil && extra.Mask&unix.STATX_BTIME != 0
	var fs unix.Statfs_t
	if unix.Fstatfs(fd, &fs) == nil && (fs.Type == unix.MSDOS_SUPER_MAGIC || fs.Type == unix.EXFAT_SUPER_MAGIC) {
		// These filesystems can assign a new inode when a file is reopened.
		if hasBirth {
			return fmt.Sprintf("content:%d:%d", extra.Btime.Sec, extra.Btime.Nsec), nil
		}
		return fmt.Sprintf("content:%d", info.ModTime().UnixNano()), nil
	}
	if hasBirth {
		return fmt.Sprintf("%x:%x:%d:%d", stat.Dev, stat.Ino, extra.Btime.Sec, extra.Btime.Nsec), nil
	}
	return fmt.Sprintf("%x:%x", stat.Dev, stat.Ino), nil
}
