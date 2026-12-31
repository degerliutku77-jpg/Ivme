// Package engine installs and describes the llama.cpp inference server.
package engine

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"ivme/internal/download"
	"ivme/internal/hw"
	"ivme/internal/platform"
)

// DefaultAPI is the GitHub releases endpoint for llama.cpp.
const DefaultAPI = "https://api.github.com/repos/ggml-org/llama.cpp/releases?per_page=20"

// Asset is a release file.
type Asset struct {
	Name string `json:"name"`
	URL  string `json:"browser_download_url"`
	Size int64  `json:"size"`
	// Digest is "sha256:<hex>"; GitHub fills it in for release assets.
	Digest string `json:"digest"`
}

// SHA256 returns the asset's checksum, or "" when GitHub did not give one.
func (a Asset) SHA256() string {
	if h, ok := strings.CutPrefix(strings.ToLower(a.Digest), "sha256:"); ok && len(h) == 64 {
		return h
	}
	return ""
}

// Release is a GitHub release.
type Release struct {
	Tag        string    `json:"tag_name"`
	Draft      bool      `json:"draft"`
	Prerelease bool      `json:"prerelease"`
	Published  time.Time `json:"published_at"`
	Assets     []Asset   `json:"assets"`
}

// Installed describes the engine on disk.
type Installed struct {
	Tag       string    `json:"tag"`
	Backend   string    `json:"backend"`
	Server    string    `json:"server"` // relative to the engine folder
	Prefix    []string  `json:"prefix,omitempty"`
	Installed time.Time `json:"installed"`
}

// Engine manages the engine folder.
type Engine struct {
	dir      string
	mu       sync.Mutex
	cur      *Installed
	others   []Installed       // older engines kept for models the current one cannot run
	picks    map[string]string // model ID -> server of the engine that ran it, when not cur
	devices  []hw.GPU
	probed   bool
	probeErr string
}

// New loads the engine state from <data>/engine.
func New(dataDir string) *Engine {
	e := &Engine{dir: filepath.Join(dataDir, "engine")}
	os.MkdirAll(e.dir, 0o755)
	if b, err := os.ReadFile(filepath.Join(e.dir, "current.json")); err == nil {
		var in Installed
		if json.Unmarshal(b, &in) == nil && in.Server != "" {
			if _, err := os.Stat(filepath.Join(e.dir, filepath.FromSlash(in.Server))); err == nil {
				e.cur = &in
			}
		}
	}
	if e.cur != nil {
		files, _ := filepath.Glob(filepath.Join(e.dir, "*", infoFile))
		for _, f := range files {
			var in Installed
			b, err := os.ReadFile(f)
			if err != nil || json.Unmarshal(b, &in) != nil || in.Server == "" || in.Server == e.cur.Server {
				continue
			}
			if _, err := os.Stat(filepath.Join(e.dir, filepath.FromSlash(in.Server))); err == nil {
				e.others = append(e.others, in)
			}
		}
	}
	if b, err := os.ReadFile(filepath.Join(e.dir, "picks.json")); err == nil {
		json.Unmarshal(b, &e.picks)
	}
	return e
}

// infoFile describes an engine inside its own folder.
const infoFile = "ivme-engine.json"

func (e *Engine) folder(in Installed) string {
	top, _, _ := strings.Cut(in.Server, "/")
	return top
}

// For lists the installed engines in the order they should try a model: the
// one that ran it last time, the current one, then the older one.
func (e *Engine) For(modelID string) []Installed {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.cur == nil {
		return nil
	}
	all := append([]Installed{*e.cur}, e.others...)
	for i, in := range all {
		if i > 0 && in.Server == e.picks[modelID] {
			all = append(append([]Installed{in}, all[:i]...), all[i+1:]...)
			break
		}
	}
	return all
}

