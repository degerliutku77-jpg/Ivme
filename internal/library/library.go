// Package library keeps track of installed models: the ones Ivme downloaded
// and the ones it only points at (local GGUF files, Ollama blobs).
package library

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"ivme/internal/gguf"
)

// Bench is the result of a speed test.
type Bench struct {
	Generate float64   `json:"generate"` // tokens per second while writing
	Prompt   float64   `json:"prompt"`   // tokens per second while reading the prompt
	At       time.Time `json:"at"`
	Config   string    `json:"config,omitempty"`
}

// RunSettings override the automatic engine settings for one model.
type RunSettings struct {
	Context   int    `json:"context,omitempty"`
	GPULayers string `json:"gpuLayers,omitempty"` // "", "auto", "all" or a number
	CPUMoE    int    `json:"cpuMoe,omitempty"`    // MoE layers kept in system memory
	Threads   int    `json:"threads,omitempty"`
	Extra     string `json:"extra,omitempty"` // extra engine flags, advanced users only
}

// Model is one installed model.
type Model struct {
	ID        string      `json:"id"`
	Name      string      `json:"name"`
	CatalogID string      `json:"catalogId,omitempty"`
	Repo      string      `json:"repo,omitempty"`
	Quant     string      `json:"quant,omitempty"`
	Source    string      `json:"source"` // catalog, hf, local, ollama
	Files     []string    `json:"files"`  // shard paths; relative to Dir for owned models
	MMProj    string      `json:"mmproj,omitempty"`
	Size      int64       `json:"size"`
	Info      gguf.Info   `json:"info"`
	Added     time.Time   `json:"added"`
	Bench     *Bench      `json:"bench,omitempty"`
	Settings  RunSettings `json:"settings"`

	// Dir is set for models whose files Ivme owns (and deletes on removal).
	Dir string `json:"-"`

	// Filled in from the catalog when the model starts; never saved.
	Args []string `json:"-"`
	Spec []string `json:"-"`
	// Weights is measured from the files, zero until then.
	Weights gguf.Weights `json:"-"`
}

// Owned reports whether Ivme manages the files of this model.
func (m Model) Owned() bool { return m.Dir != "" }

// Path returns the absolute path of the i-th file.
func (m Model) Path(i int) string {
	if i >= len(m.Files) {
		return ""
	}
	return m.abs(m.Files[i])
}

// Main is the file handed to the engine.
func (m Model) Main() string { return m.Path(0) }

// MMProjPath is the absolute projector path, if any.
func (m Model) MMProjPath() string {
	if m.MMProj == "" {
		return ""
	}
	return m.abs(m.MMProj)
}

func (m Model) abs(p string) string {
	if m.Dir != "" && !filepath.IsAbs(p) {
		return filepath.Join(m.Dir, filepath.FromSlash(p))
	}
	return relocate(p)
}

// Missing lists files that are not on disk (an unplugged drive, deleted blob).
func (m Model) Missing() []string {
	var out []string
	for i := range m.Files {
		if _, err := os.Stat(m.Path(i)); err != nil {
			out = append(out, m.Path(i))
		}
	}
	return out
}

// Complete reports whether every file is there, the vision file included.
func (m Model) Complete() bool {
	if len(m.Missing()) > 0 {
		return false
	}
	if m.MMProj == "" {
		return true
	}
	_, err := os.Stat(m.abs(m.MMProj))
	return err == nil
}

// Library is safe for concurrent use.
type Library struct {
	mu     sync.RWMutex
	def    string   // <data>/models
	root   string   // where new models go: def or a folder the user chose
	roots  []string // every models folder that was scanned
	refs   string   // <data>/references.json
	models map[string]*Model
}

// Open loads the library under dataDir.
func Open(dataDir string) (*Library, error) {
	def := filepath.Join(dataDir, "models")
	l := &Library{
		def:    def,
		root:   def,
		refs:   filepath.Join(dataDir, "references.json"),
		models: map[string]*Model{},
	}
	if err := os.MkdirAll(l.root, 0o755); err != nil {
		return nil, err
	}
	l.scanLocked(def)
	if b, err := os.ReadFile(l.refs); err == nil {
		var refs []Model
		if json.Unmarshal(b, &refs) == nil {
			for i := range refs {
				if refs[i].ID != "" && len(refs[i].Files) > 0 {
					m := refs[i]
					l.models[m.ID] = &m
				}
			}
		}
	}
	return l, nil
}

