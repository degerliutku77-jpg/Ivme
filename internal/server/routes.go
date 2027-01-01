package server

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httputil"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"ivme/internal/catalog"
	"ivme/internal/config"
	"ivme/internal/download"
	"ivme/internal/engine"
	"ivme/internal/hf"
	"ivme/internal/hw"
	"ivme/internal/library"
	"ivme/internal/platform"
	"ivme/internal/runner"
	"ivme/internal/tiers"
)

func (a *App) routes(mux *http.ServeMux) {
	mux.HandleFunc("GET /ivme/ping", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]string{"app": "ivme", "version": a.Version})
	})
	mux.HandleFunc("GET /ivme/state", func(w http.ResponseWriter, r *http.Request) {
		a.lastSeen.Store(time.Now().UnixNano())
		writeJSON(w, 200, a.State())
	})
	mux.HandleFunc("GET /ivme/events", a.handleEvents)
	mux.HandleFunc("GET /ivme/catalog", a.handleCatalog)
	mux.HandleFunc("GET /ivme/hf", a.handleHF)
	mux.HandleFunc("GET /ivme/explore", a.handleExplore)
	mux.HandleFunc("GET /ivme/avatar/{owner}", a.handleAvatar)
	mux.HandleFunc("GET /ivme/usage", a.handleUsage)
	mux.HandleFunc("DELETE /ivme/usage", a.handleUsage)
	mux.HandleFunc("GET /ivme/found", a.handleFound)
	mux.HandleFunc("POST /ivme/found", a.handleFoundAdd)
	mux.HandleFunc("GET /ivme/agents", a.handleAgents)
	mux.HandleFunc("POST /ivme/agents", a.handleAgentConnect)
	mux.HandleFunc("POST /ivme/pull", a.handlePull)
	mux.HandleFunc("POST /ivme/download", a.handleDownload)
	mux.HandleFunc("POST /ivme/model/start", a.handleStart)
	mux.HandleFunc("POST /ivme/model/load", a.handleLoad)
	mux.HandleFunc("POST /ivme/model/stop", func(w http.ResponseWriter, r *http.Request) {
		a.Run.Halt()
		writeJSON(w, 200, map[string]bool{"ok": true})
	})
	mux.HandleFunc("POST /ivme/model/bench", a.handleBench)
	mux.HandleFunc("POST /ivme/model/remove", a.handleRemove)
	mux.HandleFunc("POST /ivme/model/settings", a.handleModelSettings)
	mux.HandleFunc("POST /ivme/model/add-file", a.handleAddFile)
	mux.HandleFunc("GET /ivme/ollama", func(w http.ResponseWriter, r *http.Request) {
		roots, found := a.ScanOllama()
		writeJSON(w, 200, map[string]any{"roots": roots, "models": found})
	})
	mux.HandleFunc("POST /ivme/ollama/import", a.handleOllamaImport)
	mux.HandleFunc("POST /ivme/engine/install", a.handleEngineInstall)
	mux.HandleFunc("POST /ivme/profile/refresh", func(w http.ResponseWriter, r *http.Request) {
		a.Eng.ResetDevices()
		a.Run.ResetGPU()
		writeJSON(w, 200, a.Profile(true))
	})
	mux.HandleFunc("POST /ivme/settings", a.handleSettings)
	mux.HandleFunc("GET /ivme/drives", a.handleDrives)
	mux.HandleFunc("POST /ivme/storage", a.handleStorage)
	mux.HandleFunc("POST /ivme/home", a.handleHome)
	mux.HandleFunc("POST /ivme/update", a.handleUpdate)
	mux.HandleFunc("GET /ivme/memory", a.handleMemory)
	mux.HandleFunc("PUT /ivme/memory", a.handleMemorySave)
	mux.HandleFunc("POST /ivme/autostart", a.handleAutostart)
	mux.HandleFunc("POST /ivme/models/move", a.handleMoveModels)
	mux.HandleFunc("GET /ivme/cloud", a.handleCloud)
	mux.HandleFunc("POST /ivme/cloud", a.handleCloudSave)
	mux.HandleFunc("GET /ivme/cloud/models", a.handleCloudModels)
	mux.HandleFunc("POST /ivme/cloud/chat", a.handleCloudChat)
	mux.HandleFunc("GET /ivme/images", a.handleImages)
	mux.HandleFunc("POST /ivme/images", a.handleImageMake)
	mux.HandleFunc("GET /ivme/image-models", a.handleImageModels)
	mux.HandleFunc("GET /ivme/image-local", a.handleLocalImages)
	mux.HandleFunc("POST /ivme/image-local", a.handleLocalImagesChange)
	mux.HandleFunc("GET /ivme/image-progress", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, a.Img.Progress())
	})
	mux.HandleFunc("GET /ivme/image-preview", a.handleImagePreview)
	mux.HandleFunc("POST /ivme/search", a.handleSearch)
	mux.HandleFunc("GET /ivme/images/{id}", a.handleImageFile)
	mux.HandleFunc("DELETE /ivme/images/{id}", a.handleImageDelete)
	mux.HandleFunc("GET /ivme/chats", a.handleChats)
	mux.HandleFunc("GET /ivme/find", a.handleChatFind)
	mux.HandleFunc("GET /ivme/chats/{id}", a.handleChatGet)
	mux.HandleFunc("PUT /ivme/chats/{id}", a.handleChatPut)
	mux.HandleFunc("DELETE /ivme/chats/{id}", a.handleChatDelete)
	mux.HandleFunc("POST /ivme/open", a.handleOpen)
	mux.HandleFunc("GET /ivme/logs", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{"engine": a.Run.Logs(400), "app": tailFile(filepath.Join(a.DataDir, "logs", "ivme.log"), 200)})
	})
	mux.HandleFunc("POST /ivme/quit", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]bool{"ok": true})
		go func() { time.Sleep(300 * time.Millisecond); a.Quit() }()
	})

	mux.HandleFunc("GET /v1/models", a.handleModels)
	mux.HandleFunc("/v1/", a.handleProxy)

	mux.Handle("/", a.static())
}

