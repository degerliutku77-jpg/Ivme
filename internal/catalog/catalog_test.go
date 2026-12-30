package catalog

import (
	"testing"

	"ivme/internal/hw"
)

func profile(vram, ramTotal, ramAvail uint64, shared bool) hw.Profile {
	p := hw.Profile{RAMTotal: ramTotal, RAMAvail: ramAvail, DiskFree: 2000 * hw.GiB}
	if vram > 0 {
		p.GPUs = []hw.GPU{{Name: "Test GPU", Vendor: "nvidia", VRAM: vram, Shared: shared}}
	}
	return p
}

func TestBuiltinParses(t *testing.T) {
	c := Builtin()
	if len(c.Models) < 10 {
		t.Fatalf("only %d models", len(c.Models))
	}
	seen := map[string]bool{}
	for _, m := range c.Models {
		if m.ID == "" || m.Repo == "" || len(m.Quants) == 0 || m.Desc["en"] == "" || m.Desc["tr"] == "" {
			t.Errorf("incomplete entry %+v", m.ID)
		}
		if seen[m.ID] {
			t.Errorf("duplicate id %s", m.ID)
		}
		seen[m.ID] = true
	}
}

func TestEstimateLevels(t *testing.T) {
	gtx := profile(11*hw.GiB, 16*hw.GiB, 11*hw.GiB, false)
	opt := Options{ContextSize: 8192, SaveMemory: true}

	small := Estimate(gtx, 5*hw.GiB, 0, false, 9, 9, opt)
	if small.Level != Fast {
		t.Errorf("9B on 11 GB: %+v", small)
	}
	moe := Estimate(gtx, 17*hw.GiB, 0, true, 35, 3, opt)
	if moe.Level != Good || moe.Where != "split" {
		t.Errorf("35B MoE on 11 GB + 16 GB: %+v", moe)
	}
	dense := Estimate(gtx, 17*hw.GiB, 0, false, 27, 27, opt)
	if dense.Level != Slow {
		t.Errorf("27B dense on 11 GB: %+v", dense)
	}
	huge := Estimate(gtx, 134*hw.GiB, 0, true, 220, 12, opt)
	if huge.Level != TooBig {
		t.Errorf("220B on 11 GB: %+v", huge)
	}

	laptop := profile(1*hw.GiB, 7*hw.GiB, 1200*hw.MiB, true)
	tiny := Estimate(laptop, 900*hw.MiB, 0, false, 0.8, 0.8, opt)
	if tiny.Level == TooBig {
		t.Errorf("0.8B on weak laptop should be possible: %+v", tiny)
	}
	mid := Estimate(laptop, 9*hw.GiB, 0, false, 9, 9, opt)
	if mid.Level != TooBig {
		t.Errorf("9 GB model on 7 GB laptop: %+v", mid)
	}
}

func TestDiskSpill(t *testing.T) {
	gtx := profile(11*hw.GiB, 16*hw.GiB, 9*hw.GiB, false)
	f := Estimate(gtx, 31*hw.GiB, 11*hw.GiB+500*hw.MiB, true, 35, 3, Options{ContextSize: 8192, SaveMemory: true})
	if f.Level != Slow || !f.DiskSpill {
		t.Errorf("expected disk spill, got %+v", f)
	}
}

func TestDiskTable(t *testing.T) {
	// Qwen4 keeps its n-gram table memory-mapped: on an 11 GB card with 16 GB
	// of RAM the rest fits, so it should be graded as running well.
	gtx := profile(11*hw.GiB, 16*hw.GiB, 11*hw.GiB, false)
	f := Estimate(gtx, 23_400_000_000, 11_500_000_000, true, 35, 3, Options{ContextSize: 8192, SaveMemory: true})
	if f.Level != Good || !f.DiskTable || f.DiskSpill {
		t.Errorf("expected a good fit with the table on disk, got %+v", f)
	}
}

