package engine

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func releases() []Release {
	day := func(d int) time.Time { return time.Date(2026, 12, d, 0, 0, 0, 0, time.UTC) }
	return []Release{
		{Tag: "b10816", Published: day(17), Assets: []Asset{
			{Name: "llama-b10816-bin-win-vulkan-x64.zip"},
			{Name: "llama-b10816-bin-win-cpu-x64.zip"},
			{Name: "llama-b10816-bin-win-cuda-12.4-x64.zip"},
			{Name: "llama-b10816-bin-win-cuda-13.1-x64.zip"},
			{Name: "cudart-llama-bin-win-cuda-12.4-x64.zip"},
			{Name: "cudart-llama-bin-win-cuda-13.1-x64.zip"},
			{Name: "llama-b10816-bin-ubuntu-vulkan-x64.tar.gz"},
			{Name: "llama-b10816-bin-ubuntu-x64.tar.gz"},
			{Name: "llama-b10816-bin-macos-arm64.tar.gz"},
			{Name: "llama-b10816-bin-macos-arm64-kleidiai.tar.gz"},
		}},
		{Tag: "v1.1.0", Published: day(1), Assets: nil},
	}
}

func TestPick(t *testing.T) {
	cases := []struct{ goos, arch, backend, want string }{
		{"windows", "amd64", "vulkan", "llama-b10816-bin-win-vulkan-x64.zip"},
		{"windows", "amd64", "cpu", "llama-b10816-bin-win-cpu-x64.zip"},
		{"linux", "amd64", "vulkan", "llama-b10816-bin-ubuntu-vulkan-x64.tar.gz"},
		{"linux", "amd64", "cpu", "llama-b10816-bin-ubuntu-x64.tar.gz"},
		{"darwin", "arm64", "metal", "llama-b10816-bin-macos-arm64.tar.gz"},
	}
	for _, c := range cases {
		_, assets, err := Pick(releases(), c.goos, c.arch, c.backend)
		if err != nil || assets[0].Name != c.want {
			t.Errorf("%s/%s/%s: %v %v", c.goos, c.arch, c.backend, assets, err)
		}
	}
	_, assets, err := Pick(releases(), "windows", "amd64", "cuda")
	if err != nil || len(assets) != 2 || assets[0].Name != "llama-b10816-bin-win-cuda-12.4-x64.zip" || assets[1].Name != "cudart-llama-bin-win-cuda-12.4-x64.zip" {
		t.Errorf("cuda: %v %v", assets, err)
	}
	if ResolveBackend("auto", "windows", "amd64") != "vulkan" || ResolveBackend("auto", "darwin", "arm64") != "metal" {
		t.Error("ResolveBackend")
	}
}

func TestExtractAndFindServer(t *testing.T) {
	dir := t.TempDir()
	// zip with a Windows style layout
	zp := filepath.Join(dir, "a.zip")
	zf, _ := os.Create(zp)
	zw := zip.NewWriter(zf)
	w, _ := zw.Create("llama-server.exe")
	w.Write([]byte("MZ"))
	w, _ = zw.Create("ggml-vulkan.dll")
	w.Write([]byte("MZ"))
	zw.Close()
	zf.Close()
	out := filepath.Join(dir, "win")
	if err := Extract(zp, out); err != nil {
		t.Fatal(err)
	}
	if s, prefix, err := FindServer(out); err != nil || filepath.Base(s) != "llama-server.exe" || prefix != nil {
		t.Fatalf("FindServer: %s %v %v", s, prefix, err)
	}

	// tar.gz with a top folder, a symlink and only the unified binary
	tp := filepath.Join(dir, "b.tar.gz")
	tf, _ := os.Create(tp)
	gz := gzip.NewWriter(tf)
	tw := tar.NewWriter(gz)
	tw.WriteHeader(&tar.Header{Name: "llama-b1/", Typeflag: tar.TypeDir, Mode: 0o755})
	tw.WriteHeader(&tar.Header{Name: "llama-b1/llama", Typeflag: tar.TypeReg, Mode: 0o755, Size: 2})
	tw.Write([]byte("EL"))
	tw.WriteHeader(&tar.Header{Name: "llama-b1/libllama.so.0", Typeflag: tar.TypeReg, Mode: 0o644, Size: 1})
	tw.Write([]byte("x"))
	tw.WriteHeader(&tar.Header{Name: "llama-b1/libllama.so", Typeflag: tar.TypeSymlink, Linkname: "libllama.so.0"})
	tw.WriteHeader(&tar.Header{Name: "../evil", Typeflag: tar.TypeReg, Mode: 0o644, Size: 1})
	tw.Write([]byte("x"))
	tw.Close()
	gz.Close()
	tf.Close()
	out2 := filepath.Join(dir, "lin")
	if err := Extract(tp, out2); err == nil {
		t.Fatal("expected unsafe path error")
	}
	s, prefix, err := FindServer(out2)
	if err != nil || filepath.Base(s) != "llama" || len(prefix) != 1 || prefix[0] != "serve" {
		t.Fatalf("FindServer unified: %s %v %v", s, prefix, err)
	}
	// Windows needs special rights for symlinks; Linux builds never run there anyway.
	if _, err := os.Lstat(filepath.Join(out2, "llama-b1", "libllama.so")); err != nil && runtime.GOOS != "windows" {
		t.Fatal("symlink missing")
	}
}

func TestAssetDigest(t *testing.T) {
	h := strings.Repeat("ab", 32)
	if got := (Asset{Digest: "sha256:" + h}).SHA256(); got != h {
		t.Fatalf("got %q", got)
	}
	for _, d := range []string{"", "md5:abc", "sha256:short"} {
		if got := (Asset{Digest: d}).SHA256(); got != "" {
			t.Fatalf("%q gave %q", d, got)
		}
	}
	job := (&Engine{dir: t.TempDir()}).InstallJob(Release{Tag: "b1"}, []Asset{{Name: "x.zip", URL: "http://x", Size: 1, Digest: "sha256:" + h}}, "cpu")
	if job.Tasks[0].SHA256 != h {
		t.Fatal("install task does not verify the checksum")
	}
}
