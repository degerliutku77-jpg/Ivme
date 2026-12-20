package tiers

import "testing"

const GB = 1 << 30

func TestPlan(t *testing.T) {
	// Small model: all on the graphics card.
	s := Plan(Model{Size: 5 * GB, KV: GB}, Machine{VRAM: 12 * GB, RAM: 16 * GB})
	if s.GPU != 6*GB || s.RAM != 0 || s.SSD != 0 || s.CPUMoE != -1 {
		t.Fatalf("small: %+v", s)
	}
	// 66 GB MoE on a 24 GB card with 32 GB of RAM: shared layers and some
	// experts on the card, experts in RAM, the rest streamed from the SSD.
	m := Model{Size: 66 * GB, ExpertShare: 0.9, ExpertLayers: 48, KV: GB}
	s = Plan(m, Machine{VRAM: 24 * GB, RAM: 32 * GB})
	if s.CPUMoE <= 0 || s.CPUMoE >= 48 || !s.MoE {
		t.Fatalf("moe layers: %+v", s)
	}
	if s.GPU > 24*GB || s.RAM != 32*GB || s.SSD == 0 || s.GPU-m.KV+s.RAM+s.SSD != m.Size {
		t.Fatalf("moe split: %+v", s)
	}
	// The same model with plenty of RAM needs no disk.
	if s := Plan(m, Machine{VRAM: 24 * GB, RAM: 96 * GB}); s.SSD != 0 {
		t.Fatalf("enough ram: %+v", s)
	}
	// MoE that fits on the card keeps every expert there.
	if s := Plan(Model{Size: 12 * GB, ExpertShare: 0.9, ExpertLayers: 24, KV: GB}, Machine{VRAM: 16 * GB, RAM: 16 * GB}); s.CPUMoE != 0 || s.GPU != 13*GB {
		t.Fatalf("fits: %+v", s)
	}
	// No graphics card: RAM, then disk.
	if s := Plan(Model{Size: 40 * GB, ExpertShare: 0.9, ExpertLayers: 40}, Machine{RAM: 30 * GB}); s.GPU != 0 || s.RAM != 30*GB || s.SSD != 10*GB || s.CPUMoE != -1 {
		t.Fatalf("cpu: %+v", s)
	}
	// Dense model too big for the card: layers split, rest in RAM.
	if s := Plan(Model{Size: 20 * GB, KV: GB}, Machine{VRAM: 8 * GB, RAM: 32 * GB}); s.GPU == 0 || s.GPU > 8*GB || s.RAM == 0 || s.SSD != 0 {
		t.Fatalf("dense: %+v", s)
	}
	// Shared layers alone are too big for the card: experts are not split.
	if s := Plan(Model{Size: 200 * GB, ExpertShare: 0.9, ExpertLayers: 60, KV: GB}, Machine{VRAM: 8 * GB, RAM: 64 * GB}); s.CPUMoE != -1 {
		t.Fatalf("tiny card: %+v", s)
	}
}
