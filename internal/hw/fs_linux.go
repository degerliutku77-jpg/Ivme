package hw

import "syscall"

func statfsName(fs *syscall.Statfs_t) string {
	switch uint32(fs.Type) {
	case 0x4d44:
		return "FAT32"
	case 0x2011bab0:
		return "exFAT"
	case 0x5346544e, 0x7366746e:
		return "NTFS"
	case 0xef53:
		return "ext4"
	case 0x9123683e:
		return "btrfs"
	case 0x58465342:
		return "xfs"
	}
	return ""
}

func fsName(path string) string {
	var fs syscall.Statfs_t
	if syscall.Statfs(path, &fs) != nil {
		return ""
	}
	if n := statfsName(&fs); n != "" {
		return n
	}
	return "other"
}
