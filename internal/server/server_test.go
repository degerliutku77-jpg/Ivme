package server

import (
	"archive/tar"
	"archive/zip"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"ivme/internal/config"
	"ivme/internal/download"
	"ivme/internal/gguf"
	"ivme/internal/library"
	"ivme/web"
)

// fakeUpstream serves a GitHub release with the fake engine and a Hugging
// Face repository with a tiny model.
func fakeUpstream(t *testing.T) *httptest.Server {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "fakellama")
	if out, err := exec.Command("go", "build", "-o", bin, "ivme/tools/fakellama").CombinedOutput(); err != nil {
		t.Fatalf("build fake engine: %v\n%s", err, out)
	}
	exe, _ := os.ReadFile(bin)
	var zbuf bytes.Buffer
	zw := zip.NewWriter(&zbuf)
	name := "llama-server"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	w, _ := zw.CreateHeader(&zip.FileHeader{Name: "build/bin/" + name, Method: zip.Store})
	w.Write(exe)
	zw.Close()
	asset := zbuf.Bytes()
	var tbuf bytes.Buffer
	gz := gzip.NewWriter(&tbuf)
	tw := tar.NewWriter(gz)
	tw.WriteHeader(&tar.Header{Name: "build/bin/" + name, Mode: 0o755, Size: int64(len(exe)), Typeflag: tar.TypeReg})
	tw.Write(exe)
	tw.Close()
	gz.Close()
	tarAsset := tbuf.Bytes()

	model := (&gguf.Builder{}).Str("general.architecture", "llama").U32("llama.block_count", 16).Bytes()
	model = append(model, make([]byte, 64<<10)...)
	sum := sha256.Sum256(model)

	var srv *httptest.Server
	mux := http.NewServeMux()
	mux.HandleFunc("/gh/releases", func(w http.ResponseWriter, r *http.Request) {
		osName := map[string]string{"linux": "ubuntu-vulkan", "windows": "win-vulkan", "darwin": "macos"}[runtime.GOOS]
		arch := map[string]string{"amd64": "x64", "arm64": "arm64"}[runtime.GOARCH]
		json.NewEncoder(w).Encode([]map[string]any{{
			"tag_name": "b1", "published_at": time.Now().Format(time.RFC3339),
			"assets": []map[string]any{{"name": "llama-b1-bin-" + osName + "-" + arch + ".zip", "browser_download_url": srv.URL + "/gh/asset.zip", "size": len(asset)}},
		}})
	})
	// The API refusing (rate limit) and the web pages that still work.
	mux.HandleFunc("/gh/limited", func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"message":"API rate limit exceeded"}`, http.StatusForbidden)
	})
	mux.HandleFunc("/newer/latest", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/newer/tag/v0.6.0", http.StatusFound)
	})
	mux.HandleFunc("/web/latest", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/web/tag/b7", http.StatusFound)
	})
	mux.HandleFunc("/web/download/b7/", func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "vulkan") || strings.Contains(r.URL.Path, "cudart") {
			http.NotFound(w, r) // only the CPU build exists here
			return
		}
		body := asset
		if strings.HasSuffix(r.URL.Path, ".tar.gz") {
			body = tarAsset
		}
		http.ServeContent(w, r, "a", time.Time{}, bytes.NewReader(body))
	})
	mux.HandleFunc("/gh/asset.zip", func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "asset.zip", time.Time{}, bytes.NewReader(asset))
	})
	mux.HandleFunc("/api/models/test/Tiny-GGUF/tree/main", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode([]map[string]any{
			{"type": "file", "path": "README.md", "size": 5},
			{"type": "file", "path": "Tiny-Q4_K_M.gguf", "size": 135, "lfs": map[string]any{"oid": hex.EncodeToString(sum[:]), "size": len(model)}},
		})
	})
	mux.HandleFunc("/test/Tiny-GGUF/resolve/main/Tiny-Q4_K_M.gguf", func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "m.gguf", time.Time{}, bytes.NewReader(model))
	})
	srv = httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

type client struct {
	t    *testing.T
	base string
}

func (c client) do(method, path string, body any, header map[string]string) (*http.Response, []byte) {
	c.t.Helper()
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, c.base+path, rd)
	req.Header.Set("Content-Type", "application/json")
	if method != "GET" {
		req.Header.Set("X-Ivme", "1")
	}
	for k, v := range header {
		if k == "Host" {
			req.Host = v
			continue
		}
		if v == "" {
			req.Header.Del(k)
		} else {
			req.Header.Set(k, v)
		}
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		c.t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	return resp, b
}

func TestEndToEnd(t *testing.T) {
	up := fakeUpstream(t)
	data := t.TempDir()
	cfg, err := config.Open(data)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Update(func(s *config.Settings) { s.HFEndpoint = up.URL })
	app, err := New("test", data, true, cfg, web.Files(), log.New(io.Discard, "", 0))
	if err != nil {
		t.Fatal(err)
	}
	app.GitHubAPI = up.URL + "/gh/releases"
	app.Headless = true
	srv := httptest.NewServer(app.Handler())
	defer srv.Close()
	defer app.Run.Stop()
	c := client{t, srv.URL}

	// UI loads and the guard works.
	if resp, b := c.do("GET", "/", nil, nil); resp.StatusCode != 200 || !strings.Contains(string(b), "app.js") {
		t.Fatalf("index: %d", resp.StatusCode)
	}
	if resp, _ := c.do("POST", "/ivme/model/stop", map[string]any{}, map[string]string{"X-Ivme": ""}); resp.StatusCode != 403 {
		t.Fatalf("missing X-Ivme header: %d", resp.StatusCode)
	}
	if resp, _ := c.do("GET", "/ivme/state", nil, map[string]string{"Host": "evil.example:80"}); resp.StatusCode != 403 {
		t.Fatalf("foreign host: %d", resp.StatusCode)
	}

	// Describe the repository.
	resp, b := c.do("GET", "/ivme/hf?repo=test/Tiny-GGUF", nil, nil)
	if resp.StatusCode != 200 || !strings.Contains(string(b), `"Q4_K_M"`) {
		t.Fatalf("hf: %d %s", resp.StatusCode, b)
	}

	// Pull: this also installs the engine from the fake GitHub release.
	resp, b = c.do("POST", "/ivme/pull", map[string]any{"repo": "test/Tiny-GGUF", "quant": "Q4_K_M"}, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("pull: %d %s", resp.StatusCode, b)
	}
	deadline := time.Now().Add(30 * time.Second)
	for app.DL.Busy() && time.Now().Before(deadline) {
		time.Sleep(100 * time.Millisecond)
	}
	for _, s := range app.DL.List() {
		if s.State != download.Done {
			t.Fatalf("job %s ended %s: %s", s.Title, s.State, s.Error)
		}
	}
	st := app.State()
	if !st.Engine.Installed || len(st.Library) != 1 || st.Library[0].ID != "tiny:q4_k_m" {
		t.Fatalf("state after pull: engine=%v library=%+v", st.Engine, st.Library)
	}
	if len(st.Profile.GPUs) == 0 || st.Profile.GPUs[0].Name != "Fake GPU" {
		t.Fatalf("engine devices not applied: %+v", st.Profile.GPUs)
	}

	// The OpenAI compatible API loads the model on demand and streams.
	resp, b = c.do("GET", "/v1/models", nil, nil)
	if !strings.Contains(string(b), "tiny:q4_k_m") {
		t.Fatalf("models: %s", b)
	}
	req, _ := http.NewRequest("POST", srv.URL+"/v1/chat/completions", strings.NewReader(`{"model":"tiny","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Content-Type", "application/json")
	sresp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var text strings.Builder
	sc := bufio.NewScanner(sresp.Body)
	for sc.Scan() {
		line := sc.Text()
		if !strings.HasPrefix(line, "data: ") || line == "data: [DONE]" {
			continue
		}
		var chunk struct {
			Choices []struct {
				Delta struct{ Content string } `json:"delta"`
			} `json:"choices"`
		}
		json.Unmarshal([]byte(line[6:]), &chunk)
		if len(chunk.Choices) > 0 {
			text.WriteString(chunk.Choices[0].Delta.Content)
		}
	}
	sresp.Body.Close()
	if !strings.HasPrefix(text.String(), "Merhaba!") {
		t.Fatalf("stream text: %q", text.String())
	}

	// Speed test is stored with the model.
	resp, b = c.do("POST", "/ivme/model/bench", map[string]string{"id": "tiny:q4_k_m"}, nil)
	if resp.StatusCode != 200 || !strings.Contains(string(b), `"generate":42.5`) {
		t.Fatalf("bench: %d %s", resp.StatusCode, b)
	}

	// Asking for the engine that is already installed downloads nothing and
	// leaves the running model alone.
	if st := app.Run.Status(); st.State != "ready" {
		t.Fatalf("model should still be loaded: %s", st.State)
	}
	resp, b = c.do("POST", "/ivme/engine/install", map[string]string{}, nil)
	if resp.StatusCode != 409 {
		t.Fatalf("reinstall of the same engine: %d %s", resp.StatusCode, b)
	}
	if st := app.Run.Status(); st.State != "ready" || app.DL.Busy() {
		t.Fatalf("reinstall stopped the model or queued a download: %s", st.State)
	}
	for _, s := range app.DL.List() {
		if s.State == download.Done && s.Ended.IsZero() {
			t.Fatalf("finished job %s has no end time", s.Title)
		}
	}

	// Unknown models get an OpenAI style error.
	resp, b = c.do("POST", "/v1/chat/completions", map[string]any{"model": "nope", "messages": []any{}}, nil)
	if resp.StatusCode != 404 || !strings.Contains(string(b), "not installed") {
		t.Fatalf("unknown model: %d %s", resp.StatusCode, b)
	}

	// An installed model is not downloaded twice, unless its file is gone.
	pull := map[string]any{"repo": "test/Tiny-GGUF", "quant": "Q4_K_M"}
	if resp, b = c.do("POST", "/ivme/pull", pull, nil); resp.StatusCode == 200 || !strings.Contains(string(b), "already installed") {
		t.Fatalf("second pull: %d %s", resp.StatusCode, b)
	}
	app.Run.Stop()
	m, _ := app.Lib.Get("tiny:q4_k_m")
	if err := os.Remove(m.Main()); err != nil {
		t.Fatal(err)
	}
	if resp, b = c.do("POST", "/ivme/pull", pull, nil); resp.StatusCode != 200 {
		t.Fatalf("pull of a model without its file: %d %s", resp.StatusCode, b)
	}
	for end := time.Now().Add(20 * time.Second); app.DL.Busy() && time.Now().Before(end); {
		time.Sleep(50 * time.Millisecond)
	}
	if m, _ = app.Lib.Get("tiny:q4_k_m"); !m.Complete() {
		t.Fatalf("file not restored: %v", m.Missing())
	}

	// Removing deletes the downloaded files.
	dir := app.Lib.ModelDir("tiny:q4_k_m")
	resp, _ = c.do("POST", "/ivme/model/remove", map[string]string{"id": "tiny:q4_k_m"}, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("remove: %d", resp.StatusCode)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatal("model folder still exists")
	}
}

