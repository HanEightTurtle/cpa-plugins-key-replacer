package main

import (
	"fmt"
	"os"
	"runtime"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	mappingKernel32     = syscall.NewLazyDLL("kernel32.dll")
	createMappingMutex  = mappingKernel32.NewProc("CreateMutexW")
	releaseMappingMutex = mappingKernel32.NewProc("ReleaseMutex")
)

func windowsMappingFileInfo(file *os.File) (syscall.ByHandleFileInformation, error) {
	var info syscall.ByHandleFileInformation
	err := syscall.GetFileInformationByHandle(syscall.Handle(file.Fd()), &info)
	return info, err
}

func mappingFileID(file *os.File, _ os.FileInfo) (string, error) {
	info, err := windowsMappingFileInfo(file)
	if err != nil {
		return "", err
	}
	var name [32]uint16
	if err := windows.GetVolumeInformationByHandle(windows.Handle(file.Fd()), nil, 0, nil, nil, nil, &name[0], uint32(len(name))); err == nil {
		switch windows.UTF16ToString(name[:]) {
		case "FAT", "FAT32", "exFAT":
			// FAT file indexes can change after rename. Match the birth time
			// and digest, with the private staging slot as evidence of the move.
			return fmt.Sprintf("content:%08x:%d", info.VolumeSerialNumber, info.CreationTime.Nanoseconds()), nil
		}
	}
	return fmt.Sprintf("%08x:%08x%08x:%d", info.VolumeSerialNumber, info.FileIndexHigh, info.FileIndexLow, info.CreationTime.Nanoseconds()), nil
}

func lockMappingDirectoryFile(file *os.File) (func(), error) {
	info, err := windowsMappingFileInfo(file)
	if err != nil {
		return nil, err
	}
	// Windows mutexes are owned by a thread, including across abandoned waits.
	name := fmt.Sprintf("Global\\keyword-replacer-%08x-%08x%08x", info.VolumeSerialNumber, info.FileIndexHigh, info.FileIndexLow)
	wideName, err := syscall.UTF16PtrFromString(name)
	if err != nil {
		return nil, err
	}
	runtime.LockOSThread()
	handle, _, err := createMappingMutex.Call(0, 0, uintptr(unsafe.Pointer(wideName)))
	if handle == 0 {
		runtime.UnlockOSThread()
		return nil, err
	}
	status, err := syscall.WaitForSingleObject(syscall.Handle(handle), uint32(mappingLockTimeout/time.Millisecond))
	const waitAbandoned = 0x80
	if err != nil || status != syscall.WAIT_OBJECT_0 && status != waitAbandoned {
		syscall.CloseHandle(syscall.Handle(handle))
		runtime.UnlockOSThread()
		if status == syscall.WAIT_TIMEOUT {
			return nil, fmt.Errorf("%w: %v", errMappingLockBusy, err)
		}
		return nil, fmt.Errorf("wait for directory mutex (status %#x): %v", status, err)
	}
	return func() {
		releaseMappingMutex.Call(handle)
		syscall.CloseHandle(syscall.Handle(handle))
		runtime.UnlockOSThread()
	}, nil
}
