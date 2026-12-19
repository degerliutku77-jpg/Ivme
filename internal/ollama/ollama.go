// Package ollama finds models downloaded by Ollama so they can be used
// without downloading them again. Ollama stores plain GGUF files as blobs.
package ollama

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"

	"ivme/internal/gguf"
)

// Found is one Ollama model.
type Found struct {
	ID        string `json:"id"`   // library id Ivme will use
	Name      string `json:"name"` // e.g. qwen3:4b
	Model     string `json:"model"`
	Projector string `json:"projector,omitempty"`
	Size      int64  `json:"size"`
	Root      string `json:"root"` // the models folder it came from
}

type manifest struct {
	Layers []struct {
		MediaType string `json:"mediaType"`
		Digest    string `json:"digest"`
		Size      int64  `json:"size"`
	} `json:"layers"`
}

// Candidates lists folders where Ollama models usually live.
func Candidates(extra []string) []string {
	var dirs []string
	add := func(p string) {
		if p != "" {
			dirs = append(dirs, p)
		}
	}
	add(os.Getenv("OLLAMA_MODELS"))
	if h, err := os.UserHomeDir(); err == nil {
		add(filepath.Join(h, ".ollama", "models"))
	}
	for _, e := range extra {
		add(e)
	}
	switch runtime.GOOS {
	case "windows":
		for c := 'C'; c <= 'Z'; c++ {
			root := string(c) + `:\`
			if _, err := os.Stat(root); err != nil {
				continue
			}
			for _, sub := range []string{`Ollama\models`, `ollama\models`, `.ollama\models`, `AI\Ollama\models`} {
				add(root + sub)
			}
		}
	case "linux":
		add("/usr/share/ollama/.ollama/models")
		add("/var/lib/ollama/.ollama/models")
		for _, pat := range []string{"/media/*/*", "/run/media/*/*", "/mnt/*"} {
			mounts, _ := filepath.Glob(pat)
			for _, m := range mounts {
				add(filepath.Join(m, "Ollama", "models"))
				add(filepath.Join(m, "ollama", "models"))
			}
		}
	case "darwin":
		vols, _ := filepath.Glob("/Volumes/*")
		for _, v := range vols {
			add(filepath.Join(v, "Ollama", "models"))
		}
	}
	return uniqueExisting(dirs)
}

func uniqueExisting(dirs []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, d := range dirs {
		abs, err := filepath.Abs(d)
		if err != nil {
			continue
		}
		key := abs
		if runtime.GOOS == "windows" {
			key = strings.ToLower(abs)
		}
		if seen[key] {
			continue
		}
		seen[key] = true
		if fi, err := os.Stat(filepath.Join(abs, "manifests")); err == nil && fi.IsDir() {
			out = append(out, abs)
		}
	}
	return out
}

// Scan reads every manifest under the given models folders.
func Scan(roots []string) []Found {
	var out []Found
	for _, root := range roots {
		mdir := filepath.Join(root, "manifests")
		filepath.WalkDir(mdir, func(p string, d os.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return nil
			}
			rel, err := filepath.Rel(mdir, p)
			if err != nil {
				return nil
			}
			parts := strings.Split(filepath.ToSlash(rel), "/")
			if len(parts) < 3 {
				return nil
			}
			b, err := os.ReadFile(p)
			if err != nil || len(b) > 1<<20 {
				return nil
			}
			var m manifest
			if json.Unmarshal(b, &m) != nil {
				return nil
			}
			f := Found{Name: displayName(parts), Root: root}
			for _, l := range m.Layers {
				blob := filepath.Join(root, "blobs", strings.Replace(l.Digest, ":", "-", 1))
				switch l.MediaType {
				case "application/vnd.ollama.image.model":
					f.Model, f.Size = blob, l.Size
				case "application/vnd.ollama.image.projector":
					f.Projector = blob
				}
			}
			if f.Model == "" || !gguf.IsGGUF(f.Model) {
				return nil // cloud models and non-GGUF layers are skipped
			}
			if f.Projector != "" && !gguf.IsGGUF(f.Projector) {
				f.Projector = ""
			}
			f.ID = "ollama/" + strings.ToLower(f.Name)
			out = append(out, f)
			return nil
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return dedupe(out)
}

func displayName(parts []string) string {
	tag := parts[len(parts)-1]
	repo := parts[:len(parts)-1]
	host := repo[0]
	name := strings.Join(repo[1:], "/")
	if host == "registry.ollama.ai" && strings.HasPrefix(name, "library/") {
		name = strings.TrimPrefix(name, "library/")
	} else if host != "registry.ollama.ai" {
		name = host + "/" + name
	}
	return name + ":" + tag
}

func dedupe(in []Found) []Found {
	seen := map[string]bool{}
	var out []Found
	for _, f := range in {
		if seen[f.Model] {
			continue
		}
		seen[f.Model] = true
		out = append(out, f)
	}
	return out
}
