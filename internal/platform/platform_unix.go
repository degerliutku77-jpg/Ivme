//go:build !windows

package platform

import (
	"os"
	"os/exec"
	"runtime"
	"syscall"
)

const isWindows = false

// ShowError is a no-op outside Windows: errors go to the terminal.
func ShowError(title, msg string) {}

// HideWindow is a no-op outside Windows.
func HideWindow(cmd *exec.Cmd) {}

// PrepareChild puts the child in its own process group so a terminal
// Ctrl+C does not hit it twice; Linux additionally kills it with us.
func PrepareChild(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setpgid = true
	setParentDeathSignal(cmd.SysProcAttr)
}

func detach(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setpgid = true
	cmd.Stdout, cmd.Stderr = nil, nil
}

// TieToParent is handled by PrepareChild on Unix.
func TieToParent(p *os.Process) {}

// AttachConsole is only needed for the Windows GUI build.
func AttachConsole() bool { return true }

func appBrowsers() []string {
	if runtime.GOOS == "darwin" {
		return []string{
			"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome",
			"/Applications/Microsoft Edge.app/Contents/MacOS/Microsoft Edge",
			"/Applications/Brave Browser.app/Contents/MacOS/Brave Browser",
			"/Applications/Chromium.app/Contents/MacOS/Chromium",
		}
	}
	return []string{"/usr/bin/google-chrome", "/usr/bin/google-chrome-stable", "/usr/bin/chromium", "/usr/bin/chromium-browser", "/usr/bin/microsoft-edge", "/usr/bin/brave-browser", "/snap/bin/chromium"}
}

func openDefault(url string) error {
	name := "xdg-open"
	if runtime.GOOS == "darwin" {
		name = "open"
	}
	cmd := exec.Command(name, url)
	detach(cmd)
	return cmd.Start()
}

// OpenPath shows a folder in the file manager.
func OpenPath(path string) error { return openDefault(path) }