// Remember notes which engine runs a model.
func (e *Engine) Remember(modelID string, in Installed) {
	e.mu.Lock()
	defer e.mu.Unlock()
	pick := in.Server
	if e.cur != nil && pick == e.cur.Server {
		pick = ""
	}
	if e.picks[modelID] == pick {
		return
	}
	if e.picks == nil {
		e.picks = map[string]string{}
	}
	if pick == "" {
		delete(e.picks, modelID)
	} else {
		e.picks[modelID] = pick
	}
	e.savePicks()
}

func (e *Engine) savePicks() {
	b, _ := json.MarshalIndent(e.picks, "", "  ")
	os.WriteFile(filepath.Join(e.dir, "picks.json"), b, 0o644)
}

// Exe is where the server of an installed engine is.
func (e *Engine) Exe(in Installed) string { return filepath.Join(e.dir, filepath.FromSlash(in.Server)) }

var unfitRe = regexp.MustCompile(`(?i)unknown (model )?architecture|unknown pre-tokenizer|unknown projector|unsupported|not supported|unknown argument|invalid argument|error loading model|missing tensor|wrong number of tensors|GGML_ASSERT|exited while loading \(`)
var memoryRe = regexp.MustCompile(`(?i)allocate|out of memory|OutOfDeviceMemory|OutOfHostMemory|cudaMalloc|failed to open|no such file`)

// Unfit reports whether an engine message means that this engine cannot run
// the model and another version might. Lack of memory is not such a case.
func Unfit(msg string) bool {
	return unfitRe.MatchString(msg) && !memoryRe.MatchString(msg) && !DriverFailed(msg)
}

// Dir is the engine folder.
func (e *Engine) Dir() string { return e.dir }

// Current returns the installed engine.
func (e *Engine) Current() (Installed, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.cur == nil {
		return Installed{}, false
	}
	return *e.cur, true
}

// Command returns the server executable, the arguments that must come first
// and the working directory.
func (e *Engine) Command() (exe string, prefix []string, dir string, ok bool) {
	in, ok := e.Current()
	if !ok {
		return "", nil, "", false
	}
	exe = filepath.Join(e.dir, filepath.FromSlash(in.Server))
	return exe, in.Prefix, filepath.Dir(exe), true
}

// Devices returns the accelerators the engine can see (cached).
func (e *Engine) Devices(ctx context.Context) ([]hw.GPU, error) {
	e.mu.Lock()
	if e.probed {
		d, msg := e.devices, e.probeErr
		e.mu.Unlock()
		if msg != "" {
			return d, errors.New(msg)
		}
		return d, nil
	}
	e.mu.Unlock()
	exe, prefix, dir, ok := e.Command()
	if !ok {
		return nil, errors.New("engine not installed")
	}
	ctx, cancel := context.WithTimeout(ctx, 40*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, append(append([]string{}, prefix...), "--list-devices")...)
	cmd.Dir = dir
	cmd.Env = LibraryEnv(dir)
	platform.HideWindow(cmd)
	out, err := cmd.CombinedOutput()
	devs := hw.ParseListDevices(string(out))
	e.mu.Lock()
	e.devices, e.probed = devs, true
	if err != nil && len(devs) == 0 {
		e.probeErr = strings.TrimSpace(lastLines(string(out), 3))
		if e.probeErr == "" {
			e.probeErr = err.Error()
		}
	}
	msg := e.probeErr
	e.mu.Unlock()
	if msg != "" {
		return devs, errors.New(msg)
	}
	return devs, nil
}

// ResetDevices forgets the cached device list.
func (e *Engine) ResetDevices() {
	e.mu.Lock()
	e.probed, e.devices, e.probeErr = false, nil, ""
	e.mu.Unlock()
}

// NoGPU are the environment variables that hide the graphics card from the
// engine. Asking for zero layers on the card is not enough: the engine still
// starts the driver for large batches, and a broken driver ends it.
// The comma is a list without entries; Windows drops empty variables.
var NoGPU = []string{"GGML_VK_VISIBLE_DEVICES=,", "CUDA_VISIBLE_DEVICES=-1"}

