// Package hw builds a profile of the machine: CPU, memory, GPUs and free disk.
package hw

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"

	"ivme/internal/platform"
)

const (
	MiB = 1 << 20
	GiB = 1 << 30
)

// GPU describes one accelerator.
type GPU struct {
	Name     string `json:"name"`
	Vendor   string `json:"vendor"` // nvidia, amd, intel, apple, other
	VRAM     uint64 `json:"vram"`
	VRAMFree uint64 `json:"vramFree,omitempty"`
	Shared   bool   `json:"shared"` // integrated / unified memory
	Source   string `json:"source"` // where the numbers came from
	Device   string `json:"device,omitempty"`
}

// Profile is what the recommender uses.
type Profile struct {
	OS       string `json:"os"`
	Arch     string `json:"arch"`
	CPU      string `json:"cpu"`
	Cores    int    `json:"cores"`
	RAMTotal uint64 `json:"ramTotal"`
	RAMAvail uint64 `json:"ramAvail"`
	GPUs     []GPU  `json:"gpus"`
	DiskFree uint64 `json:"diskFree"`
	DiskPath string `json:"diskPath"`
	Fake     bool   `json:"fake,omitempty"`
}

// Detect profiles the current machine. dataDir is used for the free space check.
func Detect(dataDir string) Profile {
	if p, ok := fakeProfile(dataDir); ok {
		return p
	}
	p := Profile{
		OS:       runtime.GOOS,
		Arch:     runtime.GOARCH,
		Cores:    runtime.NumCPU(),
		DiskPath: dataDir,
	}
	p.CPU = strings.TrimSpace(cpuName())
	p.RAMTotal, p.RAMAvail = memory()
	p.DiskFree = diskFree(dataDir)
	gpus := nvidiaSMI()
	for _, g := range osGPUs(p.RAMTotal) {
		if g.Vendor == "nvidia" && len(gpus) > 0 {
			continue // nvidia-smi already gave exact numbers
		}
		gpus = append(gpus, g)
	}
	p.GPUs = dedupe(gpus)
	sortGPUs(p.GPUs)
	return p
}

// MainGPU returns the GPU models will run on, if any.
func (p Profile) MainGPU() (GPU, bool) {
	if len(p.GPUs) == 0 {
		return GPU{}, false
	}
	return p.GPUs[0], true
}

// GPUMemory is the memory a model can use on the main GPU.
func (p Profile) GPUMemory() uint64 {
	g, ok := p.MainGPU()
	if !ok {
		return 0
	}
	if g.Shared {
		// Integrated and unified memory comes out of system RAM.
		if g.Vendor == "apple" {
			return p.RAMTotal * 2 / 3
		}
		return 0
	}
	if g.VRAMFree > 0 && g.VRAMFree < g.VRAM {
		return g.VRAMFree
	}
	return g.VRAM
}

// ApplyEngineDevices replaces the GPU list with what the inference engine reports.
// The engine is the source of truth because it is what will actually be used.
func (p *Profile) ApplyEngineDevices(devs []GPU) {
	if len(devs) == 0 || p.Fake {
		return
	}
	byName := map[string]GPU{}
	for _, g := range p.GPUs {
		byName[normalize(g.Name)] = g
	}
	out := make([]GPU, 0, len(devs))
	for _, d := range devs {
		old, ok := byName[normalize(d.Name)]
		if !ok {
			// Some drivers do not know the name of their own chip ("Unknown
			// AMD GPU"). With one card of that maker, Windows knows better.
			if strings.Contains(strings.ToLower(d.Name), "unknown") {
				if old, ok = p.onlyGPU(d.Vendor); ok {
					d.Name = old.Name
				}
			}
		}
		if ok {
			if d.Vendor == "other" {
				d.Vendor = old.Vendor
			}
			if old.Shared {
				d.Shared = true
			}
		}
		if d.Vendor == "other" {
			d.Vendor = vendorOf(d.Name)
		}
		if isIntegratedName(d.Name) || d.Vendor == "apple" || strings.Contains(strings.ToLower(d.Name), "unknown") && strings.Contains(strings.ToLower(p.CPU), "with radeon") {
			d.Shared = true
		}
		out = append(out, d)
	}
	sortGPUs(out)
	p.GPUs = out
}

