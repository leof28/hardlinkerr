//go:build unix

package fsx

import (
	"errors"
	"io/fs"
	"os"
	"syscall"
)

func fromFileInfo(_ string, st fs.FileInfo) (Info, error) {
	sys, ok := st.Sys().(*syscall.Stat_t)
	if !ok {
		return Info{}, errors.New("stat_t indisponible")
	}
	return Info{
		ID:      FileID{Dev: uint64(sys.Dev), Ino: uint64(sys.Ino)},
		Size:    st.Size(),
		ModUnix: st.ModTime().Unix(),
		Nlink:   uint64(sys.Nlink),
	}, nil
}

func isCrossDevice(err error) bool { return errors.Is(err, syscall.EXDEV) }

func chown(path string, uid, gid int) error { return os.Lchown(path, uid, gid) }
