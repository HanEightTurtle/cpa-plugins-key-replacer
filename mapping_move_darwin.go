package main

import (
	"fmt"
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

func moveMappingNoReplace(source, target string) error {
	return unix.RenamexNp(source, target, unix.RENAME_EXCL)
}

func mappingFileID(file *os.File, info os.FileInfo) (string, error) {
	stat := info.Sys().(*syscall.Stat_t)
	var fs unix.Statfs_t
	if unix.Fstatfs(int(file.Fd()), &fs) == nil {
		switch unix.ByteSliceToString(fs.Fstypename[:]) {
		case "msdos", "exfat":
			return fmt.Sprintf("content:%d:%d", stat.Birthtimespec.Sec, stat.Birthtimespec.Nsec), nil
		}
	}
	return fmt.Sprintf("%x:%x:%x:%d:%d", stat.Dev, stat.Ino, stat.Gen, stat.Birthtimespec.Sec, stat.Birthtimespec.Nsec), nil
}
