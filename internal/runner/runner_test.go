package runner

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"ivme/internal/engine"
	"ivme/internal/gguf"
	"ivme/internal/library"
	"ivme/internal/tiers"
)

// setup builds the fake server into a temporary engine folder.
func setup(t *testing.T) (*engine.Engine, string) {
	t.Helper()
	data := t.TempDir()
	dir := filepath.Join(data, "engine", "fake")
	os.MkdirAll(dir, 0o755)
	name := "llama-server"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	out := filepath.Join(dir, name)
	cmd := exec.Command("go", "build", "-o", out, "ivme/tools/fakellama")
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("building fake server: %v", err)
	}
	b, _ := json.Marshal(engine.Installed{Tag: "fake", Backend: "vulkan", Server: "fake/" + name})
	os.WriteFile(filepath.Join(data, "engine", "current.json"), b, 0o644)
	return engine.New(data), data
}

func model(t *testing.T, dir, id string) library.Model {
	p := filepath.Join(dir, id+".gguf")
	os.WriteFile(p, (&gguf.Builder{}).Str("general.architecture", "llama").Bytes(), 0o644)
	return library.Model{ID: id, Name: id, Files: []string{p}}
}

func TestEnsureFallbackSwitchAndBench(t *testing.T) {
	eng, data := setup(t)
	devs, err := eng.Devices(context.Background())
	if err != nil || len(devs) != 1 || devs[0].Name != "Fake GPU" {
		t.Fatalf("devices: %v %v", devs, err)
	}
	// The first plan uses a quantized KV cache; make the engine reject it.
	t.Setenv("FAKE_FAIL_ON", "-ctk")
	r := New(eng, func() Options { return Options{ContextSize: 8192, SaveMemory: true} })
	a := model(t, data, "alpha")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := r.Ensure(ctx, a); err != nil {
		t.Fatalf("ensure: %v\n%s", err, strings.Join(r.Logs(50), "\n"))
	}
	st := r.Status()
	if st.State != Ready || st.Attempt != 2 || st.Profile != "standard" {
		t.Fatalf("status: %+v", st)
	}
	res, err := r.Bench(ctx)
	if err != nil || res.Generate != 42.5 {
		t.Fatalf("bench: %+v %v", res, err)
	}

	b := model(t, data, "beta")
	if err := r.Ensure(ctx, b); err != nil {
		t.Fatal(err)
	}
	if m, st := r.Current(); m.ID != "beta" || st != Ready {
		t.Fatalf("switch failed: %s %s", m.ID, st)
	}
	r.Stop()
	if r.Status().State != Stopped {
		t.Fatal("not stopped")
	}
}

func TestEnsureReportsMissingFile(t *testing.T) {
	eng, _ := setup(t)
	r := New(eng, func() Options { return Options{} })
	err := r.Ensure(context.Background(), library.Model{ID: "x", Files: []string{"/nonexistent/x.gguf"}})
	if err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("err = %v", err)
	}
}

