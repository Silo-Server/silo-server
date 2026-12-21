//go:build windows

package fspath

import (
	"fmt"
	"os"
	"unsafe"

	"golang.org/x/sys/windows"
)

type windowsFileBasicInfo struct {
	CreationTime   int64
	LastAccessTime int64
	LastWriteTime  int64
	ChangeTime     int64
	FileAttributes uint32
}

func fileRevision(file *os.File, _ os.FileInfo) (string, FileStamp, bool) {
	if file == nil {
		return "", FileStamp{}, false
	}
	handle := windows.Handle(file.Fd())

	var identity windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(handle, &identity); err != nil {
		return "", FileStamp{}, false
	}

	var basic windowsFileBasicInfo
	if err := windows.GetFileInformationByHandleEx(
		handle,
		windows.FileBasicInfo,
		(*byte)(unsafe.Pointer(&basic)),
		uint32(unsafe.Sizeof(basic)),
	); err != nil {
		return "", FileStamp{}, false
	}

	size := uint64(identity.FileSizeHigh)<<32 | uint64(identity.FileSizeLow)
	fileID := uint64(identity.FileIndexHigh)<<32 | uint64(identity.FileIndexLow)
	revision := fmt.Sprintf(
		"windows:%x:%x:%x:%x:%x",
		identity.VolumeSerialNumber,
		fileID,
		basic.ChangeTime,
		basic.LastWriteTime,
		size,
	)
	return revision, FileStamp{
		ID: fileID, Device: uint64(identity.VolumeSerialNumber),
		Links: uint64(identity.NumberOfLinks), Mode: basic.FileAttributes,
	}, true
}
