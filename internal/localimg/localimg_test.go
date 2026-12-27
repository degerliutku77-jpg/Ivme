package localimg

import (
	"archive/zip"
	"context"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"ivme/internal/download"
	"ivme/internal/engine"
	"ivme/internal/hw"
)

// The names below follow the release workflow of stable-diffusion.cpp.
var release = engine.Release{Tag: "master-700-abc1234", Published: time.Now(), Assets: []engine.Asset{
	{Name: "cudart-sd-bin-win-cu12-x64.zip"},
	{Name: "sd-master-abc1234-bin-Darwin-macOS-15.7-arm64.zip"},
	{Name: "sd-master-abc1234-bin-Linux-Ubuntu-24.04-x86_64-cuda12.zip"},
	{Name: "sd-master-abc1234-bin-Linux-Ubuntu-24.04-x86_64-rocm-7.2.zip"},
	{Name: "sd-master-abc1234-bin-Linux-Ubuntu-24.04-x86_64-vulkan.zip"},
	{Name: "sd-master-abc1234-bin-Linux-Ubuntu-24.04-x86_64.zip"},
	{Name: "sd-master-abc1234-bin-win-cpu-x64.zip"},
	{Name: "sd-master-abc1234-bin-win-cuda12-x64.zip"},
	{Name: "sd-master-abc1234-bin-win-rocm-7.1-x64.zip"},
	{Name: "sd-master-abc1234-bin-win-vulkan-x64.zip"},
}}

func TestPick(t *testing.T) {
	for _, c := range []struct{ goos, arch, backend, want string }{
		{"windows", "amd64", "vulkan", "win-vulkan-x64.zip"},
		{"windows", "amd64", "cuda", "win-cuda12-x64.zip cudart-sd-bin-win-cu12-x64.zip"},
		{"windows", "amd64", "cpu", "win-cpu-x64.zip"},
		{"windows", "arm64", "vulkan", "win-cpu-x64.zip"},
		{"linux", "amd64", "vulkan", "Linux-Ubuntu-24.04-x86_64-vulkan.zip"},
		{"linux", "amd64", "cpu", "Linux-Ubuntu-24.04-x86_64.zip"},
		{"darwin", "arm64", "metal", "Darwin-macOS-15.7-arm64.zip"},
		{"linux", "arm64", "cpu", ""},
	} {
		_, assets, err := Pick([]engine.Release{release}, c.goos, c.arch, c.backend)
		var got []string
		for _, a := range assets {
			got = append(got, strings.TrimPrefix(a.Name, "sd-master-abc1234-bin-"))
		}
		if strings.Join(got, " ") != c.want || (err != nil) != (c.want == "") {
			t.Errorf("%+v: %v %v", c, got, err)
		}
		// Every guessed name is one the project really publishes.
		for _, n := range guessNames(release.Tag, c.goos, c.arch, c.backend) {
			if !slices.ContainsFunc(release.Assets, func(a engine.Asset) bool { return a.Name == n }) {
				t.Errorf("%+v: guessed %s", c, n)
			}
		}
	}
}

func TestFitAndRecommend(t *testing.T) {
	gpu := func(gb uint64) []hw.GPU { return []hw.GPU{{Name: "x", VRAM: gb * hw.GiB}} }
	for _, c := range []struct {
		p    hw.Profile
		best string
	}{
		{hw.Profile{RAMTotal: 16 * hw.GiB}, "sd-turbo"},
		{hw.Profile{RAMTotal: 16 * hw.GiB, GPUs: gpu(6)}, "z-image-q4"},
		{hw.Profile{RAMTotal: 32 * hw.GiB, GPUs: gpu(12)}, "z-image-q8"},
		{hw.Profile{RAMTotal: 6 * hw.GiB, GPUs: gpu(12)}, "sd-turbo"},
	} {
		if got := Recommend(c.p); got != c.best {
			t.Errorf("%+v: %s, want %s", c.p, got, c.best)
		}
	}
	if m, _ := ByID("z-image-q4"); m.Fit(hw.Profile{RAMTotal: 4 * hw.GiB}) != "no" || m.Fit(hw.Profile{RAMTotal: 16 * hw.GiB}) != "slow" {
		t.Error("fit")
	}
}

func TestRemoveKeepsSharedFiles(t *testing.T) {
	dir := t.TempDir()
	q4, _ := ByID("z-image-q4")
	q8, _ := ByID("z-image-q8")
	for _, f := range append(slices.Clone(q4.Files), q8.Files...) {
		os.WriteFile(filepath.Join(dir, f.Name), nil, 0o600)
	}
	if err := q8.Remove(dir); err != nil {
		t.Fatal(err)
	}
	if _, ok := q4.Locate([]string{dir}); !ok {
		t.Fatal("the other model lost its files")
	}
	q4.Remove(dir)
	if left, _ := os.ReadDir(dir); len(left) != 0 {
		t.Fatalf("left behind: %v", left)
	}
}

