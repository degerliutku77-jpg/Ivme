package server

import (
	"context"
	"net/http"
	"path"
	"regexp"
	"strconv"
	"strings"
	"time"

	"ivme/internal/catalog"
	"ivme/internal/hf"
	"ivme/internal/hw"
	"ivme/internal/tiers"
)

// WorldModel is a model on Hugging Face with a rough verdict for this machine.
type WorldModel struct {
	Repo      string    `json:"repo"`
	Name      string    `json:"name"`
	Owner     string    `json:"owner"`
	Base      string    `json:"base,omitempty"` // the original this one was made from
	Params    float64   `json:"params"`         // billions, 0 when unknown
	Active    float64   `json:"active,omitempty"`
	Arch      string    `json:"arch"`
	Context   int       `json:"context"`
	Likes     int       `json:"likes"`
	Downloads int       `json:"downloads"`
	Created   time.Time `json:"created"`
	Gated     bool      `json:"gated"`
	Vision    bool      `json:"vision"`
	License   string    `json:"license"`
	Installed string    `json:"installed,omitempty"` // library id
	// Size and Fit are estimates for the usual 4-bit file; the download
	// dialog grades the real files.
	Size uint64       `json:"size"`
	Fit  *catalog.Fit `json:"fit,omitempty"`
}

// notChat matches GGUF files that are no chat models: pictures, video,
// speech, embeddings, and helper files of other models.
var notChat = regexp.MustCompile(`(?i)^(wan|flux|sd[0-9x]|sdxl|ltxv|lumina|qwen_image|moss_image|z_image|hidream|cosmos|hyvid|clip|controlvector|dflash|t5|kokoro|pockettts|parakeet|whisper|audiocpp|asr|wavtokenizer|moshi|zonos)|bert|embed|tts|_asr|encoder|-assistant$`)

var notChatTask = map[string]bool{
	"text-to-image": true, "image-to-image": true, "text-to-video": true, "image-to-video": true, "text-to-speech": true, "text-to-audio": true,
	"automatic-speech-recognition": true, "feature-extraction": true, "sentence-similarity": true, "text-ranking": true,
}

var (
	activeRe  = regexp.MustCompile(`(?i)[-_]A(\d+(?:\.\d+)?)B\b`)
	paramsRe  = regexp.MustCompile(`(?i)(?:^|[-_/ ])(\d+(?:\.\d+)?)B(?:[-_. ]|$)`)
	millionRe = regexp.MustCompile(`(?i)\d+M(?:[-_.]|$)`)
	expertRe  = regexp.MustCompile(`(?i)\b(\d+)x(\d+(?:\.\d+)?)B\b`)
	kinds     = map[string]hf.Query{
		"":       {},
		"vision": {Task: "image-text-to-text"},
		"coding": {Tags: []string{"code"}},
		"tr":     {Tags: []string{"tr"}},
		"de":     {Tags: []string{"de"}},
		"es":     {Tags: []string{"es"}},
		"fr":     {Tags: []string{"fr"}},
	}
	sorts = map[string]string{"": "trendingScore", "trend": "trendingScore", "downloads": "downloads", "likes": "likes", "new": "createdAt"}
)

