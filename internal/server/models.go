package server

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"time"

	"ivme/internal/catalog"
	"ivme/internal/download"
	"ivme/internal/engine"
	"ivme/internal/gguf"
	"ivme/internal/hf"
	"ivme/internal/hw"
	"ivme/internal/library"
	"ivme/internal/ollama"
	"ivme/internal/runner"
)

// QuantView is a downloadable variant with its verdict for this machine.
type QuantView struct {
	Tag   string      `json:"tag"`
	Size  int64       `json:"size"`
	Files int         `json:"files"`
	Fit   catalog.Fit `json:"fit"`
}

// RepoView describes a Hugging Face repository for the download dialog.
type RepoView struct {
	Repo      string      `json:"repo"`
	CatalogID string      `json:"catalogId,omitempty"`
	Name      string      `json:"name"`
	Quants    []QuantView `json:"quants"`
	MMProj    []hf.File   `json:"mmproj"`
	Suggested string      `json:"suggested"`
}

// DescribeRepo lists the variants of repo and grades them.
func (a *App) DescribeRepo(ctx context.Context, repo string) (RepoView, error) {
	r, err := a.HFRepo(ctx, repo)
	if err != nil {
		return RepoView{}, err
	}
	v := RepoView{Repo: repo, MMProj: r.MMProj, Name: niceRepoName(repo)}
	cm, inCatalog := a.Catalog().FindRepo(repo)
	if inCatalog {
		v.CatalogID, v.Name = cm.ID, cm.Name
	}
	p := a.Profile(false)
	var fits []catalog.QuantFit
	for _, q := range r.Quants {
		moe, params, active := false, sizeToParams(q.Size, q.Tag), 0.0
		var diskOnly uint64
		if inCatalog {
			moe, params, active = cm.MoE, cm.Params, cm.Active
			for _, cq := range cm.Quants {
				if strings.EqualFold(cq.Q, q.Tag) {
					diskOnly = uint64(cq.DiskOnly * 1e9)
				}
			}
		}
		if active == 0 {
			active = params
		}
		fit := catalog.Estimate(p, uint64(q.Size), diskOnly, moe, params, active, a.fitOptions())
		v.Quants = append(v.Quants, QuantView{Tag: q.Tag, Size: q.Size, Files: len(q.Files), Fit: fit})
		fits = append(fits, catalog.QuantFit{Quant: catalog.Quant{Q: q.Tag, SizeGB: float64(q.Size) / 1e9}, Fit: fit})
	}
	v.Suggested = suggest(fits)
	if inCatalog {
		// Prefer the catalog's tested variants when they grade equally well.
		rated := catalog.Rate(catalog.Catalog{Models: []catalog.Model{cm}}, p, a.fitOptions())
		if len(rated) == 1 && rated[0].Best != "" {
			if _, ok := r.Pick(rated[0].Best); ok {
				for _, q := range v.Quants {
					if strings.EqualFold(q.Tag, rated[0].Best) && catalog.Rank(q.Fit.Level) <= rankOf(v, v.Suggested) {
						v.Suggested = q.Tag
					}
				}
			}
		}
	}
	return v, nil
}

func rankOf(v RepoView, tag string) int {
	for _, q := range v.Quants {
		if q.Tag == tag {
			return catalog.Rank(q.Fit.Level)
		}
	}
	return 9
}

func suggest(fits []catalog.QuantFit) string {
	best, bestRank := "", 99
	var bestSize float64
	for _, f := range fits {
		r := catalog.Rank(f.Fit.Level)
		switch {
		case r < bestRank:
			best, bestRank, bestSize = f.Q, r, f.SizeGB
		case r == bestRank && r <= 1 && f.SizeGB > bestSize && !strings.Contains(f.Q, "F16") && f.Q != "F32":
			best, bestSize = f.Q, f.SizeGB
		case r == bestRank && r > 1 && f.SizeGB < bestSize:
			best, bestSize = f.Q, f.SizeGB
		}
	}
	return best
}

// sizeToParams guesses the parameter count (billions) from a file size and quant.
func sizeToParams(size int64, tag string) float64 {
	bits := 4.8
	t := strings.ToUpper(tag)
	switch {
	case strings.Contains(t, "IQ1"):
		bits = 1.8
	case strings.Contains(t, "IQ2") || strings.Contains(t, "Q2"):
		bits = 2.6
	case strings.Contains(t, "IQ3") || strings.Contains(t, "Q3"):
		bits = 3.6
	case strings.Contains(t, "Q5"):
		bits = 5.7
	case strings.Contains(t, "Q6"):
		bits = 6.6
	case strings.Contains(t, "Q8"):
		bits = 8.5
	case strings.Contains(t, "F16"):
		bits = 16
	case t == "F32":
		bits = 32
	}
	return float64(size) * 8 / bits / 1e9
}

