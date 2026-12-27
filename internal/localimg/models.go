package localimg

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"

	"ivme/internal/hf"
	"ivme/internal/hw"
)

// File is one part of a picture model. The name in the repository is found
// with a pattern, its size and checksum come from the repository itself.
type File struct {
	Flag    string // how sd-cli takes it
	Name    string // file name on this computer
	Repo    string
	Pattern *regexp.Regexp
}

// Model is a picture model Ivme can install.
type Model struct {
	ID      string
	Name    string
	Size    int64 // about, for the list
	Files   []File
	Steps   int
	Base    int    // pixels on a side of a square picture
	MinRAM  uint64 // below this it does not fit at all
	GoodGPU uint64 // from this much graphics memory it is quick
}

var (
	qwen = File{"--llm", "qwen3-4b-q4.gguf", "unsloth/Qwen3-4B-Instruct-2507-GGUF", regexp.MustCompile(`(?i)Q4_K_M\.gguf$`)}
	vae  = File{"--vae", "flux-ae.safetensors", "Comfy-Org/Z-Image-Turbo", regexp.MustCompile(`(^|/)vae/ae\.safetensors$`)}
)

const zImageRepo = "leejet/Z-Image-Turbo-GGUF"

// Models are the choices, lightest first.
var Models = []Model{
	{ID: "sd-turbo", Name: "SD Turbo", Size: 2_000_000_000, Steps: 4, Base: 512, MinRAM: 4 * hw.GiB, GoodGPU: 3 * hw.GiB, Files: []File{
		{"--model", "sd-turbo-q8.gguf", "Green-Sky/SD-Turbo-GGUF", regexp.MustCompile(`^sd_turbo-f16-q8_0\.gguf$`)}}},
	{ID: "z-image-q4", Name: "Z-Image Turbo", Size: 6_700_000_000, Steps: 8, Base: 1024, MinRAM: 7 * hw.GiB, GoodGPU: 3584 * hw.MiB, Files: []File{
		{"--diffusion-model", "z-image-turbo-q4.gguf", zImageRepo, regexp.MustCompile(`(?i)Q4_K\.gguf$`)}, qwen, vae}},
	{ID: "z-image-q8", Name: "Z-Image Turbo HD", Size: 9_500_000_000, Steps: 9, Base: 1024, MinRAM: 14 * hw.GiB, GoodGPU: 9 * hw.GiB, Files: []File{
		{"--diffusion-model", "z-image-turbo-q8.gguf", zImageRepo, regexp.MustCompile(`(?i)Q8_0\.gguf$`)}, qwen, vae}},
}

// ByID finds a model.
func ByID(id string) (Model, bool) {
	for _, m := range Models {
		if m.ID == id {
			return m, true
		}
	}
	return Model{}, false
}

// Fit says how a model runs here: "fast", "slow" (on the processor, takes
// minutes) or "no" (not enough memory).
func (m Model) Fit(p hw.Profile) string {
	switch {
	case p.RAMTotal > 0 && p.RAMTotal < m.MinRAM:
		return "no"
	case p.GPUMemory() >= m.GoodGPU:
		return "fast"
	}
	return "slow"
}

// Recommend is the best model that is quick here, or the lightest one.
func Recommend(p hw.Profile) string {
	best := Models[0].ID
	for _, m := range Models {
		if m.Fit(p) == "fast" {
			best = m.ID
		}
	}
	return best
}

// Locate returns the folder that holds every file of the model.
func (m Model) Locate(dirs []string) (string, bool) {
	for _, d := range dirs {
		ok := true
		for _, f := range m.Files {
			if st, err := os.Stat(filepath.Join(d, f.Name)); err != nil || st.IsDir() {
				ok = false
				break
			}
		}
		if ok {
			return d, true
		}
	}
	return "", false
}

// Remove deletes the model from dir, but keeps the parts another installed
// model needs.
func (m Model) Remove(dir string) error {
	keep := map[string]bool{}
	for _, o := range Models {
		if _, ok := o.Locate([]string{dir}); ok && o.ID != m.ID {
			for _, f := range o.Files {
				keep[f.Name] = true
			}
		}
	}
	for _, f := range m.Files {
		if !keep[f.Name] {
			if err := os.Remove(filepath.Join(dir, f.Name)); err != nil && !os.IsNotExist(err) {
				return err
			}
		}
	}
	return nil
}

// Remote is a file of a model as it is in its repository.
type Remote struct {
	Repo  string
	Local string // file name on this computer
	hf.File
}

// Resolve looks up the model's files on Hugging Face.
func (m Model) Resolve(ctx context.Context, c *hf.Client) ([]Remote, error) {
	lists := map[string][]hf.File{}
	var out []Remote
	for _, f := range m.Files {
		list, ok := lists[f.Repo]
		if !ok {
			var err error
			if list, err = c.List(ctx, f.Repo); err != nil {
				return nil, fmt.Errorf("%s: %w", f.Repo, err)
			}
			lists[f.Repo] = list
		}
		found := false
		for _, r := range list {
			if f.Pattern.MatchString(r.Path) {
				out = append(out, Remote{f.Repo, f.Name, r})
				found = true
				break
			}
		}
		if !found {
			return nil, errors.New(f.Repo + " no longer has the file Ivme needs")
		}
	}
	return out, nil
}

// size is the picture size in pixels for an aspect such as "16:9". Models
// want multiples of 16 (Z-Image) or 64 (Stable Diffusion).
func (m Model) size(aspect string, small bool) (w, h int) {
	if m.Base <= 512 {
		w, h = 512, 512
		switch aspect {
		case "3:2", "2:3":
			w, h = 576, 384
		case "16:9", "9:16":
			w, h = 704, 384
		}
	} else {
		w, h = 1024, 1024
		switch aspect {
		case "3:2", "2:3":
			w, h = 1248, 832
		case "16:9", "9:16":
			w, h = 1360, 768
		}
		if small {
			w, h = 768, 768
			switch aspect {
			case "3:2", "2:3":
				w, h = 960, 640
			case "16:9", "9:16":
				w, h = 1024, 576
			}
		}
	}
	if aspect == "2:3" || aspect == "9:16" {
		w, h = h, w
	}
	return w, h
}