// static serves the embedded UI.
func (a *App) static() http.Handler {
	files := http.FileServer(http.FS(a.UI))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" && r.Method != "HEAD" {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if r.URL.Path == "/" || r.URL.Path == "/index.html" {
			b, err := fs.ReadFile(a.UI, "index.html")
			if err != nil {
				http.Error(w, "UI missing", 500)
				return
			}
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("X-Frame-Options", "DENY")
			w.Write(b)
			return
		}
		w.Header().Set("Cache-Control", "no-cache")
		files.ServeHTTP(w, r)
	})
}

// ModelView is a library entry as the UI sees it.
type ModelView struct {
	library.Model
	Path            string `json:"path"`
	Missing         bool   `json:"missing"`
	Owned           bool   `json:"owned"`
	CanSkipThinking bool   `json:"canSkipThinking"`
	// Split is where the weights go: graphics card, RAM and SSD.
	Split tiers.Split `json:"split"`
}

// EngineView describes the inference engine.
type EngineView struct {
	Installed bool     `json:"installed"`
	Tag       string   `json:"tag,omitempty"`
	Backend   string   `json:"backend,omitempty"`
	Backends  []string `json:"backends"`
	Dir       string   `json:"dir"`
	Error     string   `json:"error,omitempty"` // why it could not be installed
	// Renewing is the model that waits for a newer engine.
	Renewing string `json:"renewing,omitempty"`
}

// SettingsView hides the token.
type SettingsView struct {
	config.Settings
	HFToken    string `json:"hfToken"`
	HFTokenSet bool   `json:"hfTokenSet"`
}

