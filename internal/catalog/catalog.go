// Package catalog holds the curated model list and decides how well each
// model will run on a given machine.
package catalog

import (
	_ "embed"
	"encoding/json"
	"ivme/internal/tiers"
	"sort"
	"strings"

	"ivme/internal/hw"
)

//go:embed catalog.json
var builtin []byte

// Quant is one downloadable variant of a model.
type Quant struct {
	Q        string  `json:"q"`
	SizeGB   float64 `json:"size"`
	DiskOnly float64 `json:"diskOnly,omitempty"` // GB that may stay on disk (memory-mapped tables)
}

// Bytes returns the approximate download size.
func (q Quant) Bytes() uint64 { return uint64(q.SizeGB * 1e9) }

// Model is one catalog entry.
type Model struct {
	ID        string            `json:"id"`
	Name      string            `json:"name"`
	Publisher string            `json:"publisher"`
	Released  string            `json:"released"`
	License   string            `json:"license"`
	Params    float64           `json:"params"` // billions
	Active    float64           `json:"active"` // billions active per token
	MoE       bool              `json:"moe"`
	Context   int               `json:"context"`
	Tags      []string          `json:"tags"`
	Repo      string            `json:"repo"`
	Quants    []Quant           `json:"quants"`
	MMProj    bool              `json:"mmproj,omitempty"`
	Desc      map[string]string `json:"desc"`
	Args      []string          `json:"args,omitempty"` // engine flags the model's authors recommend
	Spec      []string          `json:"spec,omitempty"` // optional speed-up flags, dropped if the engine refuses them
}

// Catalog is the full list.
type Catalog struct {
	Version int     `json:"version"`
	Updated string  `json:"updated"`
	Models  []Model `json:"models"`
}

// Builtin returns the catalog compiled into the binary.
func Builtin() Catalog {
	var c Catalog
	if err := json.Unmarshal(builtin, &c); err != nil {
		panic("catalog.json: " + err.Error())
	}
	return c
}

// Parse decodes a catalog (used for remote updates).
func Parse(b []byte) (Catalog, error) {
	var c Catalog
	err := json.Unmarshal(b, &c)
	return c, err
}

// Merge adds or replaces entries from newer into c by ID.
func (c Catalog) Merge(newer Catalog) Catalog {
	idx := map[string]int{}
	out := Catalog{Version: c.Version, Updated: c.Updated, Models: append([]Model(nil), c.Models...)}
	for i, m := range out.Models {
		idx[m.ID] = i
	}
	for _, m := range newer.Models {
		if i, ok := idx[m.ID]; ok {
			out.Models[i] = m
		} else {
			out.Models = append(out.Models, m)
		}
	}
	if newer.Updated > out.Updated {
		out.Updated = newer.Updated
	}
	return out
}

// Find returns the model with the given id.
func (c Catalog) Find(id string) (Model, bool) {
	for _, m := range c.Models {
		if strings.EqualFold(m.ID, id) {
			return m, true
		}
	}
	return Model{}, false
}

// FindRepo returns the model that downloads from repo.
func (c Catalog) FindRepo(repo string) (Model, bool) {
	for _, m := range c.Models {
		if strings.EqualFold(m.Repo, repo) {
			return m, true
		}
	}
	return Model{}, false
}

// Level grades how a model will run.
type Level string

const (
	Fast    Level = "fast"    // fits entirely in GPU memory
	Good    Level = "good"    // mixture-of-experts split between GPU and RAM, or small on CPU
	Slow    Level = "slow"    // runs, but layers spill into system memory
	TooBig  Level = "toobig"  // will not fit
	NoSpace Level = "nospace" // not enough disk space to download
)

// Fit is the verdict for one model variant on one machine.
type Fit struct {
	Level     Level  `json:"level"`
	Where     string `json:"where"` // gpu, split, cpu
	Need      uint64 `json:"need"`  // estimated memory in bytes
	Tight     bool   `json:"tight,omitempty"`
	DiskSpill bool   `json:"diskSpill,omitempty"` // relies on reading part of the model from disk
	DiskTable bool   `json:"diskTable,omitempty"` // a lookup table (Qwen4's n-gram table) is read from disk as needed
	// Stream: a mixture-of-experts model bigger than memory, whose experts
	// are read from the SSD as tokens need them.
	Stream bool `json:"stream,omitempty"`
	// Split is where the weights go: graphics card, RAM and SSD.
	Split tiers.Split `json:"split"`
}

// Options tunes the estimate.
type Options struct {
	ContextSize int
	SaveMemory  bool
}

