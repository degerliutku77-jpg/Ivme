//go:build !windows

package hw

import (
	"bufio"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"
)

func diskFree(path string) uint64 {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0
	}
	return uint64(st.Bavail) * uint64(st.Bsize)
}

func memory() (total, avail uint64) {
	if runtime.GOOS == "darwin" {
		total = sysctlUint("hw.memsize")
		// macOS keeps a lot of reclaimable memory in caches; assume 60% usable.
		return total, total * 6 / 10
	}
	f, err := os.Open("/proc/meminfo")
	if err != nil {
		return 0, 0
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) < 2 {
			continue
		}
		kb, _ := strconv.ParseUint(fields[1], 10, 64)
		switch fields[0] {
		case "MemTotal:":
			total = kb * 1024
		case "MemAvailable:":
			avail = kb * 1024
		}
	}
	return total, avail
}

func cpuName() string {
	if runtime.GOOS == "darwin" {
		return sysctlString("machdep.cpu.brand_string")
	}
	b, err := os.ReadFile("/proc/cpuinfo")
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(b), "\n") {
		if k, v, ok := strings.Cut(line, ":"); ok {
			k = strings.TrimSpace(k)
			if k == "model name" || k == "Model" || k == "Hardware" {
				return strings.TrimSpace(v)
			}
		}
	}
	return ""
}

func osGPUs(ramTotal uint64) []GPU {
	if runtime.GOOS == "darwin" {
		if runtime.GOARCH == "arm64" {
			name := sysctlString("machdep.cpu.brand_string")
			if name == "" {
				name = "Apple Silicon"
			}
			return []GPU{{Name: name, Vendor: "apple", VRAM: ramTotal, Shared: true, Source: "sysctl"}}
		}
		return nil
	}
	var gpus []GPU
	cards, _ := filepath.Glob("/sys/class/drm/card[0-9]*/device")
	for _, dev := range cards {
		if strings.Contains(filepath.Base(filepath.Dir(dev)), "-") {
			continue // connectors such as card0-HDMI-A-1
		}
		vendor := readTrim(filepath.Join(dev, "vendor"))
		switch vendor {
		case "0x1002": // AMD
			total := readUint(filepath.Join(dev, "mem_info_vram_total"))
			used := readUint(filepath.Join(dev, "mem_info_vram_used"))
			name := readTrim(filepath.Join(dev, "product_name"))
			if name == "" {
				name = "AMD Radeon GPU"
			}
			g := GPU{Name: name, Vendor: "amd", VRAM: total, Source: "sysfs"}
			if total > used {
				g.VRAMFree = total - used
			}
			if total <= 2*GiB {
				g.Shared = true // APUs report a small carve-out
			}
			gpus = append(gpus, g)
		case "0x8086": // Intel
			gpus = append(gpus, GPU{Name: "Intel Graphics", Vendor: "intel", Shared: true, Source: "sysfs"})
		}
	}
	return gpus
}

func readTrim(p string) string {
	b, err := os.ReadFile(p)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func readUint(p string) uint64 {
	v, _ := strconv.ParseUint(readTrim(p), 10, 64)
	return v
}

func sysctlString(name string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "sysctl", "-n", name).Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func sysctlUint(name string) uint64 {
	v, _ := strconv.ParseUint(sysctlString(name), 10, 64)
	return v
}
