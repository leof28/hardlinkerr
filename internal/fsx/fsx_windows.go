//go:build windows

package fsx

import (
	"errors"
	"io/fs"
	"syscall"
)

// On Windows the file identity comes from GetFileInformationByHandle
// (volume serial number + 64-bit file index), which is what NTFS hardlinks share.
func fromFileInfo(path string, st fs.FileInfo) (Info, error) {
	p, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return Info{}, err
	}
	h, err := syscall.CreateFile(p, 0, syscall.FILE_SHARE_READ|syscall.FILE_SHARE_WRITE|syscall.FILE_SHARE_DELETE,
		nil, syscall.OPEN_EXISTING, syscall.FILE_FLAG_BACKUP_SEMANTICS|syscall.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return Info{}, err
	}
	defer syscall.CloseHandle(h)
	var d syscall.ByHandleFileInformation
	if err := syscall.GetFileInformationByHandle(h, &d); err != nil {
		return Info{}, err
	}
	return Info{
		ID:      FileID{Dev: uint64(d.VolumeSerialNumber), Ino: uint64(d.FileIndexHigh)<<32 | uint64(d.FileIndexLow)},
		Size:    st.Size(),
		ModUnix: st.ModTime().Unix(),
		Nlink:   uint64(d.NumberOfLinks),
	}, nil
}

func isCrossDevice(err error) bool {
	// ERROR_NOT_SAME_DEVICE = 17
	var errno syscall.Errno
	return errors.As(err, &errno) && errno == 17
}

func chown(string, int, int) error { return nil }
