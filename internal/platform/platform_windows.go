//go:build windows

package platform

import (
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"syscall"
	"unsafe"
)

const isWindows = true

const (
	createNoWindow      = 0x08000000
	createNewProcessGrp = 0x00000200
	detachedProcess     = 0x00000008
	processSetQuota     = 0x0100
	processTerminate    = 0x0001
	jobObjectExtLimit   = 9
	jobKillOnClose      = 0x2000
	attachParentProcess = ^uint32(0)
)

var (
	kernel32               = syscall.NewLazyDLL("kernel32.dll")
	procCreateJobObject    = kernel32.NewProc("CreateJobObjectW")
	procSetInformationJob  = kernel32.NewProc("SetInformationJobObject")
	procAssignProcessToJob = kernel32.NewProc("AssignProcessToJobObject")
	procOpenProcess        = kernel32.NewProc("OpenProcess")
	procAttachConsole      = kernel32.NewProc("AttachConsole")
	shell32                = syscall.NewLazyDLL("shell32.dll")
	procShellExecute       = shell32.NewProc("ShellExecuteW")
	user32                 = syscall.NewLazyDLL("user32.dll")
	procMessageBox         = user32.NewProc("MessageBoxW")
)

// ShowError shows a message box: the GUI build has no console to print to.
func ShowError(title, msg string) {
	t, _ := syscall.UTF16PtrFromString(title)
	m, _ := syscall.UTF16PtrFromString(msg)
	const mbIconError, mbSetForeground = 0x10, 0x10000
	procMessageBox.Call(0, uintptr(unsafe.Pointer(m)), uintptr(unsafe.Pointer(t)), mbIconError|mbSetForeground)
}

// HideWindow keeps console programs from flashing a window.
func HideWindow(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.HideWindow = true
	cmd.SysProcAttr.CreationFlags |= createNoWindow
}

// PrepareChild configures a long-running child (the inference server).
func PrepareChild(cmd *exec.Cmd) { HideWindow(cmd) }

func detach(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.CreationFlags |= createNewProcessGrp | detachedProcess
}

type basicLimit struct {
	PerProcessUserTimeLimit int64
	PerJobUserTimeLimit     int64
	LimitFlags              uint32
	MinimumWorkingSetSize   uintptr
	MaximumWorkingSetSize   uintptr
	ActiveProcessLimit      uint32
	Affinity                uintptr
	PriorityClass           uint32
	SchedulingClass         uint32
}

type ioCounters struct {
	ReadOperationCount, WriteOperationCount, OtherOperationCount uint64
	ReadTransferCount, WriteTransferCount, OtherTransferCount    uint64
}

type extendedLimit struct {
	Basic                 basicLimit
	IO                    ioCounters
	ProcessMemoryLimit    uintptr
	JobMemoryLimit        uintptr
	PeakProcessMemoryUsed uintptr
	PeakJobMemoryUsed     uintptr
}

var (
	jobOnce   sync.Once
	jobHandle uintptr
)

// TieToParent makes Windows kill the child when Ivme exits, even on a crash.
func TieToParent(p *os.Process) {
	jobOnce.Do(func() {
		h, _, _ := procCreateJobObject.Call(0, 0)
		if h == 0 {
			return
		}
		var info extendedLimit
		info.Basic.LimitFlags = jobKillOnClose
		r, _, _ := procSetInformationJob.Call(h, jobObjectExtLimit, uintptr(unsafe.Pointer(&info)), unsafe.Sizeof(info))
		if r == 0 {
			syscall.CloseHandle(syscall.Handle(h))
			return
		}
		jobHandle = h
	})
	if jobHandle == 0 || p == nil {
		return
	}
	ph, _, _ := procOpenProcess.Call(processSetQuota|processTerminate, 0, uintptr(p.Pid))
	if ph == 0 {
		return
	}
	procAssignProcessToJob.Call(jobHandle, ph)
	syscall.CloseHandle(syscall.Handle(ph))
}

// AttachConsole lets the GUI build print to the terminal it was started from.
func AttachConsole() bool {
	r, _, _ := procAttachConsole.Call(uintptr(attachParentProcess))
	if r == 0 {
		return false
	}
	name, _ := syscall.UTF16PtrFromString("CONOUT$")
	h, err := syscall.CreateFile(name, syscall.GENERIC_READ|syscall.GENERIC_WRITE,
		syscall.FILE_SHARE_READ|syscall.FILE_SHARE_WRITE, nil, syscall.OPEN_EXISTING, 0, 0)
	if err != nil {
		return false
	}
	f := os.NewFile(uintptr(h), "CONOUT$")
	os.Stdout = f
	os.Stderr = f
	return true
}

func appBrowsers() []string {
	var out []string
	for _, env := range []string{"ProgramFiles(x86)", "ProgramFiles", "LOCALAPPDATA"} {
		base := os.Getenv(env)
		if base == "" {
			continue
		}
		out = append(out,
			filepath.Join(base, `Microsoft\Edge\Application\msedge.exe`),
			filepath.Join(base, `Google\Chrome\Application\chrome.exe`),
			filepath.Join(base, `BraveSoftware\Brave-Browser\Application\brave.exe`),
		)
	}
	return out
}

func openDefault(url string) error {
	verb, _ := syscall.UTF16PtrFromString("open")
	target, _ := syscall.UTF16PtrFromString(url)
	r, _, _ := procShellExecute.Call(0, uintptr(unsafe.Pointer(verb)), uintptr(unsafe.Pointer(target)), 0, 0, 1)
	if r > 32 {
		return nil
	}
	cmd := exec.Command("rundll32", "url.dll,FileProtocolHandler", url)
	HideWindow(cmd)
	return cmd.Start()
}

// OpenPath shows a folder in Explorer.
func OpenPath(path string) error {
	cmd := exec.Command("explorer", path)
	return cmd.Start()
}
