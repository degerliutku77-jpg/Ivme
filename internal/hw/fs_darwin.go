package hw

import (
	"strings"
	"syscall"
)

func statfsName(fs *syscall.Statfs_t) string {
	b := make([]byte, 0, len(fs.Fstypename))
	for _, c := range fs.Fstypename {
		if c == 0 {
			break
		}
		b = append(b, byte(c))
	}
	switch n := strings.ToLower(string(b)); n {
	case "msdos":
		return "FAT32"
	case "exfat":
		return "exFAT"
	case "ntfs":
		return "NTFS"
	case "apfs":
		return "APFS"
	case "hfs":
		return "HFS+"
	default:
		return n
	}
}

func fsName(path string) string {
	var fs syscall.Statfs_t
	if syscall.Statfs(path, &fs) != nil {
		return ""
	}
	return statfsName(&fs)
}