// StateView is everything the UI needs, refreshed once a second.
type StateView struct {
	Version   string              `json:"version"`
	Newer     string              `json:"newer,omitempty"` // newer version of Ivme
	CanUpdate bool                `json:"canUpdate"`
	LowMemory bool                `json:"lowMemory"`
	Autostart bool                `json:"autostart"`
	OS        string              `json:"os"`
	DataDir   string              `json:"dataDir"`
	Portable  bool                `json:"portable"`
	Headless  bool                `json:"headless"`
	Settings  SettingsView        `json:"settings"`
	Profile   hw.Profile          `json:"profile"`
	Engine    EngineView          `json:"engine"`
	Runner    runner.Status       `json:"runner"`
	Downloads []download.Snapshot `json:"downloads"`
	Library   []ModelView         `json:"library"`
	APIBase   string              `json:"apiBase"`
	LAN       []string            `json:"lan,omitempty"`
	Used      int64               `json:"used"`
	Storage   StorageView         `json:"storage"`
	Cloud     []CloudModelView    `json:"cloud"` // cloud models picked for the chat
}

// State builds the UI state.
func (a *App) State() StateView {
	s := a.Cfg.Get()
	st := StateView{
		Version: a.Version, OS: runtime.GOOS, DataDir: a.DataDir, Portable: a.Portable, Headless: a.Headless,
		Settings:  SettingsView{Settings: s, HFTokenSet: s.HFToken != ""},
		Profile:   a.Profile(false),
		Runner:    a.Run.Status(),
		Downloads: a.DL.List(),
		Library:   []ModelView{},
		APIBase:   fmt.Sprintf("http://127.0.0.1:%d/v1", s.Port),
		Storage:   a.storageView(),
		Cloud:     a.cloudModels(),
	}
	st.Settings.Settings.HFToken = ""
	st.Newer, _ = a.newer.Load().(string)
	st.CanUpdate = assetName(runtime.GOOS, runtime.GOARCH) != ""
	st.LowMemory, st.Autostart = a.lowMem.Load(), a.autostart()
	st.Settings.Settings.Cloud = nil // keys stay on the server
	in, ok := a.Eng.Current()
	st.Engine = EngineView{Installed: ok, Tag: in.Tag, Backend: in.Backend, Backends: engine.Backends(runtime.GOOS, runtime.GOARCH), Dir: a.Eng.Dir()}
	if !ok {
		st.Engine.Error = a.engineError()
	}
	st.Engine.Renewing, _ = a.renewing.Load().(string)
	opts := runner.Options{ContextSize: s.ContextSize, SaveMemory: s.SaveMemory, Machine: a.machine()}
	for _, m := range a.Lib.List() {
		m = a.weigh(m, false)
		mv := ModelView{Model: m, Path: m.Main(), Missing: len(m.Missing()) > 0, Owned: m.Owned(), CanSkipThinking: a.canSkipThinking(m), Split: runner.Tiers(m, opts)}
		if m.Owned() {
			st.Used += m.Size
		}
		st.Library = append(st.Library, mv)
	}
	if s.AllowNetwork {
		st.LAN = LANAddresses()
	}
	return st
}

func (a *App) handleEvents(w http.ResponseWriter, r *http.Request) {
	fl, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", 500)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Accel-Buffering", "no")
	a.clients.Add(1)
	defer func() {
		a.clients.Add(-1)
		a.lastSeen.Store(time.Now().UnixNano())
	}()
	t := time.NewTicker(100 * time.Millisecond)
	defer t.Stop()
	var last []byte
	for {
		cur, state := a.Run.Current()
		b, _ := json.Marshal(a.State())
		if !bytes.Equal(b, last) {
			fmt.Fprintf(w, "event: state\ndata: %s\n\n", b)
			last = b
		} else {
			fmt.Fprint(w, ": ping\n\n")
		}
		fl.Flush()
		// Once a second, and right away when a model starts or is ready.
		for i := 0; i < 10; i++ {
			select {
			case <-r.Context().Done():
				return
			case <-a.quit:
				return
			case <-t.C:
			}
			if m, st := a.Run.Current(); m.ID != cur.ID || st != state {
				break
			}
		}
	}
}