// BasicGPU turns off the newer features of the card, which some graphics
// drivers offer but cannot run.
var BasicGPU = []string{"GGML_VK_DISABLE_F16=1", "GGML_VK_DISABLE_COOPMAT=1", "GGML_VK_DISABLE_COOPMAT2=1",
	"GGML_VK_DISABLE_INTEGER_DOT_PRODUCT=1", "GGML_VK_DISABLE_BFLOAT16=1", "GGML_VK_DISABLE_DOT2=1"}

var driverRe = regexp.MustCompile(`(?i)shader module creation|pipeline creation failed|createComputePipeline|ErrorInitializationFailed|ErrorDeviceLost|ErrorIncompatibleDriver|ErrorInvalidShader|ErrorFeatureNotPresent|ErrorExtensionNotPresent|ErrorUnknown`)

// DriverFailed reports whether an engine message means that the graphics
// driver broke, not that something was too big for the card.
func DriverFailed(msg string) bool { return driverRe.MatchString(msg) }

// LibraryEnv lets the server find the shared libraries shipped next to it.
func LibraryEnv(dir string) []string {
	env := os.Environ()
	switch runtime.GOOS {
	case "linux", "freebsd":
		env = append(env, "LD_LIBRARY_PATH="+dir+string(os.PathListSeparator)+os.Getenv("LD_LIBRARY_PATH"))
	case "darwin":
		env = append(env, "DYLD_LIBRARY_PATH="+dir)
	}
	return env
}

// FetchReleases reads the release list from GitHub (or a compatible mirror).
func FetchReleases(ctx context.Context, client *http.Client, api string) ([]Release, error) {
	if api == "" {
		api = DefaultAPI
	}
	req, err := http.NewRequestWithContext(ctx, "GET", api, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "ivme")
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("github: %s", resp.Status)
	}
	var rels []Release
	if err := json.NewDecoder(resp.Body).Decode(&rels); err != nil {
		return nil, err
	}
	return rels, nil
}

// Backends lists what can be installed on this OS.
func Backends(goos, goarch string) []string {
	switch {
	case goos == "windows" && goarch == "amd64":
		return []string{"vulkan", "cuda", "cpu"}
	case goos == "windows":
		return []string{"vulkan", "cpu"} // Snapdragon laptops: Vulkan falls back to the CPU build
	case goos == "linux" && goarch == "amd64":
		return []string{"vulkan", "cpu"}
	case goos == "linux":
		return []string{"cpu", "vulkan"}
	case goos == "darwin":
		return []string{"metal"}
	}
	return []string{"cpu"}
}

// ResolveBackend turns "auto" into a concrete backend.
func ResolveBackend(setting, goos, goarch string) string {
	all := Backends(goos, goarch)
	for _, b := range all {
		if b == setting {
			return b
		}
	}
	return all[0] // Vulkan works on NVIDIA, AMD and Intel and falls back to the CPU.
}

func assetPatterns(goos, goarch, backend string) []*regexp.Regexp {
	arch := map[string]string{"amd64": "x64", "arm64": "arm64"}[goarch]
	if arch == "" {
		arch = goarch
	}
	ext := `\.(zip|tar\.gz)$`
	var p []string
	switch goos {
	case "windows":
		switch backend {
		case "cuda":
			// CUDA 12 still supports older cards (GTX 10 series); CUDA 13 dropped them.
			p = []string{`-bin-win-cuda-12\.\d+-` + arch + ext}
		case "cpu":
			p = []string{`-bin-win-cpu-` + arch + ext}
		default:
			p = []string{`-bin-win-vulkan-` + arch + ext, `-bin-win-cpu-` + arch + ext}
		}
	case "linux":
		if backend == "vulkan" {
			p = []string{`-bin-ubuntu-vulkan-` + arch + ext}
		}
		p = append(p, `-bin-ubuntu-`+arch+ext)
	case "darwin":
		p = []string{`-bin-macos-` + arch + ext}
	}
	out := make([]*regexp.Regexp, 0, len(p))
	for _, s := range p {
		out = append(out, regexp.MustCompile(`^llama-[^/]*`+s))
	}
	return out
}

