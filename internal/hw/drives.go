package hw

import (
	"path/filepath"
	"runtime"
	"strings"
)

// Drive is a disk the user can keep models on: a drive letter on Windows,
// a mounted volume elsewhere.
type Drive struct {
	Path      string `json:"path"`  // C:\ or the mount point
	Label     string `json:"label"` // volume name, may be empty
	Total     uint64 `json:"total"`
	Free      uint64 `json:"free"`
	Removable bool   `json:"removable"` // USB sticks and external disks
	Network   bool   `json:"network,omitempty"`
	ReadOnly  bool   `json:"readOnly,omitempty"` // e.g. an NTFS disk on a Mac
	FS        string `json:"fs,omitempty"`       // file system: NTFS, FAT32, exFAT, ext4...
}

// MaxFATFile is the largest file FAT32 can hold (4 GB minus one byte).
// USB sticks often come formatted this way; most models are bigger.
const MaxFATFile = 1<<32 - 1

// IsFAT reports whether fs is FAT12/16/32 (not exFAT).
func IsFAT(fs string) bool {
	switch strings.ToLower(fs) {
	case "fat", "fat12", "fat16", "fat32", "vfat", "msdos":
		return true
	}
	return false
}

// FileSystem names the file system that holds path (or its nearest
// existing parent folder), "" when unknown.
func FileSystem(path string) string {
	p := filepath.Clean(path)
	for {
		if fs := fsName(p); fs != "" {
			return fs
		}
		parent := filepath.Dir(p)
		if parent == p {
			return ""
		}
		p = parent
	}
}

// Within reports whether path lies on d (d.Path itself included).
func (d Drive) Within(path string) bool {
	root, p := filepath.Clean(d.Path), filepath.Clean(path)
	if runtime.GOOS == "windows" {
		root, p = strings.ToLower(root), strings.ToLower(p)
	}
	if p == root {
		return true
	}
	return strings.HasPrefix(p, strings.TrimSuffix(root, string(filepath.Separator))+string(filepath.Separator))
}

// DriveOf returns the drive that holds path: the one with the longest
// matching mount point, so /media/me/disk wins over /.
func DriveOf(drives []Drive, path string) (Drive, bool) {
	best, found := Drive{}, false
	for _, d := range drives {
		if d.Within(path) && (!found || len(filepath.Clean(d.Path)) > len(filepath.Clean(best.Path))) {
			best, found = d, true
		}
	}
	return best, found
}
