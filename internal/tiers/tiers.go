// Package tiers decides where a model's weights live: the graphics card,
// system memory, or the disk they are read from.
//
// Most large open models are mixtures of experts: only a few experts work
// for each token. The shared layers, the attention cache and as many experts
// as fit go to the graphics card. The other experts stay memory-mapped from
// the model file: the system keeps the ones in use in RAM and reads the rest
// from the SSD when a token needs them.
package tiers

// Model describes the weights to place.
type Model struct {
	Size         uint64  // bytes of weights
	ExpertShare  float64 // part of Size in expert tensors, 0 for dense models
	ExpertLayers int     // layers with experts; 0 places experts as one block
	KV           uint64  // attention cache for the chosen context
}

// Machine is the memory available to the model.
type Machine struct {
	VRAM uint64 // usable graphics memory, 0 for none (or unified memory)
	RAM  uint64 // system memory the model can use
}

// Split is where the model lives.
type Split struct {
	GPU uint64 `json:"gpu"` // weights and cache on the graphics card
	RAM uint64 `json:"ram"` // weights kept in system memory
	SSD uint64 `json:"ssd"` // weights read from the disk as needed
	// CPUMoE is the number of layers whose experts stay off the graphics
	// card (llama.cpp's --n-cpu-moe), or -1 when the experts are not split.
	CPUMoE int `json:"cpuMoe"`
	// MoE reports a mixture-of-experts layout: only part of the RAM and SSD
	// weights is read per token, so spilling costs far less speed.
	MoE bool `json:"moe,omitempty"`
}

// overhead is the graphics memory the engine needs besides the weights.
func overhead(size uint64) uint64 { return 350<<20 + size/50 }

// Plan places m on mc.
func Plan(m Model, mc Machine) Split {
	s := Split{CPUMoE: -1}
	moe := m.ExpertShare > 0.2 && m.ExpertShare < 1
	s.MoE = moe
	if mc.VRAM > 0 && m.Size+m.KV+overhead(m.Size) <= mc.VRAM {
		s.GPU = m.Size + m.KV
		if moe {
			s.CPUMoE = 0
		}
		return s
	}
	rest := m.Size // weights not on the graphics card
	if moe && mc.VRAM > 0 {
		experts := uint64(float64(m.Size) * m.ExpertShare)
		shared := m.Size - experts
		base := shared + m.KV + overhead(m.Size)
		if base <= mc.VRAM {
			room := mc.VRAM - base
			onGPU := experts
			if m.ExpertLayers > 0 {
				per := experts / uint64(m.ExpertLayers)
				n := m.ExpertLayers
				if per > 0 && room/per < uint64(n) {
					n = int(room / per)
				}
				s.CPUMoE = m.ExpertLayers - n
				onGPU = per * uint64(n)
			} else if room < experts {
				onGPU = room
			}
			s.GPU = shared + onGPU + m.KV
			rest = experts - onGPU
		}
	} else if mc.VRAM > 0 {
		// Dense model: whole layers go to the graphics card until it is full.
		if room := mc.VRAM; room > m.KV+overhead(m.Size) {
			onGPU := room - m.KV - overhead(m.Size)
			if onGPU > m.Size {
				onGPU = m.Size
			}
			s.GPU = onGPU + m.KV
			rest = m.Size - onGPU
		}
	}
	s.RAM = rest
	if s.RAM > mc.RAM {
		s.RAM = mc.RAM
	}
	s.SSD = rest - s.RAM
	return s
}
