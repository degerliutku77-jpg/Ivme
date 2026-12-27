// Package localimg makes pictures on this computer, without internet, with
// stable-diffusion.cpp.
package localimg

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"ivme/internal/download"
	"ivme/internal/engine"
)

const (
	// DefaultAPI lists the stable-diffusion.cpp releases.
	DefaultAPI = "https://api.github.com/repos/leejet/stable-diffusion.cpp/releases?per_page=10"
	// DefaultReleases is the web page behind it, for when the API refuses.
	DefaultReleases = "https://github.com/leejet/stable-diffusion.cpp/releases"
)

// Installed describes the picture engine on disk.
type Installed struct {
	Tag     string `json:"tag"`
	Backend string `json:"backend"`
	Program string `json:"program"` // relative to the engine folder
}

// Engine manages <data>/image-engine. It has its own folder because the
// chat engine clears everything else out of its own.
type Engine struct {
	dir string
	mu  sync.Mutex
	cur *Installed

	run runState
}

// New loads the state of the picture engine.
func New(dataDir string) *Engine {
	e := &Engine{dir: filepath.Join(dataDir, "image-engine")}
	if b, err := os.ReadFile(filepath.Join(e.dir, "current.json")); err == nil {
		var in Installed
		if json.Unmarshal(b, &in) == nil && in.Program != "" && filepath.IsLocal(filepath.FromSlash(in.Program)) {
			if _, err := os.Stat(filepath.Join(e.dir, filepath.FromSlash(in.Program))); err == nil {
				e.cur = &in
			}
		}
	}
	return e
}

// Current returns the installed engine.
func (e *Engine) Current() (Installed, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.cur == nil {
		return Installed{}, false
	}
	return *e.cur, true
}

// Supported reports whether stable-diffusion.cpp publishes a build for this
// kind of computer.
func Supported(goos, goarch string) bool { return len(patterns(goos, goarch, "")) > 0 }

// patterns are the release files that run here, best first.
func patterns(goos, goarch, backend string) []*regexp.Regexp {
	var p []string
	switch {
	case goos == "windows": // ARM laptops run the x64 build through Windows' own emulation
		switch {
		case backend == "cuda" && goarch == "amd64":
			p = []string{`win-cuda12-x64`, `win-vulkan-x64`}
		case backend != "cpu" && goarch == "amd64":
			p = []string{`win-vulkan-x64`}
		}
		p = append(p, `win-cpu-x64`)
	case goos == "linux" && goarch == "amd64":
		if backend != "cpu" {
			p = []string{`Linux-Ubuntu-[\d.]+-x86_64-vulkan`}
		}
		p = append(p, `Linux-Ubuntu-[\d.]+-x86_64`)
	case goos == "darwin" && goarch == "arm64":
		p = []string{`Darwin-macOS-[\d.]+-arm64`}
	}
	out := make([]*regexp.Regexp, 0, len(p))
	for _, s := range p {
		out = append(out, regexp.MustCompile(`^sd-.+-bin-`+s+`\.zip$`))
	}
	return out
}

const cudaRuntime = "cudart-sd-bin-win-cu12-x64.zip"

// Pick chooses the newest release with a build for this computer.
func Pick(rels []engine.Release, goos, goarch, backend string) (engine.Release, []engine.Asset, error) {
	sort.SliceStable(rels, func(i, j int) bool { return rels[i].Published.After(rels[j].Published) })
	for _, pat := range patterns(goos, goarch, backend) {
		for _, r := range rels {
			if r.Draft {
				continue
			}
			var build, cudart *engine.Asset
			for i, a := range r.Assets {
				if pat.MatchString(a.Name) {
					build = &r.Assets[i]
				}
				if a.Name == cudaRuntime {
					cudart = &r.Assets[i]
				}
			}
			if build == nil {
				continue
			}
			if !strings.Contains(build.Name, "cuda") {
				return r, []engine.Asset{*build}, nil
			}
			if cudart != nil {
				return r, []engine.Asset{*build, *cudart}, nil
			}
		}
	}
	return engine.Release{}, nil, fmt.Errorf("stable-diffusion.cpp has no build for %s/%s", goos, goarch)
}

// guessNames lists the files a release should have, for when only its tag
// ("master-<number>-<commit>") is known.
func guessNames(tag, goos, goarch, backend string) []string {
	i := strings.LastIndex(tag, "-")
	branch, _, ok := strings.Cut(tag, "-")
	if i < 0 || !ok {
		return nil
	}
	pre := "sd-" + branch + "-" + tag[i+1:] + "-bin-"
	switch {
	case goos == "windows" && goarch == "amd64" && backend == "cuda":
		return []string{pre + "win-cuda12-x64.zip", cudaRuntime, pre + "win-vulkan-x64.zip"}
	case goos == "windows" && goarch == "amd64" && backend != "cpu":
		return []string{pre + "win-vulkan-x64.zip", pre + "win-cpu-x64.zip"}
	case goos == "windows":
		return []string{pre + "win-cpu-x64.zip"}
	case goos == "linux" && goarch == "amd64":
		return []string{pre + "Linux-Ubuntu-24.04-x86_64-vulkan.zip", pre + "Linux-Ubuntu-24.04-x86_64.zip"}
	}
	return nil // the macOS version in the name cannot be guessed
}