func TestSettingsPatchKeepsToken(t *testing.T) {
	data := t.TempDir()
	cfg, _ := config.Open(data)
	app, _ := New("test", data, true, cfg, web.Files(), log.New(io.Discard, "", 0))
	srv := httptest.NewServer(app.Handler())
	defer srv.Close()
	c := client{t, srv.URL}
	c.do("POST", "/ivme/settings", map[string]any{"hfToken": "hf_secret", "contextSize": 16384}, nil)
	_, b := c.do("POST", "/ivme/settings", map[string]any{"theme": "dark"}, nil)
	if strings.Contains(string(b), "hf_secret") {
		t.Fatal("token leaked in response")
	}
	s := cfg.Get()
	if s.HFToken != "hf_secret" || s.ContextSize != 16384 || s.Theme != "dark" {
		t.Fatalf("settings: %+v", s)
	}
	_, b = c.do("GET", "/ivme/state", nil, nil)
	if strings.Contains(string(b), "hf_secret") || !strings.Contains(string(b), `"hfTokenSet":true`) {
		t.Fatal("state exposes token or misses the flag")
	}
}

func TestDownloadSurvivesRestart(t *testing.T) {
	model := (&gguf.Builder{}).Str("general.architecture", "llama").U32("llama.block_count", 8).Bytes()
	model = append(model, make([]byte, 256<<10)...)
	sum := sha256.Sum256(model)
	gate := make(chan struct{})
	mux := http.NewServeMux()
	mux.HandleFunc("/gh/releases", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("[]")) })
	mux.HandleFunc("/api/models/test/Slow-GGUF/tree/main", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode([]map[string]any{
			{"type": "file", "path": "Slow-Q4_K_M.gguf", "size": 135, "lfs": map[string]any{"oid": hex.EncodeToString(sum[:]), "size": len(model)}},
		})
	})
	mux.HandleFunc("/test/Slow-GGUF/resolve/main/Slow-Q4_K_M.gguf", func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-gate:
			http.ServeContent(w, r, "m.gguf", time.Time{}, bytes.NewReader(model))
		default:
			// Send half, then hang until the client gives up.
			w.Header().Set("Content-Length", strconv.Itoa(len(model)))
			w.Write(model[:len(model)/2])
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		}
	})
	up := httptest.NewServer(mux)
	defer up.Close()

	data := t.TempDir()
	open := func() *App {
		cfg, err := config.Open(data)
		if err != nil {
			t.Fatal(err)
		}
		cfg.Update(func(s *config.Settings) { s.HFEndpoint = up.URL })
		app, err := New("test", data, true, cfg, web.Files(), log.New(io.Discard, "", 0))
		if err != nil {
			t.Fatal(err)
		}
		app.GitHubAPI = up.URL + "/gh/releases"
		return app
	}

	first := open()
	jobID, modelID, err := first.Pull(context.Background(), PullRequest{Repo: "test/Slow-GGUF", Quant: "Q4_K_M"})
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		s, _ := first.DL.Get(jobID)
		if s.Done >= int64(len(model)/2) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("download did not start: %+v", s)
		}
		time.Sleep(20 * time.Millisecond)
	}
	first.DL.Pause(jobID) // like closing the app mid-download
	first.DL.Wait(context.Background(), jobID)

	second := open()
	jobs := second.DL.List()
	if len(jobs) != 1 || jobs[0].State != download.Paused || jobs[0].Done != int64(len(model)/2) || jobs[0].Meta["modelId"] != modelID {
		t.Fatalf("restored jobs: %+v", jobs)
	}
	close(gate)
	second.DL.Resume(jobs[0].ID)
	if s := second.DL.Wait(context.Background(), jobs[0].ID); s.State != download.Done {
		t.Fatalf("resumed job ended %s: %s", s.State, s.Error)
	}
	if _, ok := second.Lib.Get(modelID); !ok {
		t.Fatal("model not installed after resume")
	}
	if _, err := os.Stat(filepath.Join(data, "downloads.json")); !os.IsNotExist(err) {
		t.Fatal("downloads.json should be gone once everything is installed")
	}
	if third := open(); len(third.DL.List()) != 0 {
		t.Fatal("a finished download came back")
	}
}

