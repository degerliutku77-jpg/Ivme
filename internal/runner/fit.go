package runner

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"time"

	"ivme/internal/library"
)

// Start settings that follow the computer: what is free decides how much
// memory goes to things besides the weights, and a short measurement finds
// the number of processor threads.

const (
	gib = 1 << 30
	mib = 1 << 20
	// minContext is enough for a chat with a few long answers.
	minContext = 4096
)

// spare is the memory left once the weights are loaded.
func spare(m library.Model, o Options) uint64 {
	have, size := o.Machine.RAM+o.Machine.VRAM, uint64(m.Size)
	if t := uint64(m.Weights.Table); t < size {
		size -= t // stays on the disk
	}
	if have <= size {
		return 0
	}
	return have - size
}

// tight says that the model leaves little memory for anything else. It is
// not meant for experts split between card and RAM: what does not fit stays
// on the disk there, and the cache is on the card.
func tight(m library.Model, o Options) bool {
	if m.Info.ExpertShare > 0 && o.Machine.VRAM > 0 {
		return false
	}
	return o.Machine.RAM > 0 && m.Size > 0 && spare(m, o) < 3*gib
}

// fitContext lowers the general context size when the cache for it would
// take most of the memory that is left. A size set for the model stays.
func fitContext(m library.Model, o Options, n int) int {
	per := m.Info.KVBytesPerToken() / 2 // stored in 8 bits, see leanArgs
	if !tight(m, o) || m.Settings.Context > 0 || per == 0 {
		return n
	}
	for n > minContext && per*uint64(n) > spare(m, o)/2 {
		n = max(minContext, n/2)
	}
	return n
}

// leanArgs keep the engine small on a computer with little memory: two
// conversations at a time instead of four, a cache in 8 bits, and a limit on
// old conversations, for which the engine alone would take up to 8 GB.
func leanArgs(m library.Model, o Options) []string {
	if !tight(m, o) {
		return nil
	}
	keep := min(max(spare(m, o)/8/mib, 128), 512)
	return []string{"-np", "2", "-kvu", "-cram", strconv.FormatUint(keep, 10), "-ctk", "q8_0", "-ctv", "q8_0"}
}

// tuned is the measured thread count, kept for the next starts.
type tuned struct {
	Cores   int     `json:"cores"`
	Threads int     `json:"threads"` // 0 = the engine's own choice
	Speed   float64 `json:"speed"`
}

func (r *Runner) tunePath() string { return filepath.Join(r.opts().DataDir, "threads.json") }

func (r *Runner) loadTuned(cores int) (tuned, bool) {
	var t tuned
	b, err := os.ReadFile(r.tunePath())
	ok := err == nil && json.Unmarshal(b, &t) == nil && t.Cores == cores
	return t, ok
}

// threadChoices are the counts worth trying besides the engine's own.
func threadChoices(cores int) []int {
	var out []int
	for _, n := range []int{cores / 2, cores * 3 / 4, cores} {
		if n > 0 && !slices.Contains(out, n) {
			out = append(out, n)
		}
	}
	return out
}

// tune measures which thread count answers fastest on this computer, once.
// The model already runs with plan p; it runs with the best one afterwards.
// It reports the error of the last start, when the model does not run.
func (r *Runner) tune(m library.Model, gen int, exe string, prefix []string, p Plan, loaded time.Duration, o Options) error {
	if o.DataDir == "" || o.Cores < 2 || m.Settings.Threads > 0 || !onProcessor(m, o) || loaded > 6*time.Second {
		return nil
	}
	if _, done := r.loadTuned(o.Cores); done {
		return nil
	}
	r.setTuning(true)
	defer r.setTuning(false)
	measure := func() float64 {
		ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
		defer cancel()
		res, err := r.ask(ctx, 24)
		if err != nil {
			return 0
		}
		return res.Generate
	}
	start := func(n int) error {
		r.kill()
		if !r.current(gen) {
			return errStopped
		}
		q := p
		if n > 0 {
			q.Args = append(slices.Clone(p.Args), "-t", strconv.Itoa(n))
		}
		return r.launch(gen, exe, prefix, filepath.Dir(exe), q, loadTimeout(m.Size))
	}
	measure() // the first answer is slower than the rest
	best := tuned{Cores: o.Cores, Speed: measure()}
	running := 0
	if best.Speed == 0 {
		return nil
	}
	until := time.Now().Add(25 * time.Second)
	for _, n := range threadChoices(o.Cores) {
		if time.Now().After(until) {
			break
		}
		running = n
		if err := start(n); err != nil {
			if err == errStopped {
				return err
			}
			break
		}
		measure()
		v := measure()
		r.logs.add(fmt.Sprintf("[ivme] %d threads: %.1f tokens/s (engine's choice: %.1f)", n, v, best.Speed))
		if v > best.Speed*1.08 { // less is noise
			best.Threads, best.Speed = n, v
		}
	}
	if running != best.Threads {
		if err := start(best.Threads); err != nil {
			return err
		}
	}
	if b, err := json.Marshal(best); err == nil {
		os.WriteFile(r.tunePath(), b, 0o644)
	}
	return nil
}

func (r *Runner) setTuning(v bool) {
	r.mu.Lock()
	r.tuning = v
	r.mu.Unlock()
}

// onProcessor says that the processor does at least part of the work.
func onProcessor(m library.Model, o Options) bool {
	return o.Machine.RAM > 0 && (o.Machine.VRAM == 0 || Tiers(m, o).RAM > 0)
}