func TestConcurrentEnsureSameModel(t *testing.T) {
	eng, data := setup(t)
	t.Setenv("FAKE_LOAD_MS", "600")
	r := New(eng, func() Options { return Options{} })
	m := model(t, data, "gamma")
	errs := make(chan error, 3)
	for i := 0; i < 3; i++ {
		go func() { errs <- r.Ensure(context.Background(), m) }()
	}
	for i := 0; i < 3; i++ {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	if st := r.Status(); st.Attempt != 1 {
		t.Fatalf("model loaded more than once: %+v", st)
	}
	r.Stop()
}

func TestPlans(t *testing.T) {
	old := fileExists
	defer func() { fileExists = old }()
	fileExists = func(string) bool { return true }
	defer func() {
		// A lost picture file must not stop the model from starting.
		fileExists = func(string) bool { return false }
		m := library.Model{ID: "m", Files: []string{"/x.gguf"}, MMProj: "/p.gguf"}
		for _, p := range append(Plans(m, Options{}), textPlan(m, Options{})...) {
			if strings.Contains(strings.Join(p.Args, " "), "--mmproj") {
				t.Errorf("plan %s asks for a missing file", p.Name)
			}
		}
		fileExists = func(string) bool { return true }
		if p := textPlan(m, Options{}); len(p) != 1 || strings.Contains(strings.Join(p[0].Args, " "), "--mmproj") {
			t.Errorf("text plan: %+v", p)
		}
	}()
	m := library.Model{ID: "m", Files: []string{"/x.gguf"}, MMProj: "/p.gguf", Settings: library.RunSettings{CPUMoE: 12, Context: 16384}}
	p := Plans(m, Options{ContextSize: 8192, SaveMemory: true})
	if len(p) != 4 {
		t.Fatalf("plans: %d", len(p))
	}
	first := strings.Join(p[0].Args, " ")
	for _, want := range []string{"--mmproj /p.gguf", "--n-cpu-moe 12", "-ctk q8_0", "-c 16384"} {
		if !strings.Contains(first, want) {
			t.Errorf("first plan %q lacks %q", first, want)
		}
	}
	if last := strings.Join(p[3].Args, " "); !strings.Contains(last, "-ngl 0") || !strings.Contains(last, "-c 4096") {
		t.Errorf("cpu plan: %q", last)
	}
}

func TestPlansUseCatalogFlags(t *testing.T) {
	m := library.Model{ID: "q", Files: []string{"/m.gguf"},
		Args: []string{"--load-mode", "mmap"}, Spec: []string{"--spec-type", "draft-mtp"}}
	plans := Plans(m, Options{ContextSize: 8192, SaveMemory: true})
	has := func(args []string, flag string) bool {
		for _, a := range args {
			if a == flag {
				return true
			}
		}
		return false
	}
	if !has(plans[0].Args, "--spec-type") {
		t.Fatal("first plan should try the speed-up")
	}
	for _, p := range plans {
		if !has(p.Args, "--load-mode") {
			t.Fatalf("plan %s lost the recommended flags", p.Name)
		}
		if p.Name != "fast" && has(p.Args, "--spec-type") {
			t.Fatalf("plan %s should drop the speed-up", p.Name)
		}
	}
	// Without memory saving the speed-up still gets its own first attempt.
	plans = Plans(m, Options{ContextSize: 8192})
	if plans[0].Name != "fast" || has(plans[0].Args, "-ctk") || !has(plans[0].Args, "--spec-type") {
		t.Fatalf("plans: %+v", plans)
	}
}

// A client that gives up while the model loads must not fail the load for
// the others, and the load keeps going for the next request.
func TestCanceledWaiterDoesNotFailOthers(t *testing.T) {
	eng, data := setup(t)
	t.Setenv("FAKE_LOAD_MS", "1200")
	r := New(eng, func() Options { return Options{ContextSize: 4096} })
	m := model(t, data, "delta")
	ctx1, cancel1 := context.WithCancel(context.Background())
	first := make(chan error, 1)
	go func() { first <- r.Ensure(ctx1, m) }()
	time.Sleep(200 * time.Millisecond)
	second := make(chan error, 1)
	go func() { second <- r.Ensure(context.Background(), m) }()
	time.Sleep(200 * time.Millisecond)
	cancel1()
	if err := <-first; err != context.Canceled {
		t.Fatalf("first: %v", err)
	}
	if err := <-second; err != nil {
		t.Fatalf("second should still get the model: %v", err)
	}
	if st := r.Status(); st.State != Ready || st.Attempt != 1 {
		t.Fatalf("status: %+v", st)
	}
	r.Stop()
}

func TestStopWhileLoading(t *testing.T) {
	eng, data := setup(t)
	t.Setenv("FAKE_LOAD_MS", "1500")
	r := New(eng, func() Options { return Options{} })
	m := model(t, data, "epsilon")
	done := make(chan error, 1)
	go func() { done <- r.Ensure(context.Background(), m) }()
	time.Sleep(300 * time.Millisecond)
	r.Stop()
	if err := <-done; err == nil {
		t.Fatal("Ensure should report the stop")
	}
	time.Sleep(200 * time.Millisecond)
	if st := r.Status(); st.State != Stopped {
		t.Fatalf("status: %+v", st)
	}
}

func TestTieredPlan(t *testing.T) {
	m := library.Model{ID: "big", Files: []string{"/big.gguf"}, Size: 60 << 30,
		Info: gguf.Info{Layers: 48, HeadCount: 32, HeadCountKV: 4, KeyLength: 128, Experts: 128, ExpertShare: 0.92, ExpertLayers: 48}}
	o := Options{Machine: tiers.Machine{VRAM: 22 << 30, RAM: 30 << 30}}
	p := Plans(m, o)
	if p[0].Name != "tiered" {
		t.Fatalf("first plan: %s", p[0].Name)
	}
	args := strings.Join(p[0].Args, " ")
	for _, want := range []string{"-ngl 999", "--n-cpu-moe ", "-fa on", "-c 32768"} {
		if !strings.Contains(args, want) {
			t.Errorf("tiered plan %q lacks %q", args, want)
		}
	}
	// A manual setting wins, and a model that fits needs no tiers.
	m.Settings.CPUMoE = 10
	if Plans(m, o)[0].Name == "tiered" {
		t.Error("tiered plan ignores the manual setting")
	}
	m.Settings.CPUMoE = 0
	m.Size = 8 << 30
	if Plans(m, o)[0].Name == "tiered" {
		t.Error("tiered plan for a model that fits")
	}
}

// Picking models quickly must end with the last one, without loading every
// one in between.
func TestSwitchNewestPickWins(t *testing.T) {
	eng, data := setup(t)
	t.Setenv("FAKE_LOAD_MS", "1500")
	r := New(eng, func() Options { return Options{} })
	defer r.Stop()
	errs := make(chan error, 3)
	begin := time.Now()
	for _, id := range []string{"one", "two", "three"} {
		m := model(t, data, id)
		go func() { errs <- r.Switch(m) }()
		time.Sleep(250 * time.Millisecond)
	}
	var ok int
	for range 3 {
		if err := <-errs; err == nil {
			ok++
		} else if err != ErrReplaced {
			t.Fatal(err)
		}
	}
	if m, st := r.Current(); ok != 1 || m.ID != "three" || st != Ready {
		t.Fatalf("ok=%d, %s is %s", ok, m.ID, st)
	}
	if d := time.Since(begin); d > 3500*time.Millisecond {
		t.Fatalf("took %v: the earlier models were loaded to the end", d)
	}
}

// A question waiting for a loading model gets it, whatever is picked meanwhile.
func TestSwitchKeepsModelARequestWaitsFor(t *testing.T) {
	eng, data := setup(t)
	t.Setenv("FAKE_LOAD_MS", "700")
	r := New(eng, func() Options { return Options{} })
	defer r.Stop()
	a, b := model(t, data, "asked"), model(t, data, "picked")
	unhold := r.Hold(a.ID)
	got := make(chan error, 1)
	go func() { got <- r.Ensure(context.Background(), a) }()
	time.Sleep(200 * time.Millisecond)
	if !r.Busy(b.ID) || r.Busy(a.ID) {
		t.Fatal("Busy should protect the loading model only")
	}
	sw := make(chan error, 1)
	go func() { sw <- r.Switch(b) }()
	if err := <-got; err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	if m, st := r.Current(); m.ID != "asked" || st != Ready {
		t.Fatalf("%s is %s, the waiting request lost its model", m.ID, st)
	}
	unhold()
	if err := <-sw; err != nil {
		t.Fatal(err)
	}
	if m, _ := r.Current(); m.ID != "picked" {
		t.Fatalf("switched to %s", m.ID)
	}
}

// A broken graphics driver must not keep a model from starting, and the next
// model should not run into it again.
func TestBrokenDriverFallsBack(t *testing.T) {
	defer func(d time.Duration) { basicTimeout = d }(basicTimeout)
	basicTimeout = 2 * time.Second
	for _, c := range []struct {
		bad, profile string
		attempts     int
		noGPU        bool
	}{{"new", "basic", 2, false}, {"all", "nogpu", 3, true}, {"hang", "nogpu", 3, true}} {
		t.Run(c.bad, func(t *testing.T) {
			eng, data := setup(t)
			t.Setenv("FAKE_BAD_DRIVER", c.bad)
			r := New(eng, func() Options { return Options{ContextSize: 8192, SaveMemory: true} })
			defer r.Stop()
			if err := r.Ensure(context.Background(), model(t, data, "one")); err != nil {
				t.Fatal(err)
			}
			if st := r.Status(); st.Profile != c.profile || st.Attempt != c.attempts || st.NoGPU != c.noGPU {
				t.Fatalf("first: %+v", st)
			}
			if err := r.Ensure(context.Background(), model(t, data, "two")); err != nil {
				t.Fatal(err)
			}
			if st := r.Status(); st.Profile != c.profile || !strings.Contains(strings.Join(st.Args, " "), "-c 8192") {
				t.Fatalf("second: %+v", st)
			}
			if n := strings.Count(strings.Join(r.Logs(0), "\n"), "failed:"); n != 0 {
				t.Fatalf("the second start failed %d times", n)
			}
		})
	}
}

// Numbers of Qwen4 35B-A3B UD-IQ2_XXS on an 11 GB card: its lookup table and
// its recurrent layers must not push the experts off the card.
func TestTableStaysOffTheCard(t *testing.T) {
	m := library.Model{ID: "q", Files: []string{"/1.gguf", "/2.gguf"}, Size: 23916876064,
		Info: gguf.Info{Layers: 41, HeadCount: 16, HeadCountKV: 2, KeyLength: 256, ValueLength: 256, Experts: 256, ExpertShare: 0.843, ExpertLayers: 41},
		Args: []string{"--lazy-mode", "on"}}
	o := Options{Machine: tiers.Machine{VRAM: 9762 << 20, RAM: 11 << 30}}
	before := Tiers(m, o)
	m.Weights = gguf.Weights{Total: 23905869343, Experts: 10200547328, Table: 11520258067, ExpertLayers: 41, KVLayers: 11}
	sp := Tiers(m, o)
	if before.CPUMoE != 36 || sp.CPUMoE > 18 || sp.CPUMoE < 10 {
		t.Fatalf("layers with experts off the card: %d, now %d", before.CPUMoE, sp.CPUMoE)
	}
	if sp.SSD != m.Weights.Table || sp.GPU > o.Machine.VRAM {
		t.Fatalf("split: %+v", sp)
	}
	if p := Plans(m, o); p[0].Name != "tiered" || !strings.Contains(strings.Join(p[0].Args, " "), "--n-cpu-moe "+strconv.Itoa(sp.CPUMoE)+" ") {
		t.Fatalf("first plan: %+v", p[0])
	}
}

// The reason of a failed start must not quote Ivme's notes on earlier ones.
func TestReasonIsFromTheLastAttempt(t *testing.T) {
	var b ring
	b.lines = []string{"error: out of memory", "[ivme] start 1 (fast) failed: error: out of memory", "[ivme] attempt 2 (safe): -m x", "loading", "threadpool init"}
	if got := b.reason(); got != "threadpool init" {
		t.Fatalf("reason: %q", got)
	}
}