// scanLocked loads the models in a models folder. Models already known
// keep their entry. The caller holds l.mu (or has the only reference).
func (l *Library) scanLocked(root string) {
	for _, r := range l.roots {
		if sameDir(r, root) {
			return
		}
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return // a drive that is not connected: look again next time
	}
	l.roots = append(l.roots, root)
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		dir := filepath.Join(root, e.Name())
		b, err := os.ReadFile(filepath.Join(dir, "model.json"))
		if err != nil {
			continue // unfinished download
		}
		var m Model
		if json.Unmarshal(b, &m) != nil || m.ID == "" || len(m.Files) == 0 {
			continue
		}
		if _, known := l.models[m.ID]; known {
			continue
		}
		m.Dir = dir
		l.models[m.ID] = &m
	}
}

func sameDir(a, b string) bool {
	a, b = filepath.Clean(a), filepath.Clean(b)
	if runtime.GOOS == "windows" {
		return strings.EqualFold(a, b)
	}
	return a == b
}

// Root is the folder new models are downloaded to.
func (l *Library) Root() string {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.root
}

// DefaultRoot is the models folder inside the data folder.
func (l *Library) DefaultRoot() string { return l.def }

// AddRoot also lists the models kept in dir (a folder used before).
func (l *Library) AddRoot(dir string) {
	l.mu.Lock()
	l.scanLocked(dir)
	l.mu.Unlock()
}

// UseRoot makes dir the folder for new models and lists what it holds.
// dir may be on a drive that is not connected right now.
func (l *Library) UseRoot(dir string) {
	l.mu.Lock()
	l.root = filepath.Clean(dir)
	l.scanLocked(l.root)
	l.mu.Unlock()
}

// RootAvailable reports whether the folder for new models can be reached.
func (l *Library) RootAvailable() bool {
	fi, err := os.Stat(l.Root())
	return err == nil && fi.IsDir()
}

