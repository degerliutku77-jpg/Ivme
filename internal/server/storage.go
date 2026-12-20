package server

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"ivme/internal/config"
	"ivme/internal/hw"
)

// StorageView tells the UI where new models go.
type StorageView struct {
	Path      string `json:"path"`
	Default   bool   `json:"default"`   // inside the data folder
	Available bool   `json:"available"` // false when its drive is not connected
	FS        string `json:"fs,omitempty"`
	// Models downloaded to another folder earlier, which can be moved here.
	Elsewhere     int   `json:"elsewhere"`
	ElsewhereSize int64 `json:"elsewhereSize"`
}

func (a *App) storageView() StorageView {
	root := a.Lib.Root()
	v := StorageView{Path: root, Default: root == a.Lib.DefaultRoot(), Available: a.Lib.RootAvailable()}
	if v.Available {
		v.FS = hw.FileSystem(root)
		v.Elsewhere, v.ElsewhereSize = a.elsewhere()
	}
	return v
}

// DriveView is a drive plus what choosing it would mean.
type DriveView struct {
	hw.Drive
	Current bool   `json:"current"` // new models go to this drive now
	Target  string `json:"target"`  // the models folder Ivme would use on it
}

func (a *App) handleDrives(w http.ResponseWriter, r *http.Request) {
	drives := hw.Drives()
	cur, _ := hw.DriveOf(drives, a.Lib.Root())
	out := []DriveView{}
	for _, d := range drives {
		out = append(out, DriveView{Drive: d, Current: d.Path == cur.Path, Target: a.targetFor(drives, d)})
	}
	writeJSON(w, 200, map[string]any{"drives": out, "storage": a.storageView()})
}

// targetFor picks the models folder on drive d: the usual one when the
// data folder is on d, otherwise an Ivme folder in the home folder (system
// disk) or at the top of the drive (any other disk).
func (a *App) targetFor(drives []hw.Drive, d hw.Drive) string {
	if dd, ok := hw.DriveOf(drives, a.DataDir); ok && dd.Path == d.Path {
		return a.Lib.DefaultRoot()
	}
	if home, err := os.UserHomeDir(); err == nil {
		if hd, ok := hw.DriveOf(drives, home); ok && hd.Path == d.Path {
			return filepath.Join(home, "Ivme", "models")
		}
	}
	return filepath.Join(d.Path, "Ivme", "models")
}

// handleStorage changes where new models are downloaded. The path can be a
// drive from /ivme/drives or any folder; "" goes back to the data folder.
// Models already downloaded stay where they are and remain in the library.
func (a *App) handleStorage(w http.ResponseWriter, r *http.Request) {
	var req struct{ Path string }
	if err := decode(r, &req); err != nil {
		fail(w, 400, err)
		return
	}
	target, err := a.resolveStorage(strings.Trim(strings.TrimSpace(req.Path), `"`))
	if err != nil {
		fail(w, 400, err)
		return
	}
	if err := os.MkdirAll(target, 0o755); err != nil {
		fail(w, 400, fmt.Errorf("cannot create %s: %w", target, err))
		return
	}
	if !writable(target) {
		fail(w, 400, fmt.Errorf("cannot write to %s; the drive may be read-only", target))
		return
	}
	prev := a.Lib.Root()
	def := a.Lib.DefaultRoot()
	_, err = a.Cfg.Update(func(s *config.Settings) {
		s.ModelsDir = ""
		if target != def {
			s.ModelsDir = target
		}
		if prev != def && prev != target && !contains(s.PastModelsDirs, prev) {
			s.PastModelsDirs = append(s.PastModelsDirs, prev) // its models stay listed
		}
	})
	if err != nil {
		fail(w, 500, err)
		return
	}
	a.Lib.UseRoot(target)
	a.forgetProfile() // free space is now measured on the new drive
	a.Log.Printf("models folder: %s", target)
	writeJSON(w, 200, a.storageView())
}

func (a *App) resolveStorage(p string) (string, error) {
	if p == "" {
		return a.Lib.DefaultRoot(), nil
	}
	if !filepath.IsAbs(p) {
		return "", errors.New("enter a full path, such as D:\\Models or /media/me/Disk")
	}
	p = filepath.Clean(p)
	fi, err := os.Stat(p)
	if err != nil || !fi.IsDir() {
		return "", fmt.Errorf("not found: %s (is the drive connected?)", p)
	}
	drives := hw.Drives()
	for _, d := range drives {
		if dp := filepath.Clean(d.Path); dp == p || (runtime.GOOS == "windows" && strings.EqualFold(dp, p)) {
			if d.ReadOnly {
				return "", fmt.Errorf("%s is read-only", d.Path)
			}
			return a.targetFor(drives, d), nil // a whole drive: use an Ivme folder on it
		}
	}
	return p, nil // a folder the user picked: use it as is
}

func writable(dir string) bool {
	f, err := os.CreateTemp(dir, ".ivme-write-test-*")
	if err != nil {
		return false
	}
	name := f.Name()
	f.Close()
	os.Remove(name)
	return true
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}
