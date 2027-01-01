package runner

import (
	"slices"
	"strings"
	"testing"

	"ivme/internal/gguf"
	"ivme/internal/library"
	"ivme/internal/tiers"
)

func TestSettingsFollowTheMemory(t *testing.T) {
	m := library.Model{ID: "m", Dir: "/m", Files: []string{"m.gguf"}, Size: 2 << 30,
		Info: gguf.Info{Layers: 30, HeadCountKV: 8, HeadCount: 8, Embedding: 2048, ContextLength: 131072}}
	if m.Info.KVBytesPerToken() == 0 {
		t.Fatal("the cache size of the test model is unknown")
	}
	args := func(ram uint64, m library.Model) string {
		p := Plans(m, Options{ContextSize: 8192, Machine: tiers.Machine{RAM: ram}})
		return strings.Join(p[0].Args, " ")
	}
	if a := args(12<<30, m); strings.Contains(a, "-cram") || !strings.Contains(a, "-c 8192") {
		t.Fatalf("plenty of memory: %s", a)
	}
	if a := args(4<<30, m); !strings.Contains(a, "-cram 256") || !strings.Contains(a, "-c 8192") {
		t.Fatalf("some memory: %s", a)
	}
	if a := args(2<<30+600<<20, m); !strings.Contains(a, "-cram 128") || !strings.Contains(a, "-c 4096") {
		t.Fatalf("little memory: %s", a)
	}
	m.Settings.Context = 16384
	if a := args(2<<30+600<<20, m); !strings.Contains(a, "-c 16384") {
		t.Fatalf("the user's own size must stay: %s", a)
	}
}

func TestThreadChoices(t *testing.T) {
	for cores, want := range map[int][]int{2: {1, 2}, 4: {2, 3, 4}, 12: {6, 9, 12}} {
		if got := threadChoices(cores); !slices.Equal(got, want) {
			t.Errorf("%d cores: %v", cores, got)
		}
	}
}
