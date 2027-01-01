// Package server wires everything together behind one HTTP server: the
// embedded UI, the UI's JSON endpoints under /ivme/ and the OpenAI and
// Anthropic compatible API under /v1/.
package server

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"ivme/internal/catalog"
	"ivme/internal/cloud"
	"ivme/internal/config"
	"ivme/internal/download"
	"ivme/internal/engine"
	"ivme/internal/gguf"
	"ivme/internal/hf"
	"ivme/internal/hw"
	"ivme/internal/library"
	"ivme/internal/localimg"
	"ivme/internal/runner"
	"ivme/internal/tiers"
	"ivme/internal/websearch"
)

// App holds the running services.
type App struct {
	Version  string
	DataDir  string
	Portable bool
	Headless bool // started with "ivme serve": never quit on its own
	Cfg      *config.Store
	Lib      *library.Library
	Eng      *engine.Engine
	Run      *runner.Runner
	DL       *download.Manager
	Cloud    *cloud.Client
	Web      *websearch.Client
	Img      *localimg.Engine
	Log      *log.Logger
	UI       fs.FS

	// Endpoints that tests point at local fakes.
	GitHubAPI      string
	GitHubReleases string // web page used when the API refuses (rate limit)
	ImageAPI       string // the same two for the picture engine
	ImageReleases  string
	Home           string // releases of Ivme itself

	renewMu   sync.Mutex   // one engine update for a model at a time
	renewing  atomic.Value // string: model the engine is being updated for
	newer     atomic.Value // string: newer Ivme version, "" when up to date
	engineErr atomic.Value // string: why the engine could not be installed

	catalog atomic.Value // catalog.Catalog

	profMu   sync.Mutex
	profile  hw.Profile
	profAt   time.Time
	hfMu     sync.Mutex
	weights  sync.Map // model file -> gguf.Weights
	thinks   sync.Map // model file -> whether its thinking can be turned off
	hfCache  map[string]hfEntry
	clients  atomic.Int32
	lastSeen atomic.Int64
	next     atomic.Value // program to start after this one
	updating atomic.Bool
	moved    atomic.Bool
	lowMem   atomic.Bool
	autoOnce sync.Once
	auto     atomic.Bool
	lastAPI  atomic.Int64
	quit     chan struct{}
	quitOnce sync.Once
	usage    usageLog
	planMu   sync.Mutex
	plans    map[string]pullPlan // unfinished model downloads, by model id
}

type hfEntry struct {
	repo hf.Repo
	at   time.Time
}

// New creates the application.
func New(version, dataDir string, portable bool, cfg *config.Store, ui fs.FS, logger *log.Logger) (*App, error) {
	lib, err := library.Open(dataDir)
	if err != nil {
		return nil, err
	}
	s := cfg.Get()
	for _, d := range s.PastModelsDirs {
		lib.AddRoot(d)
	}
	if s.ModelsDir != "" {
		lib.UseRoot(s.ModelsDir)
	}
	a := &App{
		Version: version, DataDir: dataDir, Portable: portable, Cfg: cfg, Lib: lib, UI: ui, Log: logger,
		Eng:     engine.New(dataDir),
		DL:      download.New(),
		Cloud:   cloud.New(),
		Web:     websearch.New(),
		Img:     localimg.New(dataDir),
		hfCache: map[string]hfEntry{},
		quit:    make(chan struct{}),
		plans:   map[string]pullPlan{},
		usage:   usageLog{path: usagePath(dataDir)},
	}
	a.DL.DiskFree = hw.DiskFree
	a.Run = runner.New(a.Eng, func() runner.Options {
		s := a.Cfg.Get()
		return runner.Options{ContextSize: s.ContextSize, SaveMemory: s.SaveMemory, Machine: a.machine(), Cores: a.Profile(false).Cores, DataDir: dataDir}
	})
	a.catalog.Store(catalog.Builtin())
	now := time.Now().UnixNano()
	a.lastSeen.Store(now)
	a.lastAPI.Store(0)
	a.Run.SetLogFile(filepath.Join(dataDir, "logs", "engine.log"))
	a.restorePulls()
	return a, nil
}

// prepare adds the engine flags the catalog recommends for this model.
func (a *App) prepare(m library.Model) library.Model {
	cat := a.Catalog()
	c, ok := cat.Find(m.CatalogID)
	if !ok && m.Repo != "" {
		c, ok = cat.FindRepo(m.Repo)
	}
	if ok {
		m.Args, m.Spec = c.Args, c.Spec
	}
	return a.weigh(m, true)
}