func niceRepoName(repo string) string {
	name := path.Base(repo)
	name = regexp.MustCompile(`(?i)[-_.]gguf$`).ReplaceAllString(name, "")
	return name
}

// PullRequest asks for a model download.
type PullRequest struct {
	Repo      string `json:"repo"`
	Quant     string `json:"quant"`
	CatalogID string `json:"catalogId"`
	Vision    bool   `json:"vision"`
}

// Pull queues the download of one variant (and the engine if missing).
func (a *App) Pull(ctx context.Context, req PullRequest) (jobID, modelID string, err error) {
	if req.CatalogID != "" && req.Repo == "" {
		cm, ok := a.Catalog().Find(req.CatalogID)
		if !ok {
			return "", "", fmt.Errorf("unknown model %q", req.CatalogID)
		}
		req.Repo = cm.Repo
	}
	repo, quantFromName, err := hf.NormalizeRepo(req.Repo)
	if err != nil {
		return "", "", err
	}
	if req.Quant == "" {
		req.Quant = quantFromName
	}
	if req.Quant == "" {
		v, err := a.DescribeRepo(ctx, repo)
		if err != nil {
			return "", "", err
		}
		req.Quant = v.Suggested
	}
	r, err := a.HFRepo(ctx, repo)
	if err != nil {
		return "", "", err
	}
	q, ok := r.Pick(req.Quant)
	if !ok {
		var tags []string
		for _, x := range r.Quants {
			tags = append(tags, x.Tag)
		}
		return "", "", fmt.Errorf("%s has no %s variant (available: %s)", repo, req.Quant, strings.Join(tags, ", "))
	}
	cm, inCatalog := a.Catalog().FindRepo(repo)
	base, name, source := library.Slug(niceRepoName(repo)), niceRepoName(repo), "hf"
	if inCatalog {
		base, name, source = cm.ID, cm.Name, "catalog"
	}
	modelID = base + ":" + strings.ToLower(q.Tag)
	// A model whose files are gone is downloaded again.
	if m, exists := a.Lib.Get(modelID); exists && m.ID == modelID && m.Complete() {
		return "", modelID, fmt.Errorf("%s · %s is already installed", name, q.Tag)
	}
	for _, s := range a.DL.List() {
		if s.Meta["modelId"] != modelID {
			continue
		}
		switch s.State {
		case download.Paused, download.Failed:
			a.DL.Resume(s.ID) // same files, continue where it stopped
			return s.ID, modelID, nil
		case download.Queued, download.Running:
			return s.ID, modelID, nil
		}
	}
	if !a.Lib.RootAvailable() {
		return "", "", fmt.Errorf("the models folder %s cannot be reached; connect that drive or choose another place in Settings", a.Lib.Root())
	}
	if root := a.Lib.Root(); hw.IsFAT(hw.FileSystem(root)) {
		for _, f := range q.Files {
			if f.Size > hw.MaxFATFile {
				return "", "", fmt.Errorf("%s · %s has a %.1f GB file, but the drive at %s is formatted as FAT32, which cannot store files over 4 GB; choose another drive in Settings or reformat this one as exFAT or NTFS", name, q.Tag, float64(f.Size)/1e9, root)
			}
		}
	}
	a.ensureEngineQueued(ctx)

	client := a.hfClient()
	plan := pullPlan{ModelID: modelID, Name: name, Repo: repo, Quant: q.Tag, Source: source}
	if root := a.Lib.Root(); root != a.Lib.DefaultRoot() {
		plan.Root = root
	}
	if inCatalog {
		plan.CatalogID = cm.ID
	}
	for _, f := range q.Files {
		base := path.Base(f.Path)
		plan.Files = append(plan.Files, base)
		plan.Tasks = append(plan.Tasks, download.Task{URL: client.ResolveURL(repo, f.Path), Dest: base, Size: f.Size, SHA256: f.SHA256})
	}
	if req.Vision && len(r.MMProj) > 0 {
		f := r.MMProj[0]
		plan.MMProj = "mmproj-" + strings.TrimPrefix(path.Base(f.Path), "mmproj-")
		plan.Tasks = append(plan.Tasks, download.Task{URL: client.ResolveURL(repo, f.Path), Dest: plan.MMProj, Size: f.Size, SHA256: f.SHA256})
	}
	a.rememberPull(plan)
	return a.DL.Add(a.modelJob(plan)), modelID, nil
}

func sameHost(a, b string) bool {
	ua, err1 := url.Parse(a)
	ub, err2 := url.Parse(b)
	return err1 == nil && err2 == nil && strings.EqualFold(ua.Host, ub.Host)
}

