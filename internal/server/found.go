package server

import (
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"

	"ivme/internal/hf"
)

// FoundModel is a GGUF model another program downloaded.
type FoundModel struct {
	App   string `json:"app"`
	Name  string `json:"name"`
	Quant string `json:"quant"`
	Path  string `json:"path"` // the first file
	Size  int64  `json:"size"`
	Added bool   `json:"added"` // already in the library

	files []string
}

type appFolder struct{ app, dir string }

// appFolders lists where other programs keep GGUF models.
func appFolders() []appFolder {
	var out []appFolder
	add := func(app string, parts ...string) {
		if parts[0] != "" {
			out = append(out, appFolder{app, filepath.Join(parts...)})
		}
	}
	home, _ := os.UserHomeDir()
	local, roaming := os.Getenv("LOCALAPPDATA"), os.Getenv("APPDATA")
	add("LM Studio", home, ".lmstudio", "models")
	add("LM Studio", home, ".cache", "lm-studio", "models")
	add("Hugging Face", os.Getenv("HF_HUB_CACHE"))
	add("Hugging Face", os.Getenv("HF_HOME"), "hub")
	add("Hugging Face", home, ".cache", "huggingface", "hub")
	add("llama.cpp", os.Getenv("LLAMA_CACHE"))
	add("Magnitude", home, ".magnitude", "models")
	switch runtime.GOOS {
	case "windows":
		add("llama.cpp", local, "llama.cpp")
		add("Jan", roaming, "Jan", "data")
		add("GPT4All", local, "nomic.ai", "GPT4All")
	case "darwin":
		add("llama.cpp", home, "Library", "Caches", "llama.cpp")
		add("Jan", home, "Library", "Application Support", "Jan", "data")
		add("GPT4All", home, "Library", "Application Support", "nomic.ai", "GPT4All")
	default:
		add("llama.cpp", home, ".cache", "llama.cpp")
		add("Jan", home, ".local", "share", "Jan", "data")
		add("GPT4All", home, ".local", "share", "nomic.ai", "GPT4All")
	}
	return out
}

var shardRe = regexp.MustCompile(`(?i)-\d{5}-of-\d{5}\.gguf$`)

// realPath follows links: the Hugging Face cache is made of them.
func realPath(p string) string {
	if q, err := filepath.EvalSymlinks(p); err == nil {
		p = q
	}
	if runtime.GOOS == "windows" {
		p = strings.ToLower(p)
	}
	return p
}

// findModels looks through folders of other programs.
func (a *App) findModels(folders []appFolder) []FoundModel {
	have := map[string]bool{}
	for _, m := range a.Lib.List() {
		have[realPath(m.Main())] = true
	}
	out := []FoundModel{}
	seen := map[string]bool{}
	for _, f := range folders {
		groups := map[string][]string{}
		proj := map[string]string{}
		filepath.WalkDir(f.dir, func(p string, d os.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.EqualFold(filepath.Ext(p), ".gguf") {
				return nil
			}
			if strings.Contains(strings.ToLower(d.Name()), "mmproj") {
				proj[filepath.Dir(p)] = p
				return nil
			}
			key := shardRe.ReplaceAllString(p, ".gguf")
			groups[key] = append(groups[key], p)
			return nil
		})
		for key, files := range groups {
			sort.Strings(files)
			real := realPath(files[0])
			if seen[real] {
				continue
			}
			seen[real] = true
			m := FoundModel{App: f.app, Name: strings.TrimSuffix(filepath.Base(key), filepath.Ext(key)), Quant: hf.QuantTag(files[0]), Path: files[0], Added: have[real], files: files}
			for _, p := range files {
				if st, err := os.Stat(p); err == nil {
					m.Size += st.Size()
				}
			}
			if m.Size == 0 {
				continue // a link to a file that is gone
			}
			if p := proj[filepath.Dir(files[0])]; p != "" {
				m.files = append(m.files, p)
			}
			out = append(out, m)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func (a *App) handleFound(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, map[string]any{"models": a.findModels(appFolders())})
}

// handleFoundAdd adds found models to the library; the files stay in place.
func (a *App) handleFoundAdd(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Paths []string `json:"paths"`
	}
	if err := decode(r, &req); err != nil {
		fail(w, 400, err)
		return
	}
	n := 0
	for _, m := range a.findModels(appFolders()) {
		if !m.Added && contains(req.Paths, m.Path) {
			ids, err := a.addFiles(m.files, "local")
			if err != nil {
				a.Log.Printf("adding %s: %v", m.Path, err)
			}
			n += len(ids)
		}
	}
	writeJSON(w, 200, map[string]int{"added": n})
}
