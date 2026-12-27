package hw

import "testing"

// A laptop with a Ryzen 5 3500U whose driver reports "Unknown AMD GPU": the
// graphics part shares the RAM and must not count as a card of its own.
func TestUnknownIntegratedGPU(t *testing.T) {
	for name, p := range map[string]Profile{
		"registry": {CPU: "AMD Ryzen 5 3500U", GPUs: []GPU{{Name: "AMD Radeon(TM) Vega 8 Graphics", Vendor: "amd", Shared: true}}},
		"cpu name": {CPU: "AMD Ryzen 5 3500U with Radeon Vega Mobile Gfx"},
	} {
		devs := ParseListDevices("Available devices:\n  Vulkan0: Unknown AMD GPU (4295 MiB, 1022 MiB free)\n")
		p.ApplyEngineDevices(devs)
		if g, ok := p.MainGPU(); !ok || !g.Shared || p.GPUMemory() != 0 {
			t.Errorf("%s: %+v", name, g)
		}
	}
	// A real card that is not known by name stays a card.
	p := Profile{CPU: "AMD Ryzen 7 5800X", GPUs: []GPU{{Name: "AMD Radeon RX 6800", Vendor: "amd"}}}
	p.ApplyEngineDevices(ParseListDevices("  Vulkan0: Unknown AMD GPU (16368 MiB, 15000 MiB free)\n"))
	if g, _ := p.MainGPU(); g.Shared || g.Name != "AMD Radeon RX 6800" || p.GPUMemory() == 0 {
		t.Errorf("card: %+v", g)
	}
}

func TestFreeRAM(t *testing.T) {
	for avail, want := range map[uint64]uint64{16 * GiB: 16*GiB - 1536*MiB, 2 * GiB: 1536 * MiB, 400 * MiB: 0} {
		if got := (Profile{RAMAvail: avail}).FreeRAM(); got != want {
			t.Errorf("%d: %d, want %d", avail/MiB, got/MiB, want/MiB)
		}
	}
}
