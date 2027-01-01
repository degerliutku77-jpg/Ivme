package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"ivme/internal/config"
	"ivme/internal/hw"
)

// handleHome copies Ivme itself and everything it keeps (chats, pictures,
// memory, settings, engines) to another drive and goes on from there. On that
// drive Ivme runs on any computer with the same system. Nothing is deleted
// at the old place; models are left to "move models".
func (a *App) handleHome(w http.ResponseWriter, r *http.Request) {
	var req struct{ Path string }
	if err := decode(r, &req); err != nil {
		fail(w, 400, err)
		return
	}
	dir, err := a.homeFolder(req.Path)
	if err != nil {
		fail(w, 400, err)
		return
	}
	if a.DL.Busy() {
		fail(w, 409, errors.New("wait for the downloads to finish, or pause them"))
		return
	}
	exe, err := os.Executable()
	if err != nil {
		fail(w, 500, err)
		return
	}
	a.Run.Stop()
	to, err := moveHome(a.DataDir, exe, dir, a.Lib.Root())
	if err != nil {
		fail(w, 500, err)
		return
	}
	a.Log.Printf("Ivme now lives in %s", dir)
	writeJSON(w, 200, map[string]string{"path": dir})
	a.moved.Store(true)
	a.restart(to)
}

// homeFolder is the folder Ivme gets at p: a folder of its own on a drive.
func (a *App) homeFolder(p string) (string, error) {
	if !filepath.IsAbs(p) {
		return "", errors.New("enter a full path, such as D:\\Ivme or /media/me/Disk")
	}
	p = filepath.Clean(p)
	if fi, err := os.Stat(p); err != nil || !fi.IsDir() {
		return "", fmt.Errorf("not found: %s (is the drive connected?)", p)
	}
	for _, d := range hw.Drives() {
		if dp := filepath.Clean(d.Path); dp == p || runtime.GOOS == "windows" && strings.EqualFold(dp, p) {
			if d.ReadOnly {
				return "", fmt.Errorf("%s is read-only", d.Path)
			}
			p = filepath.Join(p, "Ivme")
			break
		}
	}
	if err := os.MkdirAll(p, 0o755); err != nil {
		return "", err
	}
	if !writable(p) {
		return "", fmt.Errorf("cannot write to %s", p)
	}
	if filepath.Join(p, "ivme-data") == a.DataDir {
		return "", errors.New("Ivme already keeps everything there")
	}
	return p, nil
}

// notCopied stays behind: models have their own way to move, the rest is
// made anew.
func notCopied(name string) bool {
	return name == "models" || name == "logs" || name == config.MovedFile || strings.HasSuffix(name, ".tmp")
}

// moveHome copies program and data to dir and returns the program there.
func moveHome(data, exe, dir, models string) (string, error) {
	to := filepath.Join(dir, "ivme-data")
	if _, err := os.Stat(filepath.Join(to, "config.json")); err == nil {
		return "", fmt.Errorf("there already is an Ivme in %s: open that one, or choose another folder", dir)
	}
	need := int64(0)
	top := func(p string) string {
		rel, _ := filepath.Rel(data, p)
		return strings.Split(filepath.ToSlash(rel), "/")[0]
	}
	walk := func(each func(path string, d fs.DirEntry) error) error {
		return filepath.WalkDir(data, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if p != data && notCopied(top(p)) {
				if d.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			return each(p, d)
		})
	}
	if err := walk(func(p string, d fs.DirEntry) error {
		if fi, err := d.Info(); err == nil && fi.Mode().IsRegular() {
			need += fi.Size()
		}
		return nil
	}); err != nil {
		return "", err
	}
	if free := hw.Detect(dir).DiskFree; free > 0 && uint64(need)+200<<20 > free {
		return "", fmt.Errorf("not enough space in %s: %d MB needed", dir, need>>20+200)
	}
	if err := walk(func(p string, d fs.DirEntry) error {
		rel, _ := filepath.Rel(data, p)
		dst := filepath.Join(to, rel)
		if rel == "config.json" {
			return nil // last, below: with it the copy counts as complete
		}
		if d.IsDir() {
			return os.MkdirAll(dst, 0o755)
		}
		if !d.Type().IsRegular() {
			real, err := os.Stat(p) // a link inside an engine: copy what it names
			if err != nil || !real.Mode().IsRegular() {
				return nil
			}
		}
		return copyFile(p, dst)
	}); err != nil {
		return "", err
	}
	name := filepath.Base(exe)
	prog := filepath.Join(dir, name)
	if prog != exe {
		if err := copyFile(exe, prog); err != nil {
			return "", err
		}
	}
	// The folders people look for are there from the start.
	for _, d := range []string{"models", "chats", "images"} {
		if err := os.MkdirAll(filepath.Join(to, d), 0o755); err != nil {
			return "", err
		}
	}
	b, err := os.ReadFile(filepath.Join(data, "config.json"))
	if err != nil {
		return "", err
	}
	var s config.Settings
	if err := json.Unmarshal(b, &s); err != nil {
		return "", err
	}
	// New models go to the new place; the ones there are stay listed.
	s.ModelsDir, s.Home = "", ""
	if !contains(s.PastModelsDirs, models) && models != "" {
		s.PastModelsDirs = append(s.PastModelsDirs, models)
	}
	if b, err = json.MarshalIndent(s, "", "  "); err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(to, "config.json"), b, 0o600); err != nil {
		return "", err
	}
	// Opening the old Ivme leads here too while the drive is connected.
	return prog, os.WriteFile(filepath.Join(data, config.MovedFile), []byte(to), 0o600)
}

func copyFile(from, to string) error {
	in, err := os.Open(from)
	if err != nil {
		return err
	}
	defer in.Close()
	fi, err := in.Stat()
	if err != nil {
		return err
	}
	out, err := os.OpenFile(to, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, fi.Mode().Perm())
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

// restart quits and has main start the program at exe in its place.
func (a *App) restart(exe string) {
	a.next.Store(exe)
	a.quitSoon()
}

// Next is the program to start after this one ends, "" for none.
func (a *App) Next() string { s, _ := a.next.Load().(string); return s }

// Moved says that the data folder is another one from the next start on.
func (a *App) Moved() bool { return a.moved.Load() }
