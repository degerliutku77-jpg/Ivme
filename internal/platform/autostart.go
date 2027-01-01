package platform

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
)

// Ivme opens with the computer through what each system has for it, always
// for this user only and without a window.

const runKey = `HKCU\Software\Microsoft\Windows\CurrentVersion\Run`

// Autostart reports whether Ivme opens with the computer.
func Autostart() bool {
	if runtime.GOOS == "windows" {
		cmd := exec.Command("reg", "query", runKey, "/v", "Ivme")
		HideWindow(cmd)
		return cmd.Run() == nil
	}
	p, err := autostartFile()
	if err != nil {
		return false
	}
	_, err = os.Stat(p)
	return err == nil
}

// SetAutostart turns it on or off.
func SetAutostart(on bool) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	if runtime.GOOS == "windows" {
		args := []string{"add", runKey, "/v", "Ivme", "/t", "REG_SZ", "/d", `"` + exe + `" --no-window`, "/f"}
		if !on {
			if !Autostart() {
				return nil
			}
			args = []string{"delete", runKey, "/v", "Ivme", "/f"}
		}
		cmd := exec.Command("reg", args...)
		HideWindow(cmd)
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("%w: %s", err, out)
		}
		return nil
	}
	p, err := autostartFile()
	if err != nil {
		return err
	}
	if !on {
		if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	text := fmt.Sprintf("[Desktop Entry]\nType=Application\nName=Ivme\nExec=%q --no-window\n", exe)
	if runtime.GOOS == "darwin" {
		text = fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<plist version="1.0"><dict><key>Label</key><string>ivme</string><key>ProgramArguments</key><array><string>%s</string><string>--no-window</string></array><key>RunAtLoad</key><true/></dict></plist>
`, exe)
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	return os.WriteFile(p, []byte(text), 0o644)
}

func autostartFile() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	if runtime.GOOS == "darwin" {
		return filepath.Join(home, "Library", "LaunchAgents", "ivme.plist"), nil
	}
	return filepath.Join(home, ".config", "autostart", "ivme.desktop"), nil
}
