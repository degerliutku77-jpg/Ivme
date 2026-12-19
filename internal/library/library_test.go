package library

import (
	"os"
	"path/filepath"
	"testing"
)

func TestOwnedAndReferenceModels(t *testing.T) {
	data := t.TempDir()
	l, err := Open(data)
	if err != nil {
		t.Fatal(err)
	}
	dir := l.ModelDir("qwen4-35b-a3b:ud-iq2_xxs")
	os.MkdirAll(dir, 0o755)
	os.WriteFile(filepath.Join(dir, "a-00001-of-00002.gguf"), []byte("GGUF"), 0o644)
	os.WriteFile(filepath.Join(dir, "a-00002-of-00002.gguf"), []byte("GGUF"), 0o644)
	if err := l.Add(Model{ID: "qwen4-35b-a3b:ud-iq2_xxs", Name: "Qwen4 35B-A3B", Source: "catalog", Dir: dir,
		Files: []string{"a-00001-of-00002.gguf", "a-00002-of-00002.gguf"}}); err != nil {
		t.Fatal(err)
	}
	ext := filepath.Join(t.TempDir(), "blob")
	os.WriteFile(ext, []byte("GGUF"), 0o644)
	if err := l.Add(Model{ID: "ollama/llama3.2:3b", Name: "llama3.2:3b", Source: "ollama", Files: []string{ext}}); err != nil {
		t.Fatal(err)
	}

	// Reopen from disk.
	l2, err := Open(data)
	if err != nil {
		t.Fatal(err)
	}
	if n := len(l2.List()); n != 2 {
		t.Fatalf("models after reopen: %d", n)
	}
	m, ok := l2.Get("qwen4-35b-a3b")
	if !ok || m.Main() != filepath.Join(dir, "a-00001-of-00002.gguf") || len(m.Missing()) != 0 {
		t.Fatalf("prefix lookup failed: %+v ok=%v", m, ok)
	}
	if _, err := l2.Update(m.ID, func(x *Model) { x.Settings.Context = 4096 }); err != nil {
		t.Fatal(err)
	}
	if m2, _ := l2.Get(m.ID); m2.Settings.Context != 4096 {
		t.Fatal("settings not saved")
	}

	// Removing a reference must not delete the user's file.
	if err := l2.Remove("ollama/llama3.2:3b"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(ext); err != nil {
		t.Fatal("reference removal deleted the external file")
	}
	if err := l2.Remove(m.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatal("owned folder not deleted")
	}
}

func TestDirNameAndUniqueID(t *testing.T) {
	if got := DirName("ollama/qwen3:4b"); got != "ollama__qwen3--4b" {
		t.Errorf("DirName = %q", got)
	}
	l, _ := Open(t.TempDir())
	l.Add(Model{ID: "x", Files: []string{"/tmp/x"}})
	if got := l.UniqueID("x"); got != "x-2" {
		t.Errorf("UniqueID = %q", got)
	}
}