// Estimate grades a model of the given size on profile p.
// paramsB and activeB are in billions; diskOnly is the part that can stay memory-mapped.
//
// Where the usual context does not fit, the smaller one counts that the model
// then starts with.
func Estimate(p hw.Profile, size, diskOnly uint64, moe bool, paramsB, activeB float64, opt Options) Fit {
	f := estimate(p, size, diskOnly, moe, paramsB, activeB, opt)
	if f.Level != Slow && f.Level != TooBig || opt.ContextSize > 0 && opt.ContextSize <= 4096 {
		return f
	}
	small := estimate(p, size, diskOnly, moe, paramsB, activeB, Options{ContextSize: 4096, SaveMemory: true})
	if small.Level == Good || small.Level == Fast || f.Level == TooBig || f.Tight && !small.Tight {
		return small
	}
	return f
}

func estimate(p hw.Profile, size, diskOnly uint64, moe bool, paramsB, activeB float64, opt Options) Fit {
	ctx := opt.ContextSize
	if ctx <= 0 {
		ctx = 8192
	}
	kvPerTok := paramsB * 4096 // bytes per token, rough for grouped-query attention
	if kvPerTok < 24*1024 {
		kvPerTok = 24 * 1024
	}
	if kvPerTok > 160*1024 {
		kvPerTok = 160 * 1024
	}
	if opt.SaveMemory {
		kvPerTok /= 2
	}
	overhead := uint64(400*hw.MiB) + size/40
	need := size + uint64(kvPerTok*float64(ctx)) + overhead

	gpu := p.GPUMemory()
	if gpu > 768*hw.MiB {
		gpu -= 512 * hw.MiB // leave room for the desktop
	} else {
		gpu = 0
	}
	ram := p.FreeRAM()
	ramTotal := uint64(0)
	if p.RAMTotal > 3*hw.GiB {
		ramTotal = p.RAMTotal - 3*hw.GiB
	}
	if g, ok := p.MainGPU(); ok && g.Shared && g.Vendor == "apple" {
		// Unified memory: the GPU figure already is the RAM budget.
		ram, ramTotal = 0, 0
	}

	f := Fit{Need: need}
	// Where the weights go. For catalog models the expert part is estimated
	// from the active parameters: what is not active is mostly experts.
	share := 0.0
	if moe && paramsB > 0 && activeB > 0 && activeB < paramsB {
		share = 1 - activeB/paramsB
	}
	mc := tiers.Machine{RAM: ram}
	if gpu > 0 {
		mc.VRAM = gpu
	}
	if g, ok := p.MainGPU(); ok && g.Shared && g.Vendor == "apple" {
		mc = tiers.Machine{RAM: gpu}
	}
	f.Split = tiers.Plan(tiers.Model{Size: size, Table: diskOnly, ExpertShare: share, KV: uint64(kvPerTok * float64(ctx))}, mc)
	if size > p.DiskFree && p.DiskFree > 0 {
		f.Level, f.Where = NoSpace, "disk"
		return f
	}
	switch {
	case gpu > 0 && need <= gpu:
		f.Level, f.Where = Fast, "gpu"
	case gpu > 0 && need <= gpu+ram:
		f.Where = "split"
		if moe {
			f.Level = Good
		} else {
			f.Level = Slow
		}
	case gpu == 0 && need <= ram:
		f.Where = "cpu"
		switch {
		case moe && activeB <= 5:
			f.Level = Good
		case !moe && size <= 3*hw.GiB:
			f.Level = Good
		default:
			f.Level = Slow
		}
	case diskOnly > 0 && diskOnly < need && need-diskOnly <= gpu+ram:
		// Some models keep a large lookup table memory-mapped (Qwen4's n-gram
		// table); only the rest has to sit in memory. That is how they are
		// meant to run, not a spill.
		hot := need - diskOnly
		f.DiskTable = true
		switch {
		case gpu > 0 && hot <= gpu:
			f.Level, f.Where = Good, "gpu"
		case gpu > 0:
			f.Where = "split"
			f.Level = pick2(moe, Good, Slow)
		default:
			f.Where = "cpu"
			f.Level = pick2(moe && activeB <= 5 || !moe && size-diskOnly <= 3*hw.GiB, Good, Slow)
		}
	case need <= gpu+ramTotal:
		// Fits only if other programs give memory back.
		f.Level, f.Where, f.Tight = Slow, pick(gpu > 0, "split", "cpu"), true
	case diskOnly > 0 && need-diskOnly <= gpu+ramTotal:
		f.Level, f.Where, f.DiskSpill = Slow, pick(gpu > 0, "split", "cpu"), true
	case moe && share > 0 && streamable(size, share, gpu, ram) && streamSpeed(size, paramsB, activeB, f.Split) >= 1.5:
		// Bigger than memory, but only a few experts work per token: the
		// rest is read from the SSD. Slow, yet it runs.
		f.Level, f.Where, f.Stream = Slow, pick(gpu > 0, "split", "cpu"), true
	default:
		f.Level, f.Where = TooBig, pick(gpu > 0, "split", "cpu")
	}
	return f
}

// SSDSpeed is the read speed assumed for streaming experts: a common NVMe
// drive doing the small, scattered reads expert loading needs.
const SSDSpeed = 2.5e9

