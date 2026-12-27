package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"ivme/internal/download"
	"ivme/internal/engine"
	"ivme/internal/hw"
	"ivme/internal/localimg"
	"ivme/internal/runner"
)

// Pictures made on this computer. The models live in "image-models" inside
// the models folder, so they follow the drive the user chose.

const localProvider = "local"

const imageModelsDir = "image-models"

// imageDirs are the folders picture models can be in, the current one first.
func (a *App) imageDirs() []string {
	roots := append([]string{a.Lib.Root(), a.Lib.DefaultRoot()}, a.Cfg.Get().PastModelsDirs...)
	out := make([]string, 0, len(roots))
	for _, r := range roots {
		out = append(out, filepath.Join(r, imageModelsDir))
	}
	return out
}

func (a *App) handleLocalImages(w http.ResponseWriter, r *http.Request) {
	type view struct {
		ID          string `json:"id"`
		Name        string `json:"name"`
		Size        int64  `json:"size"`
		Fit         string `json:"fit"`
		Installed   bool   `json:"installed"`
		Recommended bool   `json:"recommended"`
	}
	p := a.Profile(false)
	best := localimg.Recommend(p)
	models := []view{}
	for _, m := range localimg.Models {
		_, ok := m.Locate(a.imageDirs())
		models = append(models, view{m.ID, m.Name, m.Size, m.Fit(p), ok, m.ID == best})
	}
	cur, ok := a.Img.Current()
	writeJSON(w, 200, map[string]any{
		"supported": localimg.Supported(runtime.GOOS, runtime.GOARCH),
		"engine":    map[string]any{"installed": ok, "tag": cur.Tag, "backend": cur.Backend},
		"models":    models,
	})
}

