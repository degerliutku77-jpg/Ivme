package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// assetName is the file of a release for this system, "" when there is none.
func assetName(goos, arch string) string {
	switch goos + "/" + arch {
	case "windows/amd64":
		return "Ivme.exe"
	case "windows/arm64":
		return "Ivme-arm64.exe"
	case "linux/amd64", "linux/arm64":
		return "ivme-linux-" + arch
	case "darwin/arm64":
		return "ivme-macos-arm64"
	}
	return ""
}

// handleUpdate replaces Ivme with the newer version and restarts it.
func (a *App) handleUpdate(w http.ResponseWriter, r *http.Request) {
	v, _ := a.newer.Load().(string)
	name := assetName(runtime.GOOS, runtime.GOARCH)
	if v == "" || name == "" {
		fail(w, 409, errors.New("there is no newer version to install"))
		return
	}
	if a.DL.Busy() {
		fail(w, 409, errors.New("wait for the downloads to finish, or pause them"))
		return
	}
	if !a.updating.CompareAndSwap(false, true) {
		fail(w, 409, errors.New("the update is already running"))
		return
	}
	defer a.updating.Store(false)
	exe, err := os.Executable()
	if err == nil {
		exe, err = filepath.EvalSymlinks(exe)
	}
	if err != nil {
		fail(w, 500, err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Minute)
	defer cancel()
	if err := replaceProgram(ctx, a.DL.Client(), a.home()+"/download/v"+v+"/", name, exe); err != nil {
		a.Log.Printf("update to %s: %v", v, err)
		fail(w, 500, err)
		return
	}
	a.Log.Printf("updated to %s", v)
	writeJSON(w, 200, map[string]string{"version": v})
	a.restart(exe)
}

// replaceProgram downloads name from base, checks it against the release's
// checksums and puts it in place of exe. Windows does not overwrite a
// running program, but lets it be renamed.
func replaceProgram(ctx context.Context, c *http.Client, base, name, exe string) error {
	get := func(f string) (*http.Response, error) {
		req, err := http.NewRequestWithContext(ctx, "GET", base+f, nil)
		if err != nil {
			return nil, err
		}
		resp, err := c.Do(req)
		if err == nil && resp.StatusCode != 200 {
			resp.Body.Close()
			err = fmt.Errorf("%s: %s", f, resp.Status)
		}
		return resp, err
	}
	resp, err := get("SHA256SUMS.txt")
	if err != nil {
		return err
	}
	sums, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	resp.Body.Close()
	if err != nil {
		return err
	}
	want := ""
	for _, l := range strings.Split(string(sums), "\n") {
		if f := strings.Fields(l); len(f) == 2 && strings.TrimPrefix(f[1], "*") == name {
			want = strings.ToLower(f[0])
		}
	}
	if want == "" {
		return errors.New("the release has no checksum for " + name)
	}
	if resp, err = get(name); err != nil {
		return err
	}
	defer resp.Body.Close()
	fresh, old := exe+".new", exe+".old"
	out, err := os.OpenFile(fresh, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
	if err != nil {
		return err
	}
	defer os.Remove(fresh)
	sum := sha256.New()
	_, err = io.Copy(io.MultiWriter(out, sum), io.LimitReader(resp.Body, 500<<20))
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if got := hex.EncodeToString(sum.Sum(nil)); got != want {
		return errors.New("the download is damaged, try again")
	}
	os.Remove(old)
	if err := os.Rename(exe, old); err != nil {
		return err
	}
	if err := os.Rename(fresh, exe); err != nil {
		os.Rename(old, exe)
		return err
	}
	return nil
}

// RemoveOld deletes the version an update replaced.
func RemoveOld() {
	if exe, err := os.Executable(); err == nil {
		if real, err := filepath.EvalSymlinks(exe); err == nil {
			exe = real
		}
		os.Remove(exe + ".old")
	}
}