// ensureEngineQueued installs the engine in the background if it is missing.
// A failed engine download is resumed rather than started again.
func (a *App) ensureEngineQueued(ctx context.Context) {
	if _, ok := a.Eng.Current(); ok {
		return
	}
	for _, s := range a.DL.List() {
		if s.Kind != "engine" {
			continue
		}
		switch s.State {
		case download.Queued, download.Running:
			return
		case download.Paused, download.Failed:
			a.DL.Resume(s.ID)
			return
		}
	}
	if _, err := a.InstallEngine(ctx, a.Cfg.Get().EngineBackend); err != nil {
		a.Log.Printf("engine install: %v", err)
		a.engineErr.Store(err.Error())
	}
}

// engineError is why the engine could not be queued, "" when it was.
func (a *App) engineError() string {
	s, _ := a.engineErr.Load().(string)
	return s
}

var errEngineCurrent = errors.New("the newest engine is already installed")

// InstallEngine queues the download of the newest llama.cpp build.
func (a *App) InstallEngine(ctx context.Context, backend string) (string, error) {
	backend = engine.ResolveBackend(backend, runtime.GOOS, runtime.GOARCH)
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	rels, err := engine.FetchReleases(ctx, a.DL.Client(), a.GitHubAPI)
	if err != nil && (a.GitHubAPI == "" || a.GitHubReleases != "") {
		// The API is often rate limited; the download pages are not.
		rel, ferr := engine.LatestRelease(ctx, a.DL.Client(), a.GitHubReleases, runtime.GOOS, runtime.GOARCH, backend)
		if ferr == nil {
			a.Log.Printf("github api: %v; using the release page instead", err)
			rels, err = []engine.Release{rel}, nil
		} else {
			err = fmt.Errorf("%w; %v", err, ferr)
		}
	}
	if err != nil {
		return "", fmt.Errorf("could not reach GitHub: %w", err)
	}
	rel, assets, err := engine.Pick(rels, runtime.GOOS, runtime.GOARCH, backend)
	if err != nil {
		return "", err
	}
	if cur, ok := a.Eng.Current(); ok && cur.Tag == rel.Tag && cur.Backend == backend {
		return "", fmt.Errorf("%w: llama.cpp %s (%s)", errEngineCurrent, rel.Tag, backend)
	}
	a.engineErr.Store("")
	job := a.Eng.InstallJob(rel, assets, backend)
	install := job.OnDone
	job.OnDone = func(j *download.Job) error {
		// Models keep working while the new engine downloads. Stop the
		// running one only now, right before its files are replaced:
		// Windows cannot delete or overwrite a program that is running.
		a.Run.Stop()
		if err := install(j); err != nil {
			return err
		}
		// The new engine may see the graphics cards differently.
		a.Eng.ResetDevices()
		a.Run.ResetGPU()
		a.forgetProfile()
		return nil
	}
	job.Urgent = true // small, and models wait for it
	return a.DL.Add(job), nil
}

// withEngine starts a model with start. When the installed engine cannot run
// it, the newest one is installed and start gets a second try. stay reports
// whether the model is still wanted by then.
func (a *App) withEngine(ctx context.Context, id string, stay func() bool, start func() error) error {
	err := start()
	if err == nil || ctx.Err() != nil || !engine.Unfit(err.Error()) {
		return err
	}
	if uerr := a.renewEngine(ctx, id); uerr != nil {
		a.Log.Printf("%s: %v; looking for a newer engine: %v", id, err, uerr)
		return err
	}
	if !stay() {
		return runner.ErrReplaced
	}
	a.Log.Printf("%s: trying again with the new engine", id)
	return start()
}

// renewEngine installs the newest engine for a model that needs it.
func (a *App) renewEngine(ctx context.Context, id string) error {
	before, _ := a.Eng.Current()
	a.renewMu.Lock()
	defer a.renewMu.Unlock()
	if now, _ := a.Eng.Current(); now.Server != before.Server {
		return nil // another request just did it
	}
	a.renewing.Store(id)
	defer a.renewing.Store("")
	job := ""
	for _, s := range a.DL.List() {
		if s.Kind == "engine" && (s.State == download.Queued || s.State == download.Running) {
			job = s.ID
		}
	}
	if job == "" {
		var err error
		if job, err = a.InstallEngine(ctx, before.Backend); err != nil {
			return err
		}
	}
	if s := a.DL.Wait(ctx, job); s.State != download.Done {
		return fmt.Errorf("engine download %s: %s", s.State, s.Error)
	}
	return nil
}

// ImportLocal registers GGUF files that already exist on disk.
func (a *App) ImportLocal(p string) ([]string, error) {
	p = strings.Trim(strings.TrimSpace(p), `"`)
	if p == "" {
		return nil, errors.New("enter the path of a .gguf file or a folder")
	}
	fi, err := os.Stat(p)
	if err != nil {
		return nil, fmt.Errorf("not found: %s", p)
	}
	var files []string
	if fi.IsDir() {
		filepath.WalkDir(p, func(q string, d os.DirEntry, err error) error {
			if err == nil && !d.IsDir() && strings.EqualFold(filepath.Ext(q), ".gguf") {
				files = append(files, q)
			}
			return nil
		})
	} else {
		files = []string{p}
	}
	return a.addFiles(files, "local")
}