// weigh fills in what the model's tensors take. Every file is read once: at
// once when the model is about to start, else in the background.
func (a *App) weigh(m library.Model, now bool) library.Model {
	path := m.Main()
	if v, ok := a.weights.Load(path); ok && (!now || v.(gguf.Weights).Total > 0) {
		m.Weights = v.(gguf.Weights)
		return m
	}
	if len(m.Missing()) > 0 {
		return m
	}
	paths := make([]string, len(m.Files))
	for i := range m.Files {
		paths[i] = m.Path(i)
	}
	if now {
		m.Weights, _ = gguf.Measure(paths)
		a.weights.Store(path, m.Weights)
	} else if _, busy := a.weights.LoadOrStore(path, gguf.Weights{}); !busy {
		go func() {
			w, _ := gguf.Measure(paths)
			a.weights.Store(path, w)
		}()
	}
	return m
}

// canSkipThinking reports whether the model's chat template has a switch for
// thinking. The file is read once, in the background.
func (a *App) canSkipThinking(m library.Model) bool {
	path := m.Main()
	if v, seen := a.thinks.Load(path); seen {
		return v.(bool)
	}
	if len(m.Missing()) > 0 {
		return false
	}
	if _, seen := a.thinks.LoadOrStore(path, false); !seen {
		go func() {
			if info, err := gguf.ReadFile(path); err == nil {
				a.thinks.Store(path, info.ThinkSwitch)
			}
		}()
	}
	return false
}

// machine is the memory a model can use here.
func (a *App) machine() tiers.Machine {
	p := a.Profile(false)
	var mc tiers.Machine
	if g, ok := p.MainGPU(); ok && !(g.Shared && g.Vendor == "apple") {
		// Leave room for the desktop and other programs on the card.
		if v := p.GPUMemory(); v > 1536*hw.MiB {
			mc.VRAM = v/100*92 - 600*hw.MiB
		}
	}
	mc.RAM = p.FreeRAM()
	return mc
}

// quitSoon quits after the answer to the current request is out.
func (a *App) quitSoon() {
	go func() { time.Sleep(300 * time.Millisecond); a.Quit() }()
}

// Quit asks the app to shut down.
func (a *App) Quit() { a.quitOnce.Do(func() { close(a.quit) }) }

// Done is closed when the app should exit.
func (a *App) Done() <-chan struct{} { return a.quit }

// Catalog returns the current catalog.
func (a *App) Catalog() catalog.Catalog { return a.catalog.Load().(catalog.Catalog) }

// Background starts the idle unloader, the exit watcher and catalog updates.
func (a *App) Background(ctx context.Context) {
	go a.Run.IdleLoop(ctx, func() time.Duration {
		return time.Duration(a.Cfg.Get().IdleMinutes) * time.Minute
	})
	go a.updateCatalog(ctx)
	go a.watchVersion(ctx)
	go a.watchMemory(ctx)
	go a.exitWatcher(ctx)
	go func() { a.Profile(false) }() // warm the cache
	// Models but no engine: an earlier install failed (offline, GitHub
	// busy). Try again now so the models can run.
	if len(a.Lib.List()) > 0 {
		go a.ensureEngineQueued(ctx)
	}
}

// exitWatcher closes the app when the window is gone and nothing else needs it.
func (a *App) exitWatcher(ctx context.Context) {
	t := time.NewTicker(5 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		if a.Headless || a.Cfg.Get().KeepRunning || a.clients.Load() > 0 {
			continue
		}
		if time.Since(time.Unix(0, a.lastSeen.Load())) < 30*time.Second {
			continue
		}
		if last := a.lastAPI.Load(); last > 0 && time.Since(time.Unix(0, last)) < 5*time.Minute {
			continue
		}
		if a.DL.Busy() {
			continue
		}
		if st := a.Run.Status(); st.State == runner.Loading || st.Active > 0 {
			continue
		}
		a.Log.Print("window closed and nothing is running, exiting")
		a.Quit()
		return
	}
}

func (a *App) updateCatalog(ctx context.Context) {
	for {
		if u := a.Cfg.Get().CatalogURL; u != "" {
			if c, err := fetchCatalog(ctx, u); err == nil {
				a.catalog.Store(catalog.Builtin().Merge(c))
			} else {
				a.Log.Printf("catalog update: %v", err)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(24 * time.Hour):
		}
	}
}

// DefaultHome is the web page with the releases of Ivme.
const DefaultHome = "https://github.com/degerliutku77-jpg/Ivme/releases"

func (a *App) home() string {
	if a.Home != "" {
		return a.Home
	}
	return DefaultHome
}

// watchMemory tells when the computer runs out of memory with a model
// loaded: it gets very slow then, and people do not know why.
func (a *App) watchMemory(ctx context.Context) {
	low := 0
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(8 * time.Second):
		}
		total, free := hw.Memory()
		if a.Run.Status().State == runner.Ready && free > 0 && free < max(300*hw.MiB, total/25) {
			low++
		} else {
			low = 0
		}
		a.lowMem.Store(low >= 2)
	}
}