// Web pages must not be able to use the local models without the API key,
// and a CORS preflight must never load a model.
func TestAPIRejectsOtherWebsites(t *testing.T) {
	data := t.TempDir()
	cfg, _ := config.Open(data)
	app, _ := New("test", data, true, cfg, web.Files(), log.New(io.Discard, "", 0))
	srv := httptest.NewServer(app.Handler())
	defer srv.Close()
	c := client{t, srv.URL}
	body := map[string]any{"model": "x", "messages": []any{}}

	resp, _ := c.do("POST", "/v1/chat/completions", body, map[string]string{"Origin": "https://evil.example"})
	if resp.StatusCode != 401 {
		t.Fatalf("cross-site request: %d", resp.StatusCode)
	}
	resp, _ = c.do("OPTIONS", "/v1/chat/completions", nil, map[string]string{"Origin": "https://evil.example", "Access-Control-Request-Method": "POST"})
	if resp.StatusCode != 204 {
		t.Fatalf("preflight: %d", resp.StatusCode)
	}
	if st := app.Run.Status(); st.State != "stopped" {
		t.Fatalf("preflight touched the runner: %s", st.State)
	}
	// Ivme's own window and non-browser clients go through (404: no models yet).
	host := strings.TrimPrefix(srv.URL, "http://")
	if resp, _ := c.do("POST", "/v1/chat/completions", body, map[string]string{"Origin": srv.URL, "Host": host}); resp.StatusCode != 404 {
		t.Fatalf("same origin: %d", resp.StatusCode)
	}
	if resp, _ := c.do("POST", "/v1/chat/completions", body, nil); resp.StatusCode != 404 {
		t.Fatalf("no origin: %d", resp.StatusCode)
	}
	// With an API key, browser apps that send it are allowed.
	cfg.Update(func(s *config.Settings) { s.APIKey = "secret" })
	if resp, _ := c.do("POST", "/v1/chat/completions", body, map[string]string{"Origin": "https://app.example", "Authorization": "Bearer secret"}); resp.StatusCode != 404 {
		t.Fatalf("keyed cross-site: %d", resp.StatusCode)
	}
	if resp, _ := c.do("POST", "/v1/chat/completions", body, map[string]string{"Origin": "https://app.example", "Authorization": "Bearer wrong"}); resp.StatusCode != 401 {
		t.Fatalf("wrong key: %d", resp.StatusCode)
	}
}

