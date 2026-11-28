// Package fsx contains the low-level filesystem primitives hardlinkerr needs:
// stable file identities (device + inode), link counts and atomic hardlinks.
package fsx

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// FileID uniquely identifies a file on a host: two paths with the same FileID
// are hardlinks of the same data.
type FileID struct {
	Dev uint64 `json:"d"`
	Ino uint64 `json:"i"`
}

// IsZero reports whether the ID is unset.
func (f FileID) IsZero() bool { return f.Dev == 0 && f.Ino == 0 }

func (f FileID) String() string { return fmt.Sprintf("%d:%d", f.Dev, f.Ino) }

// Info is the subset of stat data the engine uses.
type Info struct {
	ID      FileID
	Size    int64
	ModUnix int64
	Nlink   uint64
}

// Stat returns identity data for path without following a final symlink.
func Stat(path string) (Info, error) {
	st, err := os.Lstat(path)
	if err != nil {
		return Info{}, err
	}
	return fromFileInfo(path, st)
}

// FromDirEntry builds Info from a DirEntry (one lstat, reused by ReadDir on unix).
func FromDirEntry(dir string, d fs.DirEntry) (Info, error) {
	st, err := d.Info()
	if err != nil {
		return Info{}, err
	}
	return fromFileInfo(filepath.Join(dir, d.Name()), st)
}

// ErrCrossDevice is returned when source and destination are on different filesystems.
var ErrCrossDevice = errors.New("source et destination sur des systèmes de fichiers différents (EXDEV)")

// LinkAtomic makes dst a hardlink of src. If dst already exists it is replaced
// atomically (link to a temp name, then rename), so a failure never leaves the
// destination missing.
func LinkAtomic(src, dst string) error {
	if _, err := os.Lstat(dst); errors.Is(err, fs.ErrNotExist) {
		return wrapLinkErr(os.Link(src, dst))
	}
	tmp := dst + ".hlk-tmp"
	_ = os.Remove(tmp)
	if err := os.Link(src, tmp); err != nil {
		return wrapLinkErr(err)
	}
	if err := os.Rename(tmp, dst); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

func wrapLinkErr(err error) error {
	if err != nil && isCrossDevice(err) {
		return fmt.Errorf("%w: %v", ErrCrossDevice, err)
	}
	return err
}

// DeviceOf returns the device of path or of its closest existing parent.
func DeviceOf(path string) (uint64, error) {
	p := path
	for {
		info, err := Stat(p)
		if err == nil {
			return info.ID.Dev, nil
		}
		parent := filepath.Dir(p)
		if parent == p {
			return 0, err
		}
		p = parent
	}
}

// Within reports whether target is strictly inside root (never root itself).
func Within(root, target string) bool {
	if root == "" || target == "" {
		return false
	}
	r, err1 := filepath.Abs(root)
	t, err2 := filepath.Abs(target)
	if err1 != nil || err2 != nil {
		return false
	}
	rel, err := filepath.Rel(filepath.Clean(r), filepath.Clean(t))
	if err != nil || rel == "." {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// MkdirAllOwned creates dir (and parents) and chowns every directory it created.
// Ownership is applied to directories only: chowning a hardlink would change the
// shared inode, i.e. the source file too.
func MkdirAllOwned(dir string, uid, gid int) error {
	var created []string
	p := filepath.Clean(dir)
	for {
		if _, err := os.Stat(p); err == nil {
			break
		}
		created = append(created, p)
		parent := filepath.Dir(p)
		if parent == p {
			break
		}
		p = parent
	}
	if err := os.MkdirAll(dir, 0o775); err != nil {
		return err
	}
	if uid >= 0 || gid >= 0 {
		for _, c := range created {
			_ = chown(c, uid, gid)
		}
	}
	return nil
}
