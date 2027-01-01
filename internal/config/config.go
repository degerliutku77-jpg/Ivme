// Package config resolves the data directory and stores user settings.
package config

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
)

// Settings are persisted as config.json inside the data directory.
type Settings struct {
	Language       string   `json:"language"`       // "tr", "en", "de", "es", "fr" or "" (follow the browser)
	Theme          string   `json:"theme"`          // "system", "light", "dark"
	Port           int      `json:"port"`           // UI and API port
	AllowNetwork   bool     `json:"allowNetwork"`   // listen on all interfaces
	APIKey         string   `json:"apiKey"`         // required for non-local clients when set
	ContextSize    int      `json:"contextSize"`    // 0 = let the engine decide
	IdleMinutes    int      `json:"idleMinutes"`    // unload a model after this many idle minutes, 0 = never
	SaveMemory     bool     `json:"saveMemory"`     // quantized KV cache
	KeepRunning    bool     `json:"keepRunning"`    // stay alive after the window closes
	HFEndpoint     string   `json:"hfEndpoint"`     // Hugging Face mirror
	HFToken        string   `json:"hfToken"`        // for gated repositories
	CatalogURL     string   `json:"catalogUrl"`     // optional remote catalog
	EngineBackend  string   `json:"engineBackend"`  // "auto", "vulkan", "cpu", "cuda"
	ExtraModelDirs []string `json:"extraModelDirs"` // Ollama folders found or added by the user
	ModelsDir      string   `json:"modelsDir"`      // where new models are downloaded, "" = <data>/models
	PastModelsDirs []string `json:"pastModelsDirs"` // earlier choices, still listed in the library
	TranslateTo    string   `json:"translateTo"`    // default target language of the translator, "" = English, or Spanish when Ivme is in English
	TranslateModel string   `json:"translateModel"` // model key the translator uses, "" = the chat's model

	// Home is the data folder when the settings were saved. On another
	// computer a drive has another letter: paths then move along.
	Home string `json:"home,omitempty"`

	// Cloud providers the user connected, by provider id. The keys stay
	// on this computer and are never sent to the UI.
	Cloud map[string]CloudAccount `json:"cloud,omitempty"`
}

// CloudAccount is the user's account at one cloud AI provider.
type CloudAccount struct {
	Key     string       `json:"key,omitempty"`
	BaseURL string       `json:"baseUrl,omitempty"` // only for the "custom" provider
	Models  []CloudModel `json:"models,omitempty"`  // the ones shown in the chat
}

// CloudModel is a cloud model picked for the chat.
type CloudModel struct {
	ID     string `json:"id"`
	Name   string `json:"name,omitempty"`
	Vision bool   `json:"vision,omitempty"` // accepts images
	PDF    bool   `json:"pdf,omitempty"`    // accepts PDF files
}

// Defaults returns the settings used on first start.
func Defaults() Settings {
	return Settings{
		Theme:         "system",
		Port:          11500,
		ContextSize:   8192,
		IdleMinutes:   15,
		SaveMemory:    true,
		HFEndpoint:    "https://huggingface.co",
		EngineBackend: "auto",
	}
}

// Store guards the settings file.
type Store struct {
	mu     sync.RWMutex
	saveMu sync.Mutex // one writer of config.json.tmp at a time
	port   int        // --port: used for this run only, never saved
	path   string
	s      Settings
}

