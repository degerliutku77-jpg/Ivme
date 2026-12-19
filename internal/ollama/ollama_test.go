package ollama

import (
	"os"
	"path/filepath"
	"testing"
)

func write(t *testing.T, p string, b []byte) {
	t.Helper()
	os.MkdirAll(filepath.Dir(p), 0o755)
	if err := os.WriteFile(p, b, 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestScan(t *testing.T) {
	root := filepath.Join(t.TempDir(), "models")
	write(t, filepath.Join(root, "blobs", "sha256-aaa"), []byte("GGUF....model"))
	write(t, filepath.Join(root, "blobs", "sha256-bbb"), []byte("GGUF....proj"))
	write(t, filepath.Join(root, "blobs", "sha256-ccc"), []byte("not gguf"))
	write(t, filepath.Join(root, "manifests", "registry.ollama.ai", "library", "gemma3", "4b"), []byte(`{"layers":[
		{"mediaType":"application/vnd.ollama.image.model","digest":"sha256:aaa","size":13},
		{"mediaType":"application/vnd.ollama.image.projector","digest":"sha256:bbb","size":12},
		{"mediaType":"application/vnd.ollama.image.template","digest":"sha256:ddd","size":1}]}`))
	write(t, filepath.Join(root, "manifests", "hf.co", "unsloth", "Qwen3-GGUF", "Q4_K_M"), []byte(`{"layers":[
		{"mediaType":"application/vnd.ollama.image.model","digest":"sha256:aaa","size":13}]}`))
	write(t, filepath.Join(root, "manifests", "registry.ollama.ai", "library", "broken", "latest"), []byte(`{"layers":[
		{"mediaType":"application/vnd.ollama.image.model","digest":"sha256:ccc","size":8}]}`))

	if got := Candidates([]string{root}); len(got) == 0 || got[len(got)-1] != root {
		t.Fatalf("candidates: %v", got)
	}
	found := Scan([]string{root})
	if len(found) != 1 {
		t.Fatalf("found: %+v", found)
	}
	f := found[0]
	if f.Name != "gemma3:4b" && f.Name != "hf.co/unsloth/Qwen3-GGUF:Q4_K_M" {
		t.Fatalf("name: %s", f.Name)
	}
	if f.Name == "gemma3:4b" && f.Projector == "" {
		t.Fatal("projector missing")
	}
}