// streamSpeed estimates words per second when part of the experts comes from
// the SSD: the active weights of one token, in the share kept on the disk.
// The system's cache keeps popular experts in RAM, so it is pessimistic.
func streamSpeed(size uint64, paramsB, activeB float64, sp tiers.Split) float64 {
	if sp.SSD == 0 || paramsB <= 0 {
		return 100
	}
	perToken := float64(size) * activeB / paramsB * float64(sp.SSD) / float64(size)
	return SSDSpeed / perToken
}

// streamable reports whether the shared part of an MoE model fits in fast
// memory, so that only experts have to come from the disk.
func streamable(size uint64, share float64, gpu, ram uint64) bool {
	shared := uint64(float64(size) * (1 - share))
	hot := shared + uint64(float64(size)*share*0.15) // the experts in use most
	if gpu > 0 {
		return shared+512*hw.MiB <= gpu && hot <= gpu+ram
	}
	return hot <= ram
}

func pick2(c bool, a, b Level) Level {
	if c {
		return a
	}
	return b
}

func pick(c bool, a, b string) string {
	if c {
		return a
	}
	return b
}

// Rank orders levels from best to worst.
func Rank(l Level) int {
	switch l {
	case Fast:
		return 0
	case Good:
		return 1
	case Slow:
		return 2
	case NoSpace:
		return 3
	}
	return 4
}

// QuantFit is one variant with its verdict.
type QuantFit struct {
	Quant
	Fit Fit `json:"fit"`
}

// Rated is a catalog model graded for a machine.
type Rated struct {
	Model
	Variants []QuantFit `json:"variants"`
	Best     string     `json:"best"` // recommended quant for this machine
	Fit      Fit        `json:"fit"`  // verdict for Best
	Score    float64    `json:"score"`
}

// Rate grades every model and picks the best variant for the machine.
func Rate(c Catalog, p hw.Profile, opt Options) []Rated {
	out := make([]Rated, 0, len(c.Models))
	for _, m := range c.Models {
		r := Rated{Model: m}
		for _, q := range m.Quants {
			fit := Estimate(p, q.Bytes(), uint64(q.DiskOnly*1e9), m.MoE, m.Params, m.Active, opt)
			r.Variants = append(r.Variants, QuantFit{Quant: q, Fit: fit})
		}
		r.Best, r.Fit = bestVariant(r.Variants)
		r.Score = score(m, r.Fit)
		out = append(out, r)
	}
	return out
}

// bestVariant prefers the largest quant that still gets the best level.
func bestVariant(v []QuantFit) (string, Fit) {
	if len(v) == 0 {
		return "", Fit{Level: TooBig}
	}
	best := -1
	for i, q := range v {
		if best < 0 {
			best = i
			continue
		}
		bq := v[best]
		ri, rb := Rank(q.Fit.Level), Rank(bq.Fit.Level)
		switch {
		case ri < rb:
			best = i
		case ri == rb && ri <= 1 && q.SizeGB > bq.SizeGB:
			best = i // same speed class: take the higher quality variant
		case ri == rb && ri > 1 && q.SizeGB < bq.SizeGB:
			best = i // struggling: take the lighter variant
		}
	}
	return v[best].Q, v[best].Fit
}

// score is used to pick recommendations: capability first, then how well it runs.
func score(m Model, f Fit) float64 {
	capability := m.Params
	if m.MoE {
		capability = m.Params*0.55 + m.Active*2
	}
	if capability > 60 {
		capability = 60
	}
	switch f.Level {
	case Fast:
		return capability + 30
	case Good:
		return capability + 22
	case Slow:
		if f.Tight || f.DiskSpill {
			return capability * 0.2
		}
		return capability * 0.5
	}
	return -1
}

// Recommend returns up to n model IDs worth suggesting first.
func Recommend(rated []Rated, n int) []string {
	cand := make([]Rated, 0, len(rated))
	for _, r := range rated {
		if r.Fit.Level == Fast || r.Fit.Level == Good {
			cand = append(cand, r)
		}
	}
	smooth := len(cand)
	if smooth < n {
		// Small computers get slower, smarter models too, after the smooth ones.
		for _, r := range rated {
			if r.Fit.Level == Slow && !r.Fit.DiskSpill && (!r.Fit.Tight || smooth > 0) {
				cand = append(cand, r)
			}
		}
	}
	sort.SliceStable(cand, func(i, j int) bool {
		if a, b := cand[i].Fit.Level == Slow, cand[j].Fit.Level == Slow; a != b {
			return b
		}
		if cand[i].Score != cand[j].Score {
			return cand[i].Score > cand[j].Score
		}
		return cand[i].Released > cand[j].Released
	})
	ids := []string{}
	seenPublisher := map[string]int{}
	for _, r := range cand {
		if len(ids) == n {
			break
		}
		if seenPublisher[r.Publisher] >= 2 {
			continue // keep the shortlist varied
		}
		seenPublisher[r.Publisher]++
		ids = append(ids, r.ID)
	}
	return ids
}