func (a *App) handleLocalImagesChange(w http.ResponseWriter, r *http.Request) {
	var req struct{ ID, Action string }
	if err := decode(r, &req); err != nil {
		fail(w, 400, err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
	defer cancel()
	var err error
	m, known := localimg.ByID(req.ID)
	switch {
	case req.Action == "engine":
		err = a.installImageEngine(ctx, true)
	case !known:
		err = fmt.Errorf("unknown picture model %q", req.ID)
	case req.Action == "install":
		err = a.installImageModel(ctx, m)
	case req.Action == "remove":
		if a.Img.Progress().Busy {
			err = localimg.ErrBusy
			break
		}
		for _, d := range a.imageDirs() {
			if _, ok := m.Locate([]string{d}); ok && err == nil {
				err = m.Remove(d)
			}
		}
	default:
		err = errors.New("unknown action")
	}
	if err != nil {
		fail(w, 400, err)
		return
	}
	writeJSON(w, 200, map[string]bool{"ok": true})
}

// pending continues an unfinished job of this kind instead of starting a
// second one that would write to the same files.
func (a *App) pending(kind, key, value string) bool {
	for _, s := range a.DL.List() {
		if s.Kind != kind || s.Meta[key] != value {
			continue
		}
		switch s.State {
		case download.Queued, download.Running:
			return true
		case download.Paused, download.Failed:
			a.DL.Resume(s.ID)
			return true
		}
	}
	return false
}

// installImageEngine queues stable-diffusion.cpp. update asks for the newest
// one even when there already is one.
func (a *App) installImageEngine(ctx context.Context, update bool) error {
	cur, have := a.Img.Current()
	if have && !update {
		return nil
	}
	backend := engine.ResolveBackend(a.Cfg.Get().EngineBackend, runtime.GOOS, runtime.GOARCH)
	for _, s := range a.DL.List() {
		if s.Kind == "image-engine" && a.pending("image-engine", "tag", s.Meta["tag"]) {
			return nil
		}
	}
	rel, assets, err := localimg.Find(ctx, a.DL.Client(), a.ImageAPI, a.ImageReleases, backend)
	if err != nil {
		return err
	}
	if have && cur.Tag == rel.Tag {
		return nil
	}
	a.DL.Add(a.Img.InstallJob(rel, assets))
	return nil
}

func (a *App) installImageModel(ctx context.Context, m localimg.Model) error {
	if err := a.installImageEngine(ctx, false); err != nil {
		return err
	}
	if _, ok := m.Locate(a.imageDirs()); ok || a.pending("image-model", "imageModel", m.ID) {
		return nil
	}
	if !a.Lib.RootAvailable() {
		return fmt.Errorf("the models folder %s cannot be reached; connect that drive or choose another place in Settings", a.Lib.Root())
	}
	client := a.hfClient()
	files, err := m.Resolve(ctx, client)
	if err != nil {
		return err
	}
	root := a.Lib.Root()
	dir := filepath.Join(root, imageModelsDir)
	fat := hw.IsFAT(hw.FileSystem(root))
	job := &download.Job{Title: m.Name, Kind: "image-model", Meta: map[string]string{"imageModel": m.ID}}
	job.OnCancel = func(*download.Job) {
		// Finished parts of a canceled model would only waste space, unless
		// another download is counting on them.
		for _, s := range a.DL.List() {
			if s.Kind == "image-model" && s.Meta["imageModel"] != m.ID && s.State != download.Done && s.State != download.Canceled {
				return
			}
		}
		m.Remove(dir)
	}
	for _, f := range files {
		if fat && f.Size > hw.MaxFATFile {
			return fmt.Errorf("%s has a %.1f GB file, but the drive at %s is formatted as FAT32, which cannot store files over 4 GB; choose another drive in Settings or reformat this one as exFAT or NTFS", m.Name, float64(f.Size)/1e9, root)
		}
		dest := filepath.Join(dir, f.Local)
		if st, err := os.Stat(dest); err == nil && st.Size() == f.Size {
			continue // shared with another picture model
		}
		t := download.Task{URL: client.ResolveURL(f.Repo, f.Path), Dest: dest, Size: f.Size, SHA256: f.SHA256}
		if tok := a.Cfg.Get().HFToken; tok != "" {
			t.Header = http.Header{"Authorization": {"Bearer " + tok}}
		}
		job.Tasks = append(job.Tasks, t)
	}
	a.DL.Add(job)
	return nil
}

// drawHere makes a picture on this computer. It returns an HTTP status with
// the error.
func (a *App) drawHere(ctx context.Context, id, prompt, aspect string) ([]byte, int, error) {
	m, ok := localimg.ByID(id)
	if !ok {
		return nil, 400, fmt.Errorf("unknown picture model %q", id)
	}
	dir, ok := m.Locate(a.imageDirs())
	if !ok {
		return nil, 400, fmt.Errorf("%s is not installed", m.Name)
	}
	if _, ok := a.Img.Current(); !ok {
		return nil, 400, errors.New("the picture engine is not installed yet")
	}
	// A chat model and a picture model rarely fit in memory together. The
	// chat loads its model again when it is needed.
	switch st := a.Run.Status(); {
	case st.Active > 0:
		return nil, 409, errors.New("a chat model is answering right now; try again when it is done")
	case st.State == runner.Ready || st.State == runner.Loading:
		a.Run.Stop()
		a.forgetProfile()
	}
	p := a.Profile(false)
	b, err := a.Img.Make(ctx, localimg.Request{
		Model: m, Dir: dir, Prompt: prompt, Aspect: aspect,
		Small: p.GPUMemory() < 6*hw.GiB, Log: filepath.Join(a.DataDir, "logs", "images.log"),
	})
	switch {
	case errors.Is(err, localimg.ErrBusy):
		return nil, 409, err
	case err != nil:
		if ctx.Err() == nil { // not just stopped by the user
			a.Log.Printf("picture: %v", err)
		}
		return nil, 500, err
	}
	return b, 200, nil
}

func (a *App) handleImagePreview(w http.ResponseWriter, r *http.Request) {
	b := a.Img.Preview()
	if b == nil {
		fail(w, 404, errors.New("no preview yet"))
		return
	}
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Cross-Origin-Resource-Policy", "same-origin")
	w.Write(b)
}
