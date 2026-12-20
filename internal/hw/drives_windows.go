//go:build windows

package hw

import (
	"path/filepath"
	"syscall"
	"unsafe"
)

var (
	procGetLogicalDrives     = kernel32.NewProc("GetLogicalDrives")
	procGetDriveType         = kernel32.NewProc("GetDriveTypeW")
	procGetVolumeInformation = kernel32.NewProc("GetVolumeInformationW")
)

const (
	driveRemovable = 2
	driveFixed     = 3
	driveRemote    = 4
	driveRAMDisk   = 6
)

// Drives lists the drive letters that hold a disk. CD/DVD drives are left
// out, and so are card readers without a card (their size reads as zero).
func Drives() []Drive {
	mask, _, _ := procGetLogicalDrives.Call()
	var out []Drive
	for i := 0; i < 26; i++ {
		if mask&(1<<uint(i)) == 0 {
			continue
		}
		root := string(rune('A'+i)) + `:\`
		p := utf16(root)
		t, _, _ := procGetDriveType.Call(uintptr(unsafe.Pointer(p)))
		if t != driveRemovable && t != driveFixed && t != driveRemote && t != driveRAMDisk {
			continue
		}
		free, total := diskSpace(root)
		if total == 0 {
			continue
		}
		label, fs := volumeInfo(root)
		out = append(out, Drive{Path: root, Label: label, Total: total, Free: free,
			Removable: t == driveRemovable, Network: t == driveRemote, FS: fs})
	}
	return out
}

// volumeInfo returns the volume name and file system of a drive root.
func volumeInfo(root string) (label, fs string) {
	name := make([]uint16, 261)
	fsys := make([]uint16, 261)
	r, _, _ := procGetVolumeInformation.Call(uintptr(unsafe.Pointer(utf16(root))), uintptr(unsafe.Pointer(&name[0])), uintptr(len(name)),
		0, 0, 0, uintptr(unsafe.Pointer(&fsys[0])), uintptr(len(fsys)))
	if r == 0 {
		return "", ""
	}
	return syscall.UTF16ToString(name), syscall.UTF16ToString(fsys)
}

func fsName(path string) string {
	vol := filepath.VolumeName(path)
	if vol == "" {
		return ""
	}
	_, fs := volumeInfo(vol + `\`)
	return fs
}