// addFiles registers GGUF files where they are; the parts of one model and
// its vision file belong together.
func (a *App) addFiles(files []string, source string) ([]string, error) {
	var proj string
	var models []string
	for _, f := range files {
		if strings.Contains(strings.ToLower(filepath.Base(f)), "mmproj") {
			if proj == "" {
				proj = f
			}
			continue
		}
		models = append(models, f)
	}
	groups := map[string][]string{}
	shard := regexp.MustCompile(`(?i)-(\d{5})-of-(\d{5})\.gguf$`)
	for _, f := range models {
		key := shard.ReplaceAllString(f, ".gguf")
		groups[key] = append(groups[key], f)
	}
	if len(groups) == 0 {
		return nil, errors.New("no .gguf model files found there")
	}
	var ids []string
	for key, g := range groups {
		sort.Strings(g)
		info, err := gguf.ReadFile(g[0])
		if err != nil {
			a.Log.Printf("skipping %s: %v", g[0], err)
			continue
		}
		if info.Type == "mmproj" {
			continue
		}
		var size int64
		for _, f := range g {
			if st, err := os.Stat(f); err == nil {
				size += st.Size()
			}
		}
		name := strings.TrimSuffix(filepath.Base(key), filepath.Ext(key))
		id := a.Lib.UniqueID(source + "/" + library.Slug(name))
		m := library.Model{ID: id, Name: name, Quant: hf.QuantTag(g[0]), Source: "local", Files: g, MMProj: proj, Size: size, Info: info}
		if err := a.Lib.Add(m); err != nil {
			return ids, err
		}
		ids = append(ids, id)
	}
	if len(ids) == 0 {
		return nil, errors.New("the files could not be read as GGUF models")
	}
	return ids, nil
}

// OllamaView is an Ollama model plus whether it is already in the library.
type OllamaView struct {
	ollama.Found
	Imported bool `json:"imported"`
}

// ScanOllama looks for Ollama models on this computer and attached drives.
func (a *App) ScanOllama() ([]string, []OllamaView) {
	roots := ollama.Candidates(a.Cfg.Get().ExtraModelDirs)
	var out []OllamaView
	for _, f := range ollama.Scan(roots) {
		_, imported := a.Lib.Get(f.ID)
		out = append(out, OllamaView{Found: f, Imported: imported})
	}
	return roots, out
}

// ImportOllama adds the chosen Ollama models without copying them.
func (a *App) ImportOllama(ids []string) (int, error) {
	want := map[string]bool{}
	for _, id := range ids {
		want[id] = true
	}
	_, found := a.ScanOllama()
	n := 0
	for _, f := range found {
		if f.Imported || (len(want) > 0 && !want[f.ID]) {
			continue
		}
		info, err := gguf.ReadFile(f.Model)
		if err != nil {
			continue
		}
		m := library.Model{ID: f.ID, Name: f.Name, Source: "ollama", Files: []string{f.Model}, MMProj: f.Projector,
			Size: f.Size, Info: info, Quant: fileTypeName(info.FileType)}
		if err := a.Lib.Add(m); err != nil {
			return n, err
		}
		n++
	}
	return n, nil
}

// fileTypeName maps general.file_type to the usual quant names.
func fileTypeName(t int) string {
	names := map[int]string{0: "F32", 1: "F16", 2: "Q4_0", 3: "Q4_1", 7: "Q8_0", 8: "Q5_0", 9: "Q5_1", 10: "Q2_K",
		11: "Q3_K_S", 12: "Q3_K_M", 13: "Q3_K_L", 14: "Q4_K_S", 15: "Q4_K_M", 16: "Q5_K_S", 17: "Q5_K_M", 18: "Q6_K",
		19: "IQ2_XXS", 20: "IQ2_XS", 21: "Q2_K_S", 22: "IQ3_XS", 23: "IQ3_XXS", 24: "IQ1_S", 25: "IQ4_NL", 26: "IQ3_S",
		27: "IQ3_M", 28: "IQ2_S", 29: "IQ2_M", 30: "IQ4_XS", 31: "IQ1_M", 32: "BF16", 38: "MXFP4"}
	return names[t]
}

func humanBytes(n int64) string {
	switch {
	case n >= 1e9:
		return fmt.Sprintf("%.1f GB", float64(n)/1e9)
	case n >= 1e6:
		return fmt.Sprintf("%.0f MB", float64(n)/1e6)
	}
	return fmt.Sprintf("%d B", n)
}