// List returns all models sorted by name.
func (l *Library) List() []Model {
	l.mu.RLock()
	defer l.mu.RUnlock()
	out := make([]Model, 0, len(l.models))
	for _, m := range l.models {
		out = append(out, *m)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Name != out[j].Name {
			return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name)
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// Get finds a model by exact id, then by unique prefix ("qwen4-35b-a3b"
// matches "qwen4-35b-a3b:ud-iq2_xxs"), then by name.
func (l *Library) Get(id string) (Model, bool) {
	l.mu.RLock()
	defer l.mu.RUnlock()
	if m, ok := l.models[id]; ok {
		return *m, true
	}
	lid := strings.ToLower(strings.TrimSpace(id))
	var hit *Model
	for _, m := range l.models {
		mid := strings.ToLower(m.ID)
		if mid == lid || strings.HasPrefix(mid, lid+":") || strings.EqualFold(m.Name, id) {
			if hit != nil {
				return Model{}, false // ambiguous
			}
			hit = m
		}
	}
	if hit == nil {
		return Model{}, false
	}
	return *hit, true
}

// ModelDir returns (and creates) the folder for a new owned model.
func (l *Library) ModelDir(id string) string {
	return filepath.Join(l.Root(), DirName(id))
}

// Add stores m. Owned models (Dir set) get a model.json; others go to references.json.
func (l *Library) Add(m Model) error {
	if m.ID == "" || len(m.Files) == 0 {
		return errors.New("model needs an id and at least one file")
	}
	if m.Added.IsZero() {
		m.Added = time.Now()
	}
	l.mu.Lock()
	l.models[m.ID] = &m
	l.mu.Unlock()
	return l.persist(m)
}

func (l *Library) persist(m Model) error {
	if m.Owned() {
		b, err := json.MarshalIndent(m, "", "  ")
		if err != nil {
			return err
		}
		return writeAtomic(filepath.Join(m.Dir, "model.json"), b)
	}
	return l.saveRefs()
}

func (l *Library) saveRefs() error {
	l.mu.RLock()
	var refs []Model
	for _, m := range l.models {
		if !m.Owned() {
			refs = append(refs, *m)
		}
	}
	l.mu.RUnlock()
	sort.Slice(refs, func(i, j int) bool { return refs[i].ID < refs[j].ID })
	b, err := json.MarshalIndent(refs, "", "  ")
	if err != nil {
		return err
	}
	return writeAtomic(l.refs, b)
}

// Update changes a model in place.
func (l *Library) Update(id string, fn func(*Model)) (Model, error) {
	l.mu.Lock()
	m, ok := l.models[id]
	if !ok {
		l.mu.Unlock()
		return Model{}, os.ErrNotExist
	}
	fn(m)
	cp := *m
	l.mu.Unlock()
	return cp, l.persist(cp)
}

// Remove forgets a model and deletes its files when Ivme owns them.
func (l *Library) Remove(id string) error {
	l.mu.Lock()
	m, ok := l.models[id]
	if ok {
		delete(l.models, id)
	}
	l.mu.Unlock()
	if !ok {
		return os.ErrNotExist
	}
	if m.Owned() {
		if !l.insideRoot(m.Dir) {
			return errors.New("refusing to delete a folder outside the models directory")
		}
		return os.RemoveAll(m.Dir)
	}
	return l.saveRefs()
}

// Elsewhere lists the owned models kept outside the folder for new models
// whose files are all there, i.e. the ones that could be moved into it.
func (l *Library) Elsewhere() []Model {
	root := l.Root()
	var out []Model
	for _, m := range l.List() {
		if m.Owned() && !sameDir(filepath.Dir(m.Dir), root) && len(m.Missing()) == 0 {
			out = append(out, m)
		}
	}
	return out
}

// Moved records that the folder of model id is now dir (its model.json
// came along with the files). dir must be inside a models folder.
func (l *Library) Moved(id, dir string) error {
	if !l.insideRoot(dir) {
		return errors.New("the new folder is not inside a models folder")
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	m, ok := l.models[id]
	if !ok {
		return os.ErrNotExist
	}
	m.Dir = filepath.Clean(dir)
	return nil
}

// InsideModels reports whether dir is a model folder inside a models
// folder Ivme knows, so it may be deleted.
func (l *Library) InsideModels(dir string) bool { return l.insideRoot(dir) }

// insideRoot reports whether dir is a model folder inside a models folder.
func (l *Library) insideRoot(dir string) bool {
	l.mu.RLock()
	defer l.mu.RUnlock()
	parent := filepath.Dir(filepath.Clean(dir))
	for _, r := range append([]string{l.root}, l.roots...) {
		if sameDir(parent, r) {
			return true
		}
	}
	return false
}

// UniqueID returns base, or base with a number appended when taken.
func (l *Library) UniqueID(base string) string {
	l.mu.RLock()
	defer l.mu.RUnlock()
	id := base
	for n := 2; ; n++ {
		if _, taken := l.models[id]; !taken {
			return id
		}
		id = base + "-" + itoa(n)
	}
}

var unsafeChars = regexp.MustCompile(`[^a-z0-9._-]+`)

// Slug lowercases s and replaces anything unusual with dashes.
func Slug(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	s = unsafeChars.ReplaceAllString(s, "-")
	return strings.Trim(s, "-.")
}

// DirName turns a model id into a folder name that is valid on every OS.
func DirName(id string) string {
	return Slug(strings.NewReplacer(":", "--", "/", "__").Replace(id))
}

func itoa(n int) string {
	const digits = "0123456789"
	if n < 10 {
		return digits[n : n+1]
	}
	return itoa(n/10) + digits[n%10:n%10+1]
}

func writeAtomic(path string, b []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// relocate handles portable drives that come back with a different letter:
// if E:\Ollama\... is missing but the program now runs from F:, try F:\Ollama\...
func relocate(p string) string {
	if runtime.GOOS != "windows" || len(p) < 3 || p[1] != ':' {
		return p
	}
	if _, err := os.Stat(p); err == nil {
		return p
	}
	exe, err := os.Executable()
	if err != nil || len(exe) < 2 || exe[1] != ':' {
		return p
	}
	alt := exe[:1] + p[1:]
	if _, err := os.Stat(alt); err == nil {
		return alt
	}
	return p
}