// onlyGPU returns the card of a maker when there is exactly one.
func (p Profile) onlyGPU(vendor string) (GPU, bool) {
	var found []GPU
	for _, g := range p.GPUs {
		if g.Vendor == vendor && vendor != "other" {
			found = append(found, g)
		}
	}
	if len(found) != 1 {
		return GPU{}, false
	}
	return found[0], true
}

// Memory returns the total and the free system memory right now.
func Memory() (total, avail uint64) { return memory() }

// FreeRAM is what a model may take of the memory that is free now. Something
// stays for other programs: less on small machines, which have little.
func (p Profile) FreeRAM() uint64 {
	keep := min(max(p.RAMAvail/4, 512*MiB), 1536*MiB)
	if p.RAMAvail <= keep {
		return 0
	}
	return p.RAMAvail - keep
}

var listDeviceRe = regexp.MustCompile(`^\s*([A-Za-z]+[0-9]+):\s+(.+?)\s+\((\d+) MiB,\s*(\d+) MiB free\)`)

// ParseListDevices reads the output of `llama-server --list-devices`.
func ParseListDevices(out string) []GPU {
	var gpus []GPU
	for _, line := range strings.Split(out, "\n") {
		m := listDeviceRe.FindStringSubmatch(strings.TrimRight(line, "\r"))
		if m == nil {
			continue
		}
		total, _ := strconv.ParseUint(m[3], 10, 64)
		free, _ := strconv.ParseUint(m[4], 10, 64)
		name := m[2]
		if strings.EqualFold(name, "llvmpipe") || strings.Contains(strings.ToLower(name), "llvmpipe") {
			continue // software rasterizer, not a real GPU
		}
		gpus = append(gpus, GPU{
			Name:     name,
			Vendor:   vendorOf(name),
			VRAM:     total * MiB,
			VRAMFree: free * MiB,
			Source:   "engine",
			Device:   m[1],
		})
	}
	return gpus
}

func nvidiaSMI() []GPU {
	path, err := exec.LookPath("nvidia-smi")
	if err != nil {
		if runtime.GOOS == "windows" {
			p := `C:\Windows\System32\nvidia-smi.exe`
			if _, e := os.Stat(p); e != nil {
				return nil
			}
			path = p
		} else {
			return nil
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, "--query-gpu=name,memory.total,memory.free", "--format=csv,noheader,nounits")
	platform.HideWindow(cmd)
	out, err := cmd.Output()
	if err != nil {
		return nil
	}
	var gpus []GPU
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Split(line, ",")
		if len(f) < 3 {
			continue
		}
		total, e1 := strconv.ParseUint(strings.TrimSpace(f[1]), 10, 64)
		free, _ := strconv.ParseUint(strings.TrimSpace(f[2]), 10, 64)
		if e1 != nil {
			continue
		}
		gpus = append(gpus, GPU{
			Name:     strings.TrimSpace(f[0]),
			Vendor:   "nvidia",
			VRAM:     total * MiB,
			VRAMFree: free * MiB,
			Source:   "nvidia-smi",
		})
	}
	return gpus
}

func vendorOf(name string) string {
	n := strings.ToLower(name)
	switch {
	case strings.Contains(n, "nvidia") || strings.Contains(n, "geforce") || strings.Contains(n, "quadro") || strings.Contains(n, "rtx") || strings.Contains(n, "tesla"):
		return "nvidia"
	case strings.Contains(n, "amd") || strings.Contains(n, "radeon") || strings.Contains(n, "ati "):
		return "amd"
	case strings.Contains(n, "intel") || strings.Contains(n, "arc ") || strings.Contains(n, "iris") || strings.Contains(n, "uhd"):
		return "intel"
	case strings.Contains(n, "apple") || strings.Contains(n, "metal") || strings.HasPrefix(n, "mtl"):
		return "apple"
	}
	return "other"
}

func isIntegratedName(name string) bool {
	n := strings.ToLower(name)
	for _, s := range []string{"uhd graphics", "iris", "hd graphics", "vega 11", "vega 10 graphics", "vega 9", "vega 8", "vega 7 ", "vega 6", "vega 3", "vega mobile", "radeon graphics", "780m", "760m", "680m", "660m", "890m", "880m", "8060s", "radeon(tm) graphics", "apple"} {
		if strings.Contains(n, s) {
			return true
		}
	}
	return false
}