var cudartRe = regexp.MustCompile(`^cudart-llama-bin-win-cuda-(12\.\d+)-x64\.zip$`)

// Pick chooses the newest release with a build for this platform.
func Pick(rels []Release, goos, goarch, backend string) (Release, []Asset, error) {
	sort.SliceStable(rels, func(i, j int) bool { return rels[i].Published.After(rels[j].Published) })
	pats := assetPatterns(goos, goarch, backend)
	for _, pat := range pats {
		for _, r := range rels {
			if r.Draft || strings.Contains(strings.ToLower(r.Tag), "rc") {
				continue
			}
			for _, a := range r.Assets {
				if !pat.MatchString(a.Name) {
					continue
				}
				assets := []Asset{a}
				if backend == "cuda" {
					ver := regexp.MustCompile(`cuda-(12\.\d+)`).FindStringSubmatch(a.Name)
					var rt *Asset
					for i := range r.Assets {
						if m := cudartRe.FindStringSubmatch(r.Assets[i].Name); m != nil && ver != nil && m[1] == ver[1] {
							rt = &r.Assets[i]
						}
					}
					if rt == nil {
						continue
					}
					assets = append(assets, *rt)
				}
				return r, assets, nil
			}
		}
	}
	return Release{}, nil, fmt.Errorf("no llama.cpp build for %s/%s (%s)", goos, goarch, backend)
}

// InstallJob builds a download job that installs the given release.
// When it finishes, the new engine becomes current and older ones are removed.
func (e *Engine) InstallJob(rel Release, assets []Asset, backend string) *download.Job {
	folder := safeName(rel.Tag + "-" + backend)
	target := filepath.Join(e.dir, folder)
	staging := filepath.Join(e.dir, "downloads")
	var tasks []download.Task
	for _, a := range assets {
		tasks = append(tasks, download.Task{URL: a.URL, Dest: filepath.Join(staging, a.Name), Size: a.Size, SHA256: a.SHA256()})
	}
	return &download.Job{
		Title: "llama.cpp " + rel.Tag + " (" + backend + ")",
		Kind:  "engine",
		Meta:  map[string]string{"tag": rel.Tag, "backend": backend},
		Tasks: tasks,
		OnDone: func(j *download.Job) error {
			os.RemoveAll(target)
			for _, t := range j.Tasks {
				if err := Extract(t.Dest, target); err != nil {
					return fmt.Errorf("extracting %s: %w", filepath.Base(t.Dest), err)
				}
			}
			server, prefix, err := FindServer(target)
			if err != nil {
				return err
			}
			relPath, _ := filepath.Rel(e.dir, server)
			in := Installed{Tag: releaseTag(j), Backend: backend, Server: filepath.ToSlash(relPath), Prefix: prefix, Installed: time.Now()}
			b, _ := json.MarshalIndent(in, "", "  ")
			os.WriteFile(filepath.Join(target, infoFile), b, 0o644)
			if err := os.WriteFile(filepath.Join(e.dir, "current.json"), b, 0o644); err != nil {
				return err
			}
			e.mu.Lock()
			// The engine used until now stays: should the new one fail with
			// a model, the old one still runs it.
			prev := ""
			e.others = nil
			if old := e.cur; old != nil && e.folder(*old) != folder {
				prev = e.folder(*old)
				e.others = []Installed{*old}
				b, _ := json.MarshalIndent(old, "", "  ")
				os.WriteFile(filepath.Join(e.dir, prev, infoFile), b, 0o644)
			}
			e.picks = nil // every model gets to try the new engine
			e.savePicks()
			e.cur = &in
			e.probed, e.devices, e.probeErr = false, nil, ""
			e.mu.Unlock()
			os.RemoveAll(staging)
			e.removeOthers(folder, prev)
			return nil
		},
		OnCancel: func(*download.Job) { os.RemoveAll(staging) },
	}
}