// Find looks up the newest release for this computer.
func Find(ctx context.Context, client *http.Client, api, releases, backend string) (engine.Release, []engine.Asset, error) {
	if !Supported(runtime.GOOS, runtime.GOARCH) {
		return Pick(nil, runtime.GOOS, runtime.GOARCH, backend)
	}
	if api == "" {
		api = DefaultAPI
	}
	if releases == "" {
		releases = DefaultReleases
	}
	rels, err := engine.FetchReleases(ctx, client, api)
	if err != nil {
		// The API is often rate limited; the download pages are not.
		rel, ferr := engine.LatestNamed(ctx, client, releases, func(tag string) []string {
			return guessNames(tag, runtime.GOOS, runtime.GOARCH, backend)
		})
		if ferr != nil {
			return engine.Release{}, nil, fmt.Errorf("could not reach GitHub: %w; %v", err, ferr)
		}
		rels = []engine.Release{rel}
	}
	return Pick(rels, runtime.GOOS, runtime.GOARCH, backend)
}

// InstallJob downloads a release and makes it the current engine.
func (e *Engine) InstallJob(rel engine.Release, assets []engine.Asset) *download.Job {
	folder := regexp.MustCompile(`[^A-Za-z0-9._-]+`).ReplaceAllString(strings.TrimSuffix(assets[0].Name, ".zip"), "-")
	target := filepath.Join(e.dir, folder)
	staging := filepath.Join(e.dir, "downloads")
	backend := "cpu"
	for _, b := range []string{"vulkan", "cuda"} {
		if strings.Contains(assets[0].Name, b) {
			backend = b
		}
	}
	if runtime.GOOS == "darwin" {
		backend = "metal"
	}
	var tasks []download.Task
	for _, a := range assets {
		tasks = append(tasks, download.Task{URL: a.URL, Dest: filepath.Join(staging, filepath.Base(a.Name)), Size: a.Size, SHA256: a.SHA256()})
	}
	return &download.Job{
		Title: "stable-diffusion.cpp (" + backend + ")",
		Kind:  "image-engine",
		Meta:  map[string]string{"tag": rel.Tag, "backend": backend},
		Tasks: tasks,
		OnDone: func(j *download.Job) error {
			// Windows cannot replace a program that is running.
			e.run.mu.Lock()
			defer e.run.mu.Unlock()
			os.RemoveAll(target)
			for _, t := range j.Tasks {
				if err := engine.Extract(t.Dest, target); err != nil {
					return fmt.Errorf("extracting %s: %w", filepath.Base(t.Dest), err)
				}
			}
			prog, err := findProgram(target)
			if err != nil {
				return err
			}
			// The graphics card's runtime comes in a folder of its own.
			if err := flatten(filepath.Join(target, "cudart"), filepath.Dir(prog)); err != nil {
				return err
			}
			rp, _ := filepath.Rel(e.dir, prog)
			in := Installed{Tag: rel.Tag, Backend: backend, Program: filepath.ToSlash(rp)}
			b, _ := json.MarshalIndent(in, "", "  ")
			if err := os.WriteFile(filepath.Join(e.dir, "current.json"), b, 0o644); err != nil {
				return err
			}
			e.mu.Lock()
			e.cur = &in
			e.mu.Unlock()
			entries, _ := os.ReadDir(e.dir)
			for _, en := range entries {
				if en.IsDir() && en.Name() != folder {
					os.RemoveAll(filepath.Join(e.dir, en.Name()))
				}
			}
			return nil
		},
		OnCancel: func(*download.Job) { os.RemoveAll(staging) },
	}
}

func findProgram(dir string) (string, error) {
	var found string
	filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() && found == "" && (d.Name() == "sd-cli" || strings.EqualFold(d.Name(), "sd-cli.exe")) {
			found = p
		}
		return nil
	})
	if found == "" {
		return "", errors.New("the package does not contain sd-cli")
	}
	return found, nil
}

func flatten(from, to string) error {
	entries, err := os.ReadDir(from)
	if err != nil {
		return nil // no such folder: nothing to do
	}
	for _, en := range entries {
		if err := os.Rename(filepath.Join(from, en.Name()), filepath.Join(to, en.Name())); err != nil {
			return err
		}
	}
	return os.Remove(from)
}

// waitDelay is how long a stopped program may take to let go of its output.
const waitDelay = 5 * time.Second