// Open loads config.json from dir, creating defaults when missing.
func Open(dir string) (*Store, error) {
	st := &Store{path: filepath.Join(dir, "config.json"), s: Defaults()}
	b, err := os.ReadFile(st.path)
	if err == nil {
		if err := json.Unmarshal(b, &st.s); err != nil {
			return nil, err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	st.normalize()
	if abs, err := filepath.Abs(dir); err == nil {
		rebase(&st.s, abs)
	}
	return st, st.save()
}

func (st *Store) normalize() {
	d := Defaults()
	if st.s.Port <= 0 || st.s.Port > 65535 {
		st.s.Port = d.Port
	}
	if st.s.HFEndpoint == "" {
		st.s.HFEndpoint = d.HFEndpoint
	}
	if st.s.Theme == "" {
		st.s.Theme = d.Theme
	}
	if st.s.EngineBackend == "" {
		st.s.EngineBackend = d.EngineBackend
	}
	if st.s.ContextSize < 0 {
		st.s.ContextSize = 0
	}
	if st.s.IdleMinutes < 0 {
		st.s.IdleMinutes = 0
	}
}

// Get returns a copy of the current settings.
func (st *Store) Get() Settings {
	st.mu.RLock()
	defer st.mu.RUnlock()
	return st.view()
}

// SetSessionPort uses port until the program exits without changing the
// saved setting, so "ivme serve --port N" once does not move the app for good.
func (st *Store) SetSessionPort(port int) {
	st.mu.Lock()
	st.port = port
	st.mu.Unlock()
}

func (st *Store) view() Settings {
	s := st.s
	if st.port > 0 && st.port <= 65535 {
		s.Port = st.port
	}
	return s
}

// Update applies fn to the settings and writes them to disk.
func (st *Store) Update(fn func(*Settings)) (Settings, error) {
	st.mu.Lock()
	fn(&st.s)
	st.normalize()
	s := st.view()
	st.mu.Unlock()
	return s, st.save()
}

func (st *Store) save() error {
	st.saveMu.Lock()
	defer st.saveMu.Unlock()
	st.mu.RLock()
	b, err := json.MarshalIndent(st.s, "", "  ")
	st.mu.RUnlock()
	if err != nil {
		return err
	}
	tmp := st.path + ".tmp"
	// Only this user: it holds API keys.
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, st.path)
}

// rebase finds the models folders again when the drive that holds them and
// the data folder now has another letter or mount point.
func rebase(s *Settings, dir string) {
	was := s.Home
	s.Home = dir
	if was == "" || was == dir {
		return
	}
	fix := func(p string) string {
		if p == "" {
			return p
		}
		if _, err := os.Stat(p); err == nil {
			return p
		}
		rel, err := filepath.Rel(was, p)
		if err != nil {
			return p // on another drive
		}
		if q := filepath.Join(dir, rel); exists(q) {
			return q
		}
		return p
	}
	s.ModelsDir = fix(s.ModelsDir)
	for i, p := range s.PastModelsDirs {
		s.PastModelsDirs[i] = fix(p)
	}
}

func exists(p string) bool { _, err := os.Stat(p); return err == nil }

// MovedFile in a data folder names the folder everything was moved to.
const MovedFile = "moved.txt"

// follow returns the folder dir was moved to, when it is there.
func follow(dir string) string {
	for range 5 {
		b, err := os.ReadFile(filepath.Join(dir, MovedFile))
		if err != nil {
			break
		}
		to := strings.TrimSpace(string(b))
		if !filepath.IsAbs(to) || !exists(filepath.Join(to, "config.json")) {
			break
		}
		dir = to
	}
	return dir
}

// DataDir picks where models, the engine and settings live.
//
// Order: explicit flag, IVME_DATA, a writable "ivme-data" folder next to the
// executable (portable mode, the default), then the per-user data folder.
func DataDir(flag string) (string, bool, error) {
	if flag != "" {
		return ensure(flag, false)
	}
	if env := os.Getenv("IVME_DATA"); env != "" {
		return ensure(env, false)
	}
	if exe, err := os.Executable(); err == nil {
		if real, err := filepath.EvalSymlinks(exe); err == nil {
			exe = real
		}
		dir := filepath.Join(filepath.Dir(exe), "ivme-data")
		if !isSystemDir(filepath.Dir(exe)) {
			if p, _, err := ensure(dir, true); err == nil && writable(p) {
				return follow(p), true, nil
			}
		}
	}
	dir, _, err := ensure(userDataDir(), false)
	return follow(dir), false, err
}

func ensure(dir string, portable bool) (string, bool, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", false, err
	}
	if err := os.MkdirAll(abs, 0o755); err != nil {
		return "", false, err
	}
	return abs, portable, nil
}

func writable(dir string) bool {
	f, err := os.CreateTemp(dir, ".write-test-*")
	if err != nil {
		return false
	}
	name := f.Name()
	f.Close()
	os.Remove(name)
	return true
}

// isSystemDir avoids writing next to binaries installed by a package manager.
func isSystemDir(dir string) bool {
	switch runtime.GOOS {
	case "linux", "darwin", "freebsd":
		for _, p := range []string{"/usr/bin", "/usr/local/bin", "/bin", "/opt/homebrew/bin", "/usr/sbin"} {
			if dir == p {
				return true
			}
		}
	}
	return false
}

func userDataDir() string {
	switch runtime.GOOS {
	case "windows":
		if d := os.Getenv("LOCALAPPDATA"); d != "" {
			return filepath.Join(d, "Ivme")
		}
	case "darwin":
		if h, err := os.UserHomeDir(); err == nil {
			return filepath.Join(h, "Library", "Application Support", "Ivme")
		}
	default:
		if d := os.Getenv("XDG_DATA_HOME"); d != "" {
			return filepath.Join(d, "ivme")
		}
		if h, err := os.UserHomeDir(); err == nil {
			return filepath.Join(h, ".local", "share", "ivme")
		}
	}
	return "ivme-data"
}
