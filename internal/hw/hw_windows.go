//go:build windows

package hw

import (
	"encoding/binary"
	"strings"
	"syscall"
	"unsafe"
)

var (
	kernel32             = syscall.NewLazyDLL("kernel32.dll")
	procGlobalMemStatus  = kernel32.NewProc("GlobalMemoryStatusEx")
	procGetDiskFreeSpace = kernel32.NewProc("GetDiskFreeSpaceExW")
)

type memoryStatusEx struct {
	Length               uint32
	MemoryLoad           uint32
	TotalPhys            uint64
	AvailPhys            uint64
	TotalPageFile        uint64
	AvailPageFile        uint64
	TotalVirtual         uint64
	AvailVirtual         uint64
	AvailExtendedVirtual uint64
}

func memory() (total, avail uint64) {
	var m memoryStatusEx
	m.Length = uint32(unsafe.Sizeof(m))
	r, _, _ := procGlobalMemStatus.Call(uintptr(unsafe.Pointer(&m)))
	if r == 0 {
		return 0, 0
	}
	return m.TotalPhys, m.AvailPhys
}

func diskFree(path string) uint64 {
	free, _ := diskSpace(path)
	return free
}

// diskSpace returns the space available to this user and the drive's size.
func diskSpace(path string) (free, total uint64) {
	p, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return 0, 0
	}
	var freeAvail, size, totalFree uint64
	r, _, _ := procGetDiskFreeSpace.Call(uintptr(unsafe.Pointer(p)),
		uintptr(unsafe.Pointer(&freeAvail)), uintptr(unsafe.Pointer(&size)), uintptr(unsafe.Pointer(&totalFree)))
	if r == 0 {
		return 0, 0
	}
	return freeAvail, size
}

func cpuName() string {
	s, _ := regString(`HARDWARE\DESCRIPTION\System\CentralProcessor\0`, "ProcessorNameString")
	return s
}

const displayClass = `SYSTEM\CurrentControlSet\Control\Class\{4d36e968-e325-11ce-bfc1-08002be10318}`

// osGPUs reads display adapters from the registry. Unlike WMI's AdapterRAM,
// HardwareInformation.qwMemorySize is not capped at 4 GB.
func osGPUs(ramTotal uint64) []GPU {
	var root syscall.Handle
	if syscall.RegOpenKeyEx(syscall.HKEY_LOCAL_MACHINE, utf16(displayClass), 0, syscall.KEY_READ, &root) != nil {
		return nil
	}
	defer syscall.RegCloseKey(root)
	var gpus []GPU
	for i := uint32(0); i < 32; i++ {
		buf := make([]uint16, 256)
		n := uint32(len(buf))
		if err := syscall.RegEnumKeyEx(root, i, &buf[0], &n, nil, nil, nil, nil); err != nil {
			break
		}
		sub := syscall.UTF16ToString(buf[:n])
		if len(sub) != 4 { // 0000, 0001, ...
			continue
		}
		path := displayClass + `\` + sub
		name, _ := regString(path, "DriverDesc")
		if name == "" {
			continue
		}
		vram := regUint(path, "HardwareInformation.qwMemorySize")
		if vram == 0 {
			vram = regUint(path, "HardwareInformation.MemorySize")
		}
		g := GPU{Name: name, Vendor: vendorOf(name), VRAM: vram, Source: "registry"}
		if isIntegratedName(name) || (g.Vendor == "intel" && !strings.Contains(strings.ToLower(name), "arc")) {
			g.Shared = true
		}
		gpus = append(gpus, g)
	}
	return gpus
}

func utf16(s string) *uint16 {
	p, _ := syscall.UTF16PtrFromString(s)
	return p
}

func regQuery(path, value string) ([]byte, uint32, bool) {
	var h syscall.Handle
	if syscall.RegOpenKeyEx(syscall.HKEY_LOCAL_MACHINE, utf16(path), 0, syscall.KEY_READ, &h) != nil {
		return nil, 0, false
	}
	defer syscall.RegCloseKey(h)
	var typ, size uint32
	if syscall.RegQueryValueEx(h, utf16(value), nil, &typ, nil, &size) != nil || size == 0 {
		return nil, 0, false
	}
	buf := make([]byte, size)
	if syscall.RegQueryValueEx(h, utf16(value), nil, &typ, &buf[0], &size) != nil {
		return nil, 0, false
	}
	return buf[:size], typ, true
}

func regString(path, value string) (string, bool) {
	b, typ, ok := regQuery(path, value)
	if !ok || (typ != syscall.REG_SZ && typ != syscall.REG_EXPAND_SZ) || len(b) < 2 {
		return "", false
	}
	u := make([]uint16, len(b)/2)
	for i := range u {
		u[i] = binary.LittleEndian.Uint16(b[i*2:])
	}
	return strings.TrimSpace(syscall.UTF16ToString(u)), true
}

func regUint(path, value string) uint64 {
	b, typ, ok := regQuery(path, value)
	if !ok {
		return 0
	}
	switch {
	case typ == syscall.REG_QWORD && len(b) >= 8:
		return binary.LittleEndian.Uint64(b)
	case (typ == syscall.REG_DWORD || typ == syscall.REG_BINARY) && len(b) >= 4:
		return uint64(binary.LittleEndian.Uint32(b))
	}
	return 0
}
