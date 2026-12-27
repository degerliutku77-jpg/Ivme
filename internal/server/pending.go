package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"

	"ivme/internal/download"
	"ivme/internal/gguf"
	"ivme/internal/library"
)

// Model downloads survive a restart: each one is written to downloads.json
// and comes back paused the next time Ivme starts, even without internet.

// pullPlan is everything needed to recreate a model download.
type pullPlan struct {
	ModelID   string          `json:"modelId"`
	Name      string          `json:"name"`
	Repo      string          `json:"repo"`
	Quant     string          `json:"quant"`
	Source    string          `json:"source"`
	CatalogID string          `json:"catalogId,omitempty"`
	Files     []string        `json:"files"`
	MMProj    string          `json:"mmproj,omitempty"`
	Root      string          `json:"root,omitempty"` // models folder chosen by the user; "" = inside the data folder
	Tasks     []download.Task `json:"tasks"`          // Dest is a file name inside the model folder
}

func (a *App) plansPath() string { return filepath.Join(a.DataDir, "downloads.json") }

func (a *App) savePlansLocked() {
	if len(a.plans) == 0 {
		os.Remove(a.plansPath())
		return
	}
	list := make([]pullPlan, 0, len(a.plans))
	for _, p := range a.plans {
		list = append(list, p)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].ModelID < list[j].ModelID })
	b, _ := json.MarshalIndent(list, "", "  ")
	tmp := a.plansPath() + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		a.Log.Printf("save downloads: %v", err)
		return
	}
	if err := os.Rename(tmp, a.plansPath()); err != nil {
		a.Log.Printf("save downloads: %v", err)
	}
}

func (a *App) rememberPull(p pullPlan) {
	a.planMu.Lock()
	a.plans[p.ModelID] = p
	a.savePlansLocked()
	a.planMu.Unlock()
}

func (a *App) forgetPull(modelID string) {
	a.planMu.Lock()
	if _, ok := a.plans[modelID]; ok {
		delete(a.plans, modelID)
		a.savePlansLocked()
	}
	a.planMu.Unlock()
}

// restorePulls brings back the downloads that were unfinished when Ivme closed.
func (a *App) restorePulls() {
	b, err := os.ReadFile(a.plansPath())
	if err != nil {
		return
	}
	var list []pullPlan
	if err := json.Unmarshal(b, &list); err != nil {
		a.Log.Printf("downloads.json: %v", err)
		return
	}
	a.planMu.Lock()
	defer a.planMu.Unlock()
	for _, p := range list {
		if p.ModelID == "" || len(p.Tasks) == 0 || len(p.Files) == 0 {
			continue
		}
		if m, ok := a.Lib.Get(p.ModelID); ok && m.ID == p.ModelID && m.Complete() {
			continue // finished after all
		}
		a.plans[p.ModelID] = p
		a.DL.AddPaused(a.modelJob(p))
	}
	a.savePlansLocked()
}

// modelJob turns a plan into a download job that installs the model when done.
func (a *App) modelJob(p pullPlan) *download.Job {
	// Paths are rebuilt every time: a portable drive can get another letter.
	// A download keeps the folder it started in, even if the setting changes.
	root := a.Lib.DefaultRoot()
	if p.Root != "" {
		root = p.Root
	}
	dir := filepath.Join(root, library.DirName(p.ModelID))
	s := a.Cfg.Get()
	tasks := make([]download.Task, len(p.Tasks))
	for i, t := range p.Tasks {
		t.Dest = filepath.Join(dir, filepath.Base(t.Dest))
		if s.HFToken != "" && sameHost(s.HFEndpoint, t.URL) {
			t.Header = http.Header{"Authorization": {"Bearer " + s.HFToken}}
		}
		tasks[i] = t
	}
	return &download.Job{
		Title: p.Name + " · " + p.Quant,
		Kind:  "model",
		Meta:  map[string]string{"modelId": p.ModelID, "repo": p.Repo, "quant": p.Quant},
		Tasks: tasks,
		OnDone: func(j *download.Job) error {
			info, err := gguf.ReadFile(filepath.Join(dir, p.Files[0]))
			if err != nil {
				// Remove the files so that "resume" downloads them again
				// instead of failing on the same damaged copy.
				for _, f := range p.Files {
					os.Remove(filepath.Join(dir, f))
				}
				return fmt.Errorf("downloaded file is not a valid model: %w", err)
			}
			var size int64
			for _, t := range j.Tasks {
				size += t.Size
			}
			m := library.Model{ID: p.ModelID, Name: p.Name, Repo: p.Repo, Quant: p.Quant, Source: p.Source,
				CatalogID: p.CatalogID, Dir: dir, Files: p.Files, MMProj: p.MMProj, Size: size, Info: info}
			if err := a.Lib.Add(m); err != nil {
				return err
			}
			a.forgetPull(p.ModelID)
			a.Log.Printf("installed %s (%s)", p.ModelID, humanBytes(size))
			// The model is useless without the engine: if installing it
			// failed earlier (offline, GitHub busy), try again now.
			go a.ensureEngineQueued(context.Background())
			return nil
		},
		OnCancel: func(*download.Job) {
			if _, err := os.Stat(filepath.Join(dir, "model.json")); err != nil {
				os.RemoveAll(dir)
			}
			a.forgetPull(p.ModelID)
		},
	}
}
