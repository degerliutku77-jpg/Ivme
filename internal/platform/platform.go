// Package platform holds the small OS-specific pieces: hidden child
// processes, tying child processes to our lifetime and opening the app window.
package platform

import (
	"os"
	"os/exec"
	"path/filepath"
)

// ExeName appends .exe on Windows.
func ExeName(name string) string {
	if isWindows {
		return name + ".exe"
	}
	return name
}

// Launch starts a program that goes on when this one ends.
func Launch(exe string, args ...string) error {
	cmd := exec.Command(exe, args...)
	cmd.Dir = filepath.Dir(exe)
	detach(cmd)
	return cmd.Start()
}

// OpenApp shows url in a chromeless browser window when possible and
// falls back to the default browser.
func OpenApp(url string) error {
	for _, b := range appBrowsers() {
		if _, err := os.Stat(b); err != nil {
			if p, err2 := exec.LookPath(filepath.Base(b)); err2 == nil {
				b = p
			} else {
				continue
			}
		}
		cmd := exec.Command(b, "--app="+url, "--window-size=1280,860", "--no-first-run", "--no-default-browser-check")
		detach(cmd)
		if err := cmd.Start(); err == nil {
			go cmd.Wait()
			return nil
		}
	}
	return openDefault(url)
}