func (a *App) worldModel(m hf.Hit, p hw.Profile, installed map[string]string) (WorldModel, bool) {
	if notChatTask[m.Task] || notChat.MatchString(m.Arch) {
		return WorldModel{}, false
	}
	w := WorldModel{Repo: m.ID, Name: niceRepoName(m.ID), Owner: path.Dir(m.ID), Arch: m.Arch, Context: m.Context, Likes: m.Likes,
		Downloads: m.Downloads, Created: m.Created, Gated: m.Gated, Vision: m.Task == "image-text-to-text", Installed: installed[strings.ToLower(m.ID)]}
	for _, t := range m.Tags {
		if l, ok := strings.CutPrefix(t, "license:"); ok {
			w.License = l
		}
		if b, ok := strings.CutPrefix(t, "base_model:"); ok && w.Base == "" && !strings.Contains(b, ":") {
			w.Base = b
		}
	}
	w.Params = float64(m.Params) / 1e9
	total := w.Params
	x := paramsRe.FindStringSubmatch(m.ID)
	if x != nil {
		// The hub counts one file of the repository, sometimes a helper
		// file. The name knows better; more than it says are lookup tables.
		if named, _ := strconv.ParseFloat(x[1], 64); named > 0 && (w.Params < named*0.75 || w.Params > named*1.3) {
			w.Params, total = named, max(named, w.Params)
		}
	}
	// A small count without a size in the name is mostly a helper file next to
	// a much bigger model: say nothing rather than call it small.
	if w.Params < 0.02 || w.Params < 3 && x == nil && !millionRe.MatchString(m.ID) {
		w.Params = 0
		return w, true
	}
	active, moe := w.Params, false
	if x := activeRe.FindStringSubmatch(m.ID); x != nil {
		if v, _ := strconv.ParseFloat(x[1], 64); v > 0 && v < w.Params {
			active, moe = v, true
		}
	} else if x := expertRe.FindStringSubmatch(m.ID); x != nil {
		if v, _ := strconv.ParseFloat(x[2], 64); v*2 < w.Params {
			active, moe = v*2, true
		}
	}
	if moe {
		w.Active = active
	}
	w.Size = uint64(total * 0.6e9)
	fit := catalog.Estimate(p, w.Size, uint64((total-w.Params)*0.6e9), moe, w.Params, active, a.fitOptions())
	if fit.Level == catalog.TooBig || fit.Level == catalog.NoSpace {
		fit.Split = tiers.Split{}
	}
	w.Fit = &fit
	return w, true
}

// handleExplore browses every GGUF chat model on Hugging Face.
func (a *App) handleExplore(w http.ResponseWriter, r *http.Request) {
	in := r.URL.Query()
	q, ok := kinds[in.Get("kind")]
	sort, ok2 := sorts[in.Get("sort")]
	if !ok || !ok2 {
		http.Error(w, "unknown filter", 400)
		return
	}
	q.Text, q.Sort, q.Cursor, q.Limit = strings.TrimSpace(in.Get("q")), sort, in.Get("cursor"), 40
	// A pasted link or owner/name[:quant] searches for that repository.
	if repo, _, err := hf.NormalizeRepo(q.Text); err == nil {
		q.Text = repo
	}
	fits := in.Get("fits") == "1"
	ctx, cancel := context.WithTimeout(r.Context(), 40*time.Second)
	defer cancel()
	p := a.Profile(false)
	curated := map[string]catalog.Rated{} // graded by their real files
	for _, m := range catalog.Rate(a.Catalog(), p, a.fitOptions()) {
		curated[strings.ToLower(m.Repo)] = m
	}
	installed := map[string]string{}
	for _, m := range a.Lib.List() {
		if m.Repo != "" {
			installed[strings.ToLower(m.Repo)] = m.ID
		}
	}
	out := []WorldModel{}
	// Some pages hold few models that pass, so read on until there is a
	// screenful.
	for page := 0; page < 5 && len(out) < 20; page++ {
		hits, next, err := a.hfClient().Search(ctx, q)
		if err != nil {
			if len(out) > 0 {
				break
			}
			fail(w, 502, err)
			return
		}
		for _, m := range hits {
			v, ok := a.worldModel(m, p, installed)
			if c, known := curated[strings.ToLower(m.ID)]; known {
				for _, q := range c.Variants {
					if q.Q == c.Best {
						v.Size, v.Fit = q.Bytes(), &c.Fit
					}
				}
			}
			if ok && (!fits || v.Fit != nil && catalog.Rank(v.Fit.Level) <= catalog.Rank(catalog.Slow)) {
				out = append(out, v)
			}
		}
		q.Cursor = next
		if next == "" {
			break
		}
	}
	writeJSON(w, 200, map[string]any{"models": out, "next": q.Cursor})
}