// watchVersion looks for a newer Ivme once a day. It only tells; installing
// stays with the user.
func (a *App) watchVersion(ctx context.Context) {
	home := a.home()
	for {
		c, cancel := context.WithTimeout(ctx, 20*time.Second)
		tag, err := engine.LatestTag(c, a.DL.Client(), home)
		cancel()
		wait := 24 * time.Hour
		if err != nil {
			wait = 10 * time.Minute // offline right now, perhaps
			a.Log.Printf("version check: %v", err)
		} else if newerVersion(tag, a.Version) {
			a.newer.Store(strings.TrimPrefix(tag, "v"))
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

// newerVersion compares versions such as v0.10.1 and 0.9.2. A build without
// a version number is never out of date.
func newerVersion(tag, have string) bool {
	parse := func(s string) (v [3]int, ok bool) {
		n, err := fmt.Sscanf(strings.TrimPrefix(s, "v"), "%d.%d.%d", &v[0], &v[1], &v[2])
		return v, err == nil && n == 3
	}
	a, ok1 := parse(tag)
	b, ok2 := parse(have)
	return ok1 && ok2 && slices.Compare(a[:], b[:]) > 0
}

func fetchCatalog(ctx context.Context, u string) (catalog.Catalog, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", u, nil)
	if err != nil {
		return catalog.Catalog{}, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return catalog.Catalog{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return catalog.Catalog{}, errors.New(resp.Status)
	}
	var c catalog.Catalog
	err = json.NewDecoder(http.MaxBytesReader(nil, resp.Body, 4<<20)).Decode(&c)
	return c, err
}

// Profile returns the machine profile, refreshed at most every minute.
func (a *App) Profile(refresh bool) hw.Profile {
	a.profMu.Lock()
	defer a.profMu.Unlock()
	if !refresh && !a.profAt.IsZero() && time.Since(a.profAt) < time.Minute {
		return a.profile
	}
	p := hw.Detect(a.Lib.Root()) // free space where models go
	if _, ok := a.Eng.Current(); ok {
		if devs, err := a.Eng.Devices(context.Background()); err == nil {
			p.ApplyEngineDevices(devs)
		}
	}
	a.profile, a.profAt = p, time.Now()
	return p
}

// forgetProfile makes the next Profile call detect the hardware again.
func (a *App) forgetProfile() {
	a.profMu.Lock()
	a.profAt = time.Time{}
	a.profMu.Unlock()
}

func (a *App) fitOptions() catalog.Options {
	s := a.Cfg.Get()
	return catalog.Options{ContextSize: s.ContextSize, SaveMemory: s.SaveMemory}
}

func (a *App) hfClient() *hf.Client {
	s := a.Cfg.Get()
	return &hf.Client{Endpoint: s.HFEndpoint, Token: s.HFToken}
}

// HFRepo lists a repository, cached for ten minutes.
func (a *App) HFRepo(ctx context.Context, repo string) (hf.Repo, error) {
	key := strings.ToLower(repo)
	a.hfMu.Lock()
	if e, ok := a.hfCache[key]; ok && time.Since(e.at) < 10*time.Minute {
		a.hfMu.Unlock()
		return e.repo, nil
	}
	a.hfMu.Unlock()
	r, err := a.hfClient().Fetch(ctx, repo)
	if err != nil {
		return r, err
	}
	a.hfMu.Lock()
	a.hfCache[key] = hfEntry{r, time.Now()}
	a.hfMu.Unlock()
	return r, nil
}

// Handler returns the HTTP handler.
func (a *App) Handler() http.Handler {
	mux := http.NewServeMux()
	a.routes(mux)
	return a.guard(mux)
}

func isLoopback(remote string) bool {
	host, _, err := net.SplitHostPort(remote)
	if err != nil {
		host = remote
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func localHost(host string) bool {
	h := host
	if hh, _, err := net.SplitHostPort(host); err == nil {
		h = hh
	}
	h = strings.Trim(h, "[]")
	return h == "localhost" || h == "127.0.0.1" || h == "::1"
}

// guard enforces who may call what.
//
// The UI endpoints only answer local requests addressed to a local host name
// (which blocks DNS rebinding) and state-changing calls must carry the
// X-Ivme header (which a foreign web page cannot add without CORS approval).
// The model API is local-only unless network access is enabled, in which
// case remote callers need the API key.
func (a *App) guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		local := isLoopback(r.RemoteAddr)
		path := r.URL.Path
		isAPI := strings.HasPrefix(path, "/v1/") || path == "/v1"
		if !isAPI {
			if !local || !localHost(r.Host) {
				http.Error(w, "forbidden", http.StatusForbidden)
				return
			}
			if r.Method != "GET" && r.Method != "HEAD" && r.Header.Get("X-Ivme") != "1" {
				http.Error(w, "missing X-Ivme header", http.StatusForbidden)
				return
			}
			next.ServeHTTP(w, r)
			return
		}
		if r.Method == http.MethodOptions {
			// CORS preflight: answered here so it never loads a model. It
			// carries no credentials; the real request is checked below.
			preflight(w, r)
			return
		}
		// Browsers add Origin to cross-site requests. Without this check any
		// web page could use the local models (llama-server allows every
		// origin by default), so other sites need the API key like remote callers.
		crossSite := r.Header.Get("Origin") != "" && !sameOrigin(r.Header.Get("Origin"), r.Host)
		if !local || crossSite {
			s := a.Cfg.Get()
			if !local && !s.AllowNetwork {
				apiError(w, http.StatusForbidden, "network access is disabled in Ivme settings")
				return
			}
			if s.APIKey == "" || !keyMatches(r, s.APIKey) {
				msg := "invalid or missing API key"
				if crossSite && s.APIKey == "" {
					msg = "requests from web pages need an API key; set one in Ivme under Connections"
				}
				apiError(w, http.StatusUnauthorized, msg)
				return
			}
		}
		if local && !localHost(r.Host) {
			apiError(w, http.StatusForbidden, "forbidden host")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// sameOrigin reports whether origin is the address the request was sent to,
// which is the case for Ivme's own window.
func sameOrigin(origin, host string) bool {
	u, err := url.Parse(origin)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && strings.EqualFold(u.Host, host)
}

func preflight(w http.ResponseWriter, r *http.Request) {
	if o := r.Header.Get("Origin"); o != "" {
		w.Header().Set("Access-Control-Allow-Origin", o)
		w.Header().Set("Vary", "Origin")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
		if h := r.Header.Get("Access-Control-Request-Headers"); h != "" {
			w.Header().Set("Access-Control-Allow-Headers", h)
		}
		w.Header().Set("Access-Control-Max-Age", "600")
	}
	w.WriteHeader(http.StatusNoContent)
}

func keyMatches(r *http.Request, key string) bool {
	if k := r.Header.Get("X-Api-Key"); k != "" && subtle.ConstantTimeCompare([]byte(k), []byte(key)) == 1 {
		return true
	}
	auth := strings.TrimSpace(r.Header.Get("Authorization"))
	if len(auth) > 7 && strings.EqualFold(auth[:7], "bearer ") {
		auth = strings.TrimSpace(auth[7:])
	}
	return auth != "" && subtle.ConstantTimeCompare([]byte(auth), []byte(key)) == 1
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func fail(w http.ResponseWriter, code int, err error) {
	writeJSON(w, code, map[string]string{"error": err.Error()})
}

// apiError answers in the OpenAI error format.
func apiError(w http.ResponseWriter, code int, msg string) {
	typ := "invalid_request_error"
	if code >= 500 {
		typ = "server_error"
	}
	writeJSON(w, code, map[string]any{"error": map[string]any{"message": msg, "type": typ}})
}

func decode(r *http.Request, v any) error {
	return json.NewDecoder(http.MaxBytesReader(nil, r.Body, 1<<20)).Decode(v)
}

// LANAddresses lists addresses other devices can use when network access is on.
func LANAddresses() []string {
	var out []string
	ifaces, _ := net.Interfaces()
	for _, ifc := range ifaces {
		if ifc.Flags&net.FlagUp == 0 || ifc.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, _ := ifc.Addrs()
		for _, ad := range addrs {
			if ipn, ok := ad.(*net.IPNet); ok && ipn.IP.To4() != nil && ipn.IP.IsPrivate() {
				out = append(out, ipn.IP.String())
			}
		}
	}
	return out
}

func listenHost(s config.Settings) string {
	if s.AllowNetwork {
		return "0.0.0.0"
	}
	return "127.0.0.1"
}

// Addr is the address the server should listen on.
func (a *App) Addr() string {
	s := a.Cfg.Get()
	return net.JoinHostPort(listenHost(s), strconv.Itoa(s.Port))
}

// LocalURL is the address the window opens.
func (a *App) LocalURL() string {
	return "http://127.0.0.1:" + strconv.Itoa(a.Cfg.Get().Port) + "/"
}