func releaseTag(j *download.Job) string { return j.Meta["tag"] }

func (e *Engine) removeOthers(keep, prev string) {
	entries, _ := os.ReadDir(e.dir)
	for _, en := range entries {
		if en.IsDir() && en.Name() != keep && en.Name() != prev && en.Name() != "downloads" {
			os.RemoveAll(filepath.Join(e.dir, en.Name()))
		}
	}
}

func safeName(s string) string {
	return regexp.MustCompile(`[^A-Za-z0-9._-]+`).ReplaceAllString(s, "-")
}

// FindServer locates llama-server (or the unified "llama serve") in dir.
func FindServer(dir string) (string, []string, error) {
	var server, unified string
	filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		switch strings.ToLower(d.Name()) {
		case "llama-server", "llama-server.exe":
			if server == "" {
				server = p
			}
		case "llama", "llama.exe":
			if unified == "" {
				unified = p
			}
		}
		return nil
	})
	if server != "" {
		return server, nil, nil
	}
	if unified != "" {
		return unified, []string{"serve"}, nil
	}
	return "", nil, errors.New("the engine package does not contain llama-server")
}

// Extract unpacks a .zip or .tar.gz archive into dest.
func Extract(archive, dest string) error {
	if err := os.MkdirAll(dest, 0o755); err != nil {
		return err
	}
	lower := strings.ToLower(archive)
	switch {
	case strings.HasSuffix(lower, ".zip"):
		return extractZip(archive, dest)
	case strings.HasSuffix(lower, ".tar.gz"), strings.HasSuffix(lower, ".tgz"):
		return extractTarGz(archive, dest)
	}
	return fmt.Errorf("unknown archive type: %s", filepath.Base(archive))
}

func within(dest, name string) (string, error) {
	p := filepath.Join(dest, filepath.FromSlash(name))
	if p != dest && !strings.HasPrefix(p, filepath.Clean(dest)+string(filepath.Separator)) {
		return "", fmt.Errorf("unsafe path in archive: %s", name)
	}
	return p, nil
}

func extractZip(archive, dest string) error {
	zr, err := zip.OpenReader(archive)
	if err != nil {
		return err
	}
	defer zr.Close()
	for _, f := range zr.File {
		p, err := within(dest, f.Name)
		if err != nil {
			return err
		}
		if f.FileInfo().IsDir() {
			os.MkdirAll(p, 0o755)
			continue
		}
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return err
		}
		rc, err := f.Open()
		if err != nil {
			return err
		}
		mode := f.Mode().Perm() | 0o644
		if runtime.GOOS != "windows" {
			mode |= 0o755 // zip from Windows runners loses the executable bit
		}
		out, err := os.OpenFile(p, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
		if err != nil {
			rc.Close()
			return err
		}
		_, err = io.Copy(out, rc)
		rc.Close()
		if cerr := out.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func extractTarGz(archive, dest string) error {
	f, err := os.Open(archive)
	if err != nil {
		return err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		p, err := within(dest, h.Name)
		if err != nil {
			return err
		}
		switch h.Typeflag {
		case tar.TypeDir:
			os.MkdirAll(p, 0o755)
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				return err
			}
			out, err := os.OpenFile(p, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, os.FileMode(h.Mode)&0o777|0o644)
			if err != nil {
				return err
			}
			_, err = io.Copy(out, tr)
			if cerr := out.Close(); err == nil {
				err = cerr
			}
			if err != nil {
				return err
			}
		case tar.TypeSymlink:
			if filepath.IsAbs(h.Linkname) || strings.Contains(h.Linkname, "..") {
				continue // only keep simple sibling links such as libllama.so -> libllama.so.0
			}
			os.MkdirAll(filepath.Dir(p), 0o755)
			os.Remove(p)
			if err := os.Symlink(h.Linkname, p); err != nil && runtime.GOOS != "windows" {
				return err
			}
		}
	}
}

func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}