func TestRecommendForGamingPC(t *testing.T) {
	gtx := profile(11*hw.GiB, 16*hw.GiB, 11*hw.GiB, false)
	rated := Rate(Builtin(), gtx, Options{ContextSize: 8192, SaveMemory: true})
	rec := Recommend(rated, 3)
	if len(rec) != 3 {
		t.Fatalf("recommendations: %v", rec)
	}
	for _, r := range rated {
		if r.ID == "hy4-flash" && r.Fit.Level != TooBig {
			t.Errorf("hy4-flash should not fit: %+v", r.Fit)
		}
	}
	found := false
	for _, id := range rec {
		found = found || id == "qwen4-35b-a3b"
	}
	if !found {
		t.Errorf("Qwen4 runs well with its table on disk and should be recommended: %v", rec)
	}
	t.Logf("recommended: %v", rec)
}

func TestRecommendForCPUOnly(t *testing.T) {
	cpu := profile(0, 8*hw.GiB, 5*hw.GiB, false)
	rated := Rate(Builtin(), cpu, Options{ContextSize: 4096, SaveMemory: true})
	rec := Recommend(rated, 3)
	if len(rec) == 0 {
		t.Fatal("no recommendation for a CPU-only machine")
	}
	t.Logf("recommended: %v", rec)
}

func TestStreamFromSSD(t *testing.T) {
	// gpt-oss-120b (63 GB, 5 B active) on a 12 GB card with 32 GB of RAM:
	// too big for memory, but its experts can come from the SSD.
	p := hw.Profile{RAMTotal: 32 * hw.GiB, RAMAvail: 28 * hw.GiB, DiskFree: 2000 * hw.GiB, GPUs: []hw.GPU{{Name: "RTX 4070", Vendor: "nvidia", VRAM: 12 * hw.GiB}}}
	f := Estimate(p, 63*hw.GiB, 0, true, 117, 5.1, Options{ContextSize: 8192})
	if f.Level != Slow || !f.Stream || f.Split.GPU == 0 || f.Split.SSD == 0 {
		t.Fatalf("moe: %+v", f)
	}
	// A dense model that size cannot stream.
	if f := Estimate(p, 63*hw.GiB, 0, false, 70, 70, Options{ContextSize: 8192}); f.Level != TooBig || f.Stream {
		t.Fatalf("dense: %+v", f)
	}
}

func TestStreamTooSlow(t *testing.T) {
	// A 134 GB model with 12 B active would read ~5 GB per word: not offered.
	p := hw.Profile{RAMTotal: 32 * hw.GiB, RAMAvail: 28 * hw.GiB, DiskFree: 2000 * hw.GiB, GPUs: []hw.GPU{{Name: "RTX 4070", Vendor: "nvidia", VRAM: 12 * hw.GiB}}}
	if f := Estimate(p, 134*hw.GiB, 0, true, 220, 12, Options{ContextSize: 8192}); f.Level != TooBig {
		t.Fatalf("too slow to stream: %+v", f)
	}
}

// A 7 GB laptop without a card of its own: the tiny model runs best, but one
// that writes well and still runs comes first. The rest is offered as slower.
func TestRecommendForSmallLaptop(t *testing.T) {
	p := profile(0, 7*hw.GiB, 2900*hw.MiB, false)
	rec := Recommend(Rate(Builtin(), p, Options{ContextSize: 8192, SaveMemory: true}), 3)
	if len(rec) != 3 || rec[0] != "gemma-4-e2b" {
		t.Fatalf("recommended: %v", rec)
	}
}

// The engine places a model on the graphics card by itself, but only while
// nothing names a place for single tensors.
func TestArgsLeavePlacementToTheEngine(t *testing.T) {
	for _, m := range Builtin().Models {
		for _, a := range append(append([]string{}, m.Args...), m.Spec...) {
			switch a {
			case "-ot", "--override-tensor", "-ngl", "--n-cpu-moe", "--cpu-moe":
				t.Errorf("%s: %s turns off the automatic placement", m.ID, a)
			}
		}
	}
}