func TestResolveAgentModelNames(t *testing.T) {
	data := t.TempDir()
	cfg, _ := config.Open(data)
	app, _ := New("test", data, true, cfg, web.Files(), log.New(io.Discard, "", 0))
	p := filepath.Join(data, "m.gguf")
	os.WriteFile(p, (&gguf.Builder{}).Str("general.architecture", "llama").Bytes(), 0o644)
	app.Lib.Add(library.Model{ID: "local/m", Name: "m", Source: "local", Files: []string{p}})
	for _, name := range []string{"", "claude-haiku-4-5", "gpt-4o"} {
		if m, err := app.resolve(name); err != nil || m.ID != "local/m" {
			t.Fatalf("%q: %v %v", name, m.ID, err)
		}
	}
	if _, err := app.resolve("llama-70b"); err == nil {
		t.Fatal("unknown names should still fail")
	}
}

// Models can be kept on another drive: new downloads go there, and models
// stay listed after switching back and after a restart.
func TestModelsOnAnotherDrive(t *testing.T) {
	up := fakeUpstream(t)
	data, ext := t.TempDir(), t.TempDir()
	cfg, _ := config.Open(data)
	cfg.Update(func(s *config.Settings) { s.HFEndpoint = up.URL })
	app, err := New("test", data, true, cfg, web.Files(), log.New(io.Discard, "", 0))
	if err != nil {
		t.Fatal(err)
	}
	app.GitHubAPI = up.URL + "/gh/releases"
	srv := httptest.NewServer(app.Handler())
	defer srv.Close()
	c := client{t, srv.URL}

	resp, b := c.do("GET", "/ivme/drives", nil, nil)
	if resp.StatusCode != 200 || !strings.Contains(string(b), `"target"`) {
		t.Fatalf("drives: %d %s", resp.StatusCode, b)
	}
	if resp, _ := c.do("POST", "/ivme/storage", map[string]string{"path": "not/absolute"}, nil); resp.StatusCode != 400 {
		t.Fatalf("relative path: %d", resp.StatusCode)
	}
	resp, b = c.do("POST", "/ivme/storage", map[string]string{"path": ext}, nil)
	if resp.StatusCode != 200 || !strings.Contains(string(b), strconv.Quote(ext)) {
		t.Fatalf("choose folder: %d %s", resp.StatusCode, b)
	}
	if got := app.State().Storage; got.Path != ext || got.Default || !got.Available {
		t.Fatalf("state: %+v", got)
	}

	resp, b = c.do("POST", "/ivme/pull", map[string]any{"repo": "test/Tiny-GGUF", "quant": "Q4_K_M"}, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("pull: %d %s", resp.StatusCode, b)
	}
	deadline := time.Now().Add(30 * time.Second)
	for app.DL.Busy() && time.Now().Before(deadline) {
		time.Sleep(100 * time.Millisecond)
	}
	m, ok := app.Lib.Get("tiny:q4_k_m")
	if !ok || filepath.Dir(m.Dir) != ext {
		t.Fatalf("model should be in %s: %+v %v", ext, m.Dir, ok)
	}

	// Back to the data folder: the model on the other drive stays listed.
	resp, b = c.do("POST", "/ivme/storage", map[string]string{"path": ""}, nil)
	if resp.StatusCode != 200 || app.Lib.Root() != app.Lib.DefaultRoot() {
		t.Fatalf("default: %d %s", resp.StatusCode, b)
	}
	if _, ok := app.Lib.Get("tiny:q4_k_m"); !ok {
		t.Fatal("model disappeared after switching back")
	}

	// After a restart too, and it can still be removed.
	cfg2, _ := config.Open(data)
	app2, err := New("test", data, true, cfg2, web.Files(), log.New(io.Discard, "", 0))
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := app2.Lib.Get("tiny:q4_k_m"); !ok {
		t.Fatal("model not listed after restart")
	}
	if err := app2.Lib.Remove("tiny:q4_k_m"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(m.Dir); !os.IsNotExist(err) {
		t.Fatal("model folder still exists")
	}

	// A chosen drive that is unplugged: downloads explain why they cannot start.
	gone := filepath.Join(t.TempDir(), "usb")
	os.MkdirAll(gone, 0o755)
	srv2 := httptest.NewServer(app2.Handler())
	defer srv2.Close()
	c2 := client{t, srv2.URL}
	if resp, b := c2.do("POST", "/ivme/storage", map[string]string{"path": gone}, nil); resp.StatusCode != 200 {
		t.Fatalf("choose: %d %s", resp.StatusCode, b)
	}
	os.RemoveAll(gone)
	if st := app2.State().Storage; st.Available {
		t.Fatal("unplugged drive reported as available")
	}
	resp, b = c2.do("POST", "/ivme/pull", map[string]any{"repo": "test/Tiny-GGUF", "quant": "Q4_K_M"}, nil)
	if resp.StatusCode != 400 || !strings.Contains(string(b), "cannot be reached") {
		t.Fatalf("pull to unplugged drive: %d %s", resp.StatusCode, b)
	}
}

// GitHub's API allows 60 requests an hour per address. When it refuses,
// the engine still installs, found through the release pages.
func TestEngineInstallsWhenAPIIsLimited(t *testing.T) {
	up := fakeUpstream(t)
	data := t.TempDir()
	cfg, _ := config.Open(data)
	app, err := New("test", data, true, cfg, web.Files(), log.New(io.Discard, "", 0))
	if err != nil {
		t.Fatal(err)
	}
	app.GitHubAPI = up.URL + "/gh/limited"
	app.GitHubReleases = up.URL + "/web"
	defer app.Run.Stop()
	id, err := app.InstallEngine(context.Background(), "auto")
	if err != nil {
		t.Fatal(err)
	}
	if s := app.DL.Wait(context.Background(), id); s.State != download.Done {
		t.Fatalf("engine job: %+v", s)
	}
	if in, ok := app.Eng.Current(); !ok || in.Tag != "b7" {
		t.Fatalf("engine: %+v %v", in, ok)
	}

	// With the pages unreachable too, the reason shows up in the state.
	app2, _ := New("test", t.TempDir(), true, cfg, web.Files(), log.New(io.Discard, "", 0))
	app2.GitHubAPI = up.URL + "/gh/limited"
	app2.GitHubReleases = up.URL + "/nothing"
	app2.ensureEngineQueued(context.Background())
	if e := app2.State().Engine; e.Installed || !strings.Contains(e.Error, "403") {
		t.Fatalf("engine state: %+v", e)
	}
}

// Models downloaded to another folder can be moved to the current one.
func TestMoveModelsHere(t *testing.T) {
	up := fakeUpstream(t)
	data, ext := t.TempDir(), t.TempDir()
	cfg, _ := config.Open(data)
	cfg.Update(func(s *config.Settings) { s.HFEndpoint = up.URL })
	app, err := New("test", data, true, cfg, web.Files(), log.New(io.Discard, "", 0))
	if err != nil {
		t.Fatal(err)
	}
	app.GitHubAPI = up.URL + "/gh/releases"
	defer app.Run.Stop()
	srv := httptest.NewServer(app.Handler())
	defer srv.Close()
	c := client{t, srv.URL}

	if resp, _ := c.do("POST", "/ivme/models/move", map[string]any{}, nil); resp.StatusCode != 409 {
		t.Fatalf("nothing to move: %d", resp.StatusCode)
	}
	c.do("POST", "/ivme/storage", map[string]string{"path": ext}, nil)
	if resp, b := c.do("POST", "/ivme/pull", map[string]any{"repo": "test/Tiny-GGUF", "quant": "Q4_K_M"}, nil); resp.StatusCode != 200 {
		t.Fatalf("pull: %d %s", resp.StatusCode, b)
	}
	deadline := time.Now().Add(30 * time.Second)
	for app.DL.Busy() && time.Now().Before(deadline) {
		time.Sleep(100 * time.Millisecond)
	}
	old, _ := app.Lib.Get("tiny:q4_k_m")

	// Back to the data folder: the model is "elsewhere" and can be moved.
	c.do("POST", "/ivme/storage", map[string]string{"path": ""}, nil)
	if st := app.State().Storage; st.Elsewhere != 1 || st.ElsewhereSize <= 0 {
		t.Fatalf("storage: %+v", st)
	}
	resp, b := c.do("POST", "/ivme/models/move", map[string]any{}, nil)
	if resp.StatusCode != 202 {
		t.Fatalf("move: %d %s", resp.StatusCode, b)
	}
	var res struct{ ID string }
	json.Unmarshal(b, &res)
	if s := app.DL.Wait(context.Background(), res.ID); s.State != download.Done || s.Kind != "move" {
		t.Fatalf("move job: %+v", s)
	}
	m, _ := app.Lib.Get("tiny:q4_k_m")
	if filepath.Dir(m.Dir) != app.Lib.DefaultRoot() || len(m.Missing()) > 0 {
		t.Fatalf("model not moved: %s", m.Dir)
	}
	if _, err := os.Stat(old.Dir); !os.IsNotExist(err) {
		t.Fatal("old copy kept")
	}
	if st := app.State().Storage; st.Elsewhere != 0 {
		t.Fatalf("storage after move: %+v", st)
	}
	// Still there after a restart.
	cfg2, _ := config.Open(data)
	app2, _ := New("test", data, true, cfg2, web.Files(), log.New(io.Discard, "", 0))
	if m2, ok := app2.Lib.Get("tiny:q4_k_m"); !ok || m2.Dir != m.Dir {
		t.Fatalf("after restart: %+v %v", m2.Dir, ok)
	}
}

// Across drives the files are copied; a canceled copy leaves nothing behind.
func TestCopyTree(t *testing.T) {
	src, dst := t.TempDir(), filepath.Join(t.TempDir(), "m.moving")
	os.WriteFile(filepath.Join(src, "a.gguf"), bytes.Repeat([]byte("a"), 5<<20), 0o644)
	os.WriteFile(filepath.Join(src, "model.json"), []byte("{}"), 0o644)
	var last int64
	if err := copyTree(context.Background(), src, dst, func(n int64) { last = n }); err != nil {
		t.Fatal(err)
	}
	if last != 5<<20+2 {
		t.Fatalf("progress %d", last)
	}
	if b, _ := os.ReadFile(filepath.Join(dst, "a.gguf")); len(b) != 5<<20 {
		t.Fatal("copy differs")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	root := filepath.Dir(dst)
	if err := copyTree(ctx, src, filepath.Join(root, "n.moving"), func(int64) {}); err == nil {
		t.Fatal("canceled copy succeeded")
	}
	removeMoving(root)
	if left, _ := filepath.Glob(filepath.Join(root, "*.moving")); len(left) != 0 {
		t.Fatalf("left: %v", left)
	}
}
