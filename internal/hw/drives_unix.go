//go:build !windows

package hw

import (
	"bufio"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
)

// Drives lists the system disk, a separate home disk and mounted external
// volumes (Linux: /media, /run/media, /mnt; macOS: /Volumes).
func Drives() []Drive {
	var out []Drive
	seen := map[uint64]bool{}
	add := func(path, label string, removable bool) {
		var fs syscall.Statfs_t
		if syscall.Statfs(path, &fs) != nil {
			return
		}
		total := uint64(fs.Blocks) * uint64(fs.Bsize)
		if total == 0 {
			return
		}
		if fi, err := os.Stat(path); err == nil {
			if st, ok := fi.Sys().(*syscall.Stat_t); ok {
				dev := uint64(st.Dev)
				if seen[dev] {
					return // same disk as one already listed
				}
				seen[dev] = true
			}
		}
		out = append(out, Drive{Path: path, Label: label, Total: total, Free: uint64(fs.Bavail) * uint64(fs.Bsize), Removable: removable,
			ReadOnly: uint64(fs.Flags)&1 != 0, // ST_RDONLY on Linux, MNT_RDONLY on macOS
			FS:       statfsName(&fs)})
	}
	add("/", "", false)
	if h, err := os.UserHomeDir(); err == nil {
		add(h, filepath.Base(h), false)
	}
	switch runtime.GOOS {
	case "darwin":
		vols, _ := filepath.Glob("/Volumes/*")
		for _, v := range vols {
			if real, err := filepath.EvalSymlinks(v); err == nil && real == "/" {
				continue // "Macintosh HD" points back at the system disk
			}
			add(v, filepath.Base(v), true)
		}
	default:
		f, err := os.Open("/proc/mounts")
		if err != nil {
			return out
		}
		defer f.Close()
		sc := bufio.NewScanner(f)
		for sc.Scan() {
			fields := strings.Fields(sc.Text())
			if len(fields) < 2 || !strings.HasPrefix(fields[0], "/dev/") || strings.HasPrefix(fields[0], "/dev/loop") {
				continue
			}
			mp := unescapeMount(fields[1])
			for _, prefix := range []string{"/media/", "/run/media/", "/mnt/"} {
				if strings.HasPrefix(mp, prefix) {
					add(mp, filepath.Base(mp), true)
					break
				}
			}
		}
	}
	return out
}

// unescapeMount decodes the octal escapes /proc/mounts uses for spaces and tabs.
func unescapeMount(s string) string {
	return strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`).Replace(s)
}