func normalize(s string) string {
	s = strings.ToLower(s)
	s = strings.NewReplacer("(r)", "", "(tm)", "", "nvidia ", "", "amd ", "").Replace(s)
	return strings.Join(strings.Fields(s), " ")
}

func dedupe(in []GPU) []GPU {
	seen := map[string]bool{}
	var out []GPU
	for _, g := range in {
		k := normalize(g.Name)
		if k == "" || seen[k] || isVirtual(g.Name) {
			continue
		}
		seen[k] = true
		out = append(out, g)
	}
	return out
}

func isVirtual(name string) bool {
	n := strings.ToLower(name)
	for _, s := range []string{"basic display", "basic render", "remote display", "virtual", "parsec", "meta virtual", "citrix", "vmware", "virtualbox", "hyper-v", "llvmpipe"} {
		if strings.Contains(n, s) {
			return true
		}
	}
	return false
}

// sortGPUs puts the best device first: dedicated before shared, then by memory.
func sortGPUs(g []GPU) {
	sort.SliceStable(g, func(i, j int) bool {
		if g[i].Shared != g[j].Shared {
			return !g[i].Shared
		}
		return g[i].VRAM > g[j].VRAM
	})
}

// fakeProfile lets developers preview other machines: IVME_FAKE_HW=<preset|json>.
func fakeProfile(dataDir string) (Profile, bool) {
	v := os.Getenv("IVME_FAKE_HW")
	if v == "" {
		return Profile{}, false
	}
	presets := map[string]Profile{
		"gtx1080ti": {OS: "windows", Arch: "amd64", CPU: "Intel(R) Core(TM) i7-8700K CPU @ 3.70GHz", Cores: 12, RAMTotal: 16 * GiB, RAMAvail: 11 * GiB,
			GPUs: []GPU{{Name: "NVIDIA GeForce GTX 1080 Ti", Vendor: "nvidia", VRAM: 11 * GiB, VRAMFree: 10*GiB + 500*MiB, Source: "preset"}}},
		"laptop": {OS: "windows", Arch: "amd64", CPU: "AMD Ryzen 5 3500U with Radeon Vega Mobile Gfx", Cores: 8, RAMTotal: 7 * GiB, RAMAvail: 1200 * MiB,
			GPUs: []GPU{{Name: "AMD Radeon(TM) Vega 8 Graphics", Vendor: "amd", VRAM: 1 * GiB, Shared: true, Source: "preset"}}},
		"rtx4090": {OS: "linux", Arch: "amd64", CPU: "AMD Ryzen 9 7950X 16-Core Processor", Cores: 32, RAMTotal: 64 * GiB, RAMAvail: 58 * GiB,
			GPUs: []GPU{{Name: "NVIDIA GeForce RTX 4090", Vendor: "nvidia", VRAM: 24 * GiB, VRAMFree: 23 * GiB, Source: "preset"}}},
		"m3": {OS: "darwin", Arch: "arm64", CPU: "Apple M3 Pro", Cores: 12, RAMTotal: 36 * GiB, RAMAvail: 20 * GiB,
			GPUs: []GPU{{Name: "Apple M3 Pro", Vendor: "apple", VRAM: 36 * GiB, Shared: true, Source: "preset"}}},
		"cpu": {OS: "linux", Arch: "amd64", CPU: "Intel(R) Core(TM) i5-8250U CPU @ 1.60GHz", Cores: 8, RAMTotal: 8 * GiB, RAMAvail: 5 * GiB},
	}
	p, ok := presets[v]
	if !ok {
		if err := json.Unmarshal([]byte(v), &p); err != nil {
			return Profile{}, false
		}
	}
	p.Fake = true
	p.DiskPath = dataDir
	if p.DiskFree == 0 {
		p.DiskFree = diskFree(dataDir)
	}
	return p, true
}

// DiskFree is the free space on the drive holding dir, without the rest of
// the hardware scan (which runs nvidia-smi and can take seconds).
func DiskFree(dir string) uint64 {
	if p, ok := fakeProfile(dir); ok {
		return p.DiskFree
	}
	return diskFree(dir)
}