func (a *App) handleCatalog(w http.ResponseWriter, r *http.Request) {
	c := a.Catalog()
	p := a.Profile(r.URL.Query().Get("refresh") == "1")
	rated := catalog.Rate(c, p, a.fitOptions())
	installed := map[string][]string{}
	for _, m := range a.Lib.List() {
		if m.CatalogID != "" {
			installed[m.CatalogID] = append(installed[m.CatalogID], m.ID)
		}
	}
	writeJSON(w, 200, map[string]any{
		"updated":     c.Updated,
		"models":      rated,
		"recommended": catalog.Recommend(rated, 3),
		"installed":   installed,
	})
}

func (a *App) handleHF(w http.ResponseWriter, r *http.Request) {
	repo, _, err := hf.NormalizeRepo(r.URL.Query().Get("repo"))
	if err != nil {
		fail(w, 400, err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	v, err := a.DescribeRepo(ctx, repo)
	if err != nil {
		code := 502
		if errors.Is(err, hf.ErrNotFound) {
			code = 404
		} else if errors.Is(err, hf.ErrGated) {
			code = 401
		}
		fail(w, code, err)
		return
	}
	writeJSON(w, 200, v)
}

func (a *App) handlePull(w http.ResponseWriter, r *http.Request) {
	var req PullRequest
	if err := decode(r, &req); err != nil {
		fail(w, 400, err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
	defer cancel()
	job, id, err := a.Pull(ctx, req)
	if err != nil {
		fail(w, 400, err)
		return
	}
	writeJSON(w, 200, map[string]string{"jobId": job, "modelId": id})
}

func (a *App) handleDownload(w http.ResponseWriter, r *http.Request) {
	var req struct{ ID, Action string }
	if err := decode(r, &req); err != nil {
		fail(w, 400, err)
		return
	}
	ok := true
	switch req.Action {
	case "pause":
		ok = a.DL.Pause(req.ID)
	case "resume":
		ok = a.DL.Resume(req.ID)
	case "cancel":
		ok = a.DL.Cancel(req.ID)
	case "dismiss":
		a.DL.Dismiss(req.ID)
	default:
		fail(w, 400, errors.New("unknown action"))
		return
	}
	writeJSON(w, 200, map[string]bool{"ok": ok})
}

func (a *App) model(w http.ResponseWriter, r *http.Request) (library.Model, bool) {
	var req struct{ ID string }
	if err := decode(r, &req); err != nil {
		fail(w, 400, err)
		return library.Model{}, false
	}
	m, ok := a.Lib.Get(req.ID)
	if !ok {
		fail(w, 404, fmt.Errorf("model %q is not installed", req.ID))
	}
	return m, ok
}

// handleStart loads a model. With ?auto=open or ?auto=type the page only gets
// the model ready ahead of time, which must never take away one that is loading
// or in use; "open" also leaves a loaded model alone.
func (a *App) handleStart(w http.ResponseWriter, r *http.Request) {
	m, ok := a.model(w, r)
	if !ok {
		return
	}
	if _, ok := a.Eng.Current(); !ok {
		a.ensureEngineQueued(r.Context())
		fail(w, 409, errors.New("the engine is still being installed"))
		return
	}
	if auto := r.URL.Query().Get("auto"); auto != "" {
		cur, st := a.Run.Current()
		if a.Run.Busy(m.ID) || a.Img.Progress().Busy || auto == "open" && st == runner.Ready && cur.ID != m.ID {
			writeJSON(w, 200, map[string]any{"modelId": m.ID, "skipped": true})
			return
		}
	}
	go func() {
		err := a.withEngine(context.Background(), m.ID, func() bool {
			// Not when the user turned to another model meanwhile.
			cur, _ := a.Run.Current()
			return cur.ID == m.ID
		}, func() error { return a.Run.Switch(a.prepare(m)) })
		if err != nil && !errors.Is(err, runner.ErrReplaced) {
			a.Log.Printf("start %s: %v", m.ID, err)
		}
	}()
	writeJSON(w, 202, map[string]string{"modelId": m.ID})
}

// handleLoad loads a model and answers when it is ready.
func (a *App) handleLoad(w http.ResponseWriter, r *http.Request) {
	m, ok := a.model(w, r)
	if !ok {
		return
	}
	if !a.waitEngine(r.Context()) {
		fail(w, 503, errors.New("the inference engine is not installed yet"))
		return
	}
	defer a.Run.Hold(m.ID)()
	if err := a.ensure(r.Context(), m); err != nil {
		fail(w, 500, err)
		return
	}
	writeJSON(w, 200, map[string]string{"modelId": m.ID})
}

func (a *App) handleBench(w http.ResponseWriter, r *http.Request) {
	m, ok := a.model(w, r)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 25*time.Minute)
	defer cancel()
	defer a.Run.Hold(m.ID)()
	if err := a.ensure(ctx, m); err != nil {
		fail(w, 500, err)
		return
	}
	res, err := a.Run.Bench(ctx)
	if err != nil {
		fail(w, 500, err)
		return
	}
	st := a.Run.Status()
	m, err = a.Lib.Update(m.ID, func(x *library.Model) {
		x.Bench = &library.Bench{Generate: res.Generate, Prompt: res.Prompt, At: time.Now(), Config: st.Profile}
	})
	if err != nil {
		fail(w, 500, err)
		return
	}
	writeJSON(w, 200, map[string]any{"result": res, "model": m})
}

func (a *App) handleRemove(w http.ResponseWriter, r *http.Request) {
	m, ok := a.model(w, r)
	if !ok {
		return
	}
	if cur, st := a.Run.Current(); cur.ID == m.ID && st != runner.Stopped {
		a.Run.Stop()
	}
	if err := a.Lib.Remove(m.ID); err != nil {
		fail(w, 500, err)
		return
	}
	writeJSON(w, 200, map[string]bool{"ok": true})
}

func (a *App) handleModelSettings(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID       string              `json:"id"`
		Settings library.RunSettings `json:"settings"`
	}
	if err := decode(r, &req); err != nil {
		fail(w, 400, err)
		return
	}
	m, err := a.Lib.Update(req.ID, func(x *library.Model) { x.Settings = req.Settings })
	if err != nil {
		fail(w, 404, err)
		return
	}
	cur, st := a.Run.Current()
	writeJSON(w, 200, map[string]any{"model": m, "restart": cur.ID == m.ID && st == runner.Ready})
}

func (a *App) handleAddFile(w http.ResponseWriter, r *http.Request) {
	var req struct{ Path string }
	if err := decode(r, &req); err != nil {
		fail(w, 400, err)
		return
	}
	ids, err := a.ImportLocal(req.Path)
	if err != nil {
		fail(w, 400, err)
		return
	}
	writeJSON(w, 200, map[string]any{"ids": ids})
}

func (a *App) handleOllamaImport(w http.ResponseWriter, r *http.Request) {
	var req struct {
		IDs []string `json:"ids"`
	}
	if err := decode(r, &req); err != nil {
		fail(w, 400, err)
		return
	}
	n, err := a.ImportOllama(req.IDs)
	if err != nil {
		fail(w, 500, err)
		return
	}
	writeJSON(w, 200, map[string]int{"imported": n})
}

func (a *App) handleEngineInstall(w http.ResponseWriter, r *http.Request) {
	var req struct{ Backend string }
	decode(r, &req)
	if req.Backend == "" {
		req.Backend = a.Cfg.Get().EngineBackend
	}
	if req.Backend != "auto" {
		a.Cfg.Update(func(s *config.Settings) { s.EngineBackend = req.Backend })
	}
	id, err := a.InstallEngine(r.Context(), req.Backend)
	if errors.Is(err, errEngineCurrent) {
		fail(w, 409, err)
		return
	}
	if err != nil {
		fail(w, 502, err)
		return
	}
	writeJSON(w, 200, map[string]string{"jobId": id})
}

func (a *App) handleSettings(w http.ResponseWriter, r *http.Request) {
	var patch map[string]json.RawMessage
	if err := decode(r, &patch); err != nil {
		fail(w, 400, err)
		return
	}
	var firstErr error
	s, err := a.Cfg.Update(func(s *config.Settings) {
		set := func(key string, dst any) {
			if raw, ok := patch[key]; ok {
				if err := json.Unmarshal(raw, dst); err != nil && firstErr == nil {
					firstErr = fmt.Errorf("%s: %w", key, err)
				}
			}
		}
		set("language", &s.Language)
		set("theme", &s.Theme)
		set("port", &s.Port)
		set("allowNetwork", &s.AllowNetwork)
		set("apiKey", &s.APIKey)
		set("contextSize", &s.ContextSize)
		set("idleMinutes", &s.IdleMinutes)
		set("saveMemory", &s.SaveMemory)
		set("keepRunning", &s.KeepRunning)
		set("hfEndpoint", &s.HFEndpoint)
		set("hfToken", &s.HFToken)
		set("catalogUrl", &s.CatalogURL)
		set("engineBackend", &s.EngineBackend)
		set("extraModelDirs", &s.ExtraModelDirs)
		set("translateTo", &s.TranslateTo)
		set("translateModel", &s.TranslateModel)
	})
	if firstErr != nil {
		fail(w, 400, firstErr)
		return
	}
	if err != nil {
		fail(w, 500, err)
		return
	}
	s.HFToken = ""
	s.Cloud = nil
	writeJSON(w, 200, s)
}

// autostart says whether Ivme opens with the computer; asked once.
func (a *App) autostart() bool {
	a.autoOnce.Do(func() { a.auto.Store(platform.Autostart()) })
	return a.auto.Load()
}

func (a *App) handleAutostart(w http.ResponseWriter, r *http.Request) {
	var req struct{ On bool }
	if err := decode(r, &req); err != nil {
		fail(w, 400, err)
		return
	}
	a.autostart()
	if err := platform.SetAutostart(req.On); err != nil {
		fail(w, 500, err)
		return
	}
	a.auto.Store(req.On)
	if req.On { // it waits without a window then
		if _, err := a.Cfg.Update(func(s *config.Settings) { s.KeepRunning = true }); err != nil {
			fail(w, 500, err)
			return
		}
	}
	w.WriteHeader(204)
}

func (a *App) handleOpen(w http.ResponseWriter, r *http.Request) {
	var req struct{ What string }
	decode(r, &req)
	p := a.DataDir
	switch req.What {
	case "models":
		p = a.Lib.Root()
	case "images":
		p = a.imagesDir()
		os.MkdirAll(p, 0o755)
	case "logs":
		p = filepath.Join(a.DataDir, "logs")
	case "engine":
		p = a.Eng.Dir()
	}
	if err := platform.OpenPath(p); err != nil {
		fail(w, 500, err)
		return
	}
	writeJSON(w, 200, map[string]string{"path": p})
}

func (a *App) handleModels(w http.ResponseWriter, r *http.Request) {
	type entry struct {
		ID      string `json:"id"`
		Object  string `json:"object"`
		Created int64  `json:"created"`
		OwnedBy string `json:"owned_by"`
	}
	data := []entry{}
	for _, m := range a.Lib.List() {
		data = append(data, entry{ID: m.ID, Object: "model", Created: m.Added.Unix(), OwnedBy: "ivme"})
	}
	writeJSON(w, 200, map[string]any{"object": "list", "data": data})
}

// resolve picks the model for an API request.
func (a *App) resolve(name string) (library.Model, error) {
	if name != "" {
		if m, ok := a.Lib.Get(name); ok {
			return m, nil
		}
	}
	// Agents often send their own default model name (gpt-..., claude-...):
	// serve the loaded model, or the one most likely wanted when none is.
	lower := strings.ToLower(name)
	alias := name == "" || strings.Contains(lower, "gpt") || strings.Contains(lower, "claude")
	if cur, st := a.Run.Current(); alias && (st == runner.Ready || st == runner.Loading) {
		return cur, nil
	}
	all := a.Lib.List()
	if alias && len(all) > 0 {
		best := all[0]
		for _, m := range all {
			if m.Bench != nil && (best.Bench == nil || m.Bench.At.After(best.Bench.At)) {
				best = m
			}
		}
		return best, nil
	}
	if len(all) == 0 {
		return library.Model{}, errors.New("no models installed yet, open Ivme and download one")
	}
	return library.Model{}, fmt.Errorf("model %q is not installed (see GET /v1/models)", name)
}

// ensure loads a model for a request, with a newer engine if it needs one.
func (a *App) ensure(ctx context.Context, m library.Model) error {
	return a.withEngine(ctx, m.ID, func() bool { return true }, func() error { return a.Run.Ensure(ctx, a.prepare(m)) })
}

// waitEngine reports whether the engine is there, after its download if one
// is under way: a model can be ready before the engine is.
func (a *App) waitEngine(ctx context.Context) bool {
	for {
		if _, ok := a.Eng.Current(); ok {
			return true
		}
		busy := false
		for _, s := range a.DL.List() {
			busy = busy || s.Kind == "engine" && (s.State == download.Queued || s.State == download.Running)
		}
		if !busy {
			_, ok := a.Eng.Current() // it may have finished in between
			return ok
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(200 * time.Millisecond):
		}
	}
}

func (a *App) handleProxy(w http.ResponseWriter, r *http.Request) {
	a.lastAPI.Store(time.Now().UnixNano())
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 256<<20))
	if err != nil {
		apiError(w, 413, "request too large")
		return
	}
	var peek struct {
		Model string `json:"model"`
	}
	json.Unmarshal(body, &peek)
	m, err := a.resolve(peek.Model)
	if err != nil {
		apiError(w, 404, err.Error())
		return
	}
	if !a.waitEngine(r.Context()) {
		apiError(w, 503, "the inference engine is not installed yet, open Ivme to finish setup")
		return
	}
	unhold := a.Run.Hold(m.ID)
	defer unhold()
	for i := 0; ; i++ {
		if err := a.ensure(r.Context(), m); err != nil {
			apiError(w, 503, "could not load "+m.ID+": "+err.Error())
			return
		}
		a.Run.Acquire()
		if cur, st := a.Run.Current(); cur.ID == m.ID && st == runner.Ready {
			break
		}
		a.Run.Release()
		if i == 3 {
			apiError(w, 503, "the model was replaced by another request, try again")
			return
		}
	}
	unhold()
	defer a.Run.Release()
	target, ok := a.Run.Target()
	if !ok {
		apiError(w, 503, "model stopped")
		return
	}
	start := time.Now()
	proxy := &httputil.ReverseProxy{
		ModifyResponse: func(resp *http.Response) error {
			if resp.StatusCode == 200 && r.Method == "POST" {
				resp.Body = &meter{ReadCloser: resp.Body, start: start, stream: strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream"), done: func(u Use) {
					if err := a.usage.add(time.Now(), m.ID, u); err != nil {
						a.Log.Printf("usage: %v", err)
					}
				}}
			}
			return nil
		},
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(target)
			pr.Out.Host = target.Host
			pr.Out.Header.Del("Authorization")
			pr.Out.Header.Del("X-Api-Key")
		},
		FlushInterval: -1,
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			if !errors.Is(err, context.Canceled) {
				apiError(w, 502, "engine error: "+err.Error())
			}
		},
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	r.ContentLength = int64(len(body))
	proxy.ServeHTTP(w, r)
}

func tailFile(p string, n int) []string {
	f, err := os.Open(p)
	if err != nil {
		return nil
	}
	defer f.Close()
	if st, err := f.Stat(); err == nil && st.Size() > 512<<10 {
		f.Seek(st.Size()-512<<10, io.SeekStart)
	}
	var lines []string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		lines = append(lines, sc.Text())
		if len(lines) > n*2 {
			lines = lines[len(lines)-n:]
		}
	}
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return lines
}