// script installs a stand-in for sd-cli.
func script(t *testing.T, body string) *Engine {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("uses a shell script")
	}
	data := t.TempDir()
	archive := filepath.Join(data, "sd-master-abc1234-bin-Linux-Ubuntu-24.04-x86_64-vulkan.zip")
	f, _ := os.Create(archive)
	zw := zip.NewWriter(f)
	w, _ := zw.Create("sd-cli")
	w.Write([]byte("#!/bin/sh\n" + body))
	zw.Close()
	f.Close()
	e := New(data)
	job := e.InstallJob(release, []engine.Asset{{Name: filepath.Base(archive)}})
	os.MkdirAll(filepath.Dir(job.Tasks[0].Dest), 0o755)
	os.Rename(archive, job.Tasks[0].Dest)
	if err := job.OnDone(&download.Job{Tasks: job.Tasks}); err != nil {
		t.Fatal(err)
	}
	if again, ok := New(data).Current(); !ok || again.Backend != "vulkan" {
		t.Fatalf("not found after a restart: %+v", again)
	}
	return e
}

const drawing = `for a; do [ "$last" = --output ] && out=$a; [ "$last" = --preview-path ] && pre=$a; last=$a; done
printf '\211PNG\r\n\032\nIEND\256B\140\202' > "$pre"
printf '[INFO ] loading\n  |>      | 0/8 - 1.00s/it'
printf '\r  |===>      | 3/8 - 1.00s/it'
sleep 1
printf '\r  |==========| 8/8 - 1.00s/it\n'
cp "$pre" "$out"
`

func TestMake(t *testing.T) {
	e := script(t, drawing)
	m, _ := ByID("z-image-q4")
	done := make(chan error, 1)
	var pic []byte
	go func() {
		var err error
		pic, err = e.Make(context.Background(), Request{Model: m, Prompt: "--kedi", Log: filepath.Join(t.TempDir(), "x", "images.log")})
		done <- err
	}()
	time.Sleep(700 * time.Millisecond)
	if p := e.Progress(); !p.Busy || p.Phase != "draw" || p.Step != 3 || p.Steps != 8 || p.Preview != 1 {
		t.Errorf("progress: %+v", p)
	}
	if !wholePNG(e.Preview()) {
		t.Error("no preview")
	}
	if _, err := e.Make(context.Background(), Request{Model: m}); err != ErrBusy {
		t.Errorf("second picture: %v", err)
	}
	if err := <-done; err != nil || !wholePNG(pic) {
		t.Fatalf("%v %q", err, pic)
	}
	if p := e.Progress(); p.Busy {
		t.Errorf("still busy: %+v", p)
	}
}

func TestMakeFailsAndStops(t *testing.T) {
	m, _ := ByID("sd-turbo")
	e := script(t, "echo '[I] fine'; echo '[E] cannot read model family --- main.cpp:841'; echo '[E] later'; exit 1")
	if _, err := e.Make(context.Background(), Request{Model: m}); err == nil || !strings.HasSuffix(err.Error(), "cannot read model family") {
		t.Errorf("reason: %v", err)
	}
	e = script(t, "exec sleep 30")
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := e.Make(ctx, Request{Model: m}); err != context.DeadlineExceeded || time.Since(start) > 3*time.Second {
		t.Errorf("stop: %v after %s", err, time.Since(start))
	}
}

func TestSizes(t *testing.T) {
	for _, m := range Models {
		for _, a := range []string{"", "1:1", "3:2", "2:3", "16:9", "9:16"} {
			for _, small := range []bool{true, false} {
				w, h := m.size(a, small)
				step := 16
				if m.Base == 512 {
					step = 64
				}
				if w%step != 0 || h%step != 0 || (a == "9:16" || a == "2:3") != (h > w) {
					t.Errorf("%s %s: %dx%d", m.ID, a, w, h)
				}
			}
		}
	}
}

// With a graphics driver that cannot run the engine, the picture is made
// without the card.
func TestMakeBrokenDriver(t *testing.T) {
	m, _ := ByID("sd-turbo")
	e := script(t, `if [ "$GGML_VK_VISIBLE_DEVICES" != , ]; then
echo 'ggml_vulkan: shader module creation failed for mul_f32: vk::Device::createShaderModule: ErrorInitializationFailed'
exit 9
fi
`+drawing)
	if pic, err := e.Make(context.Background(), Request{Model: m}); err != nil || !wholePNG(pic) {
		t.Fatalf("%d bytes, %v", len(pic), err)
	}
}
