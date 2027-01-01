package server

import (
	"context"
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"ivme/internal/config"
)

func put(t *testing.T, p, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}

func text(p string) string { b, _ := os.ReadFile(p); return string(b) }

func TestEverythingMovesAndTheDriveMayChangeItsName(t *testing.T) {
	root := t.TempDir()
	data, usb := filepath.Join(root, "pc", "ivme-data"), filepath.Join(root, "usb1")
	put(t, filepath.Join(root, "pc", "Ivme.exe"), "program")
	put(t, filepath.Join(data, "config.json"), `{"theme":"dark"}`)
	put(t, filepath.Join(data, "chats", "a.json"), "chat")
	put(t, filepath.Join(data, "memory.json"), "memory")
	put(t, filepath.Join(data, "models", "big", "m.gguf"), "weights")
	os.MkdirAll(filepath.Join(usb, "own-models"), 0o755)

	prog, err := moveHome(data, filepath.Join(root, "pc", "Ivme.exe"), usb, filepath.Join(data, "models"))
	if err != nil {
		t.Fatal(err)
	}
	to := filepath.Join(usb, "ivme-data")
	if text(prog) != "program" || text(filepath.Join(to, "chats", "a.json")) != "chat" || text(filepath.Join(to, "memory.json")) != "memory" {
		t.Fatal("not everything is there")
	}
	if text(filepath.Join(data, "chats", "a.json")) != "chat" {
		t.Fatal("the old copy must stay")
	}
	for _, d := range []string{"images", "models"} {
		if fi, err := os.Stat(filepath.Join(to, d)); err != nil || !fi.IsDir() {
			t.Fatalf("no %s folder", d)
		}
	}
	cfg, err := config.Open(to)
	if err != nil {
		t.Fatal(err)
	}
	if s := cfg.Get(); s.Theme != "dark" || len(s.PastModelsDirs) != 1 || s.PastModelsDirs[0] != filepath.Join(data, "models") {
		t.Fatalf("settings: %+v", s)
	}
	if _, err := moveHome(data, prog, usb, ""); err == nil {
		t.Fatal("an Ivme that is there must not be overwritten")
	}

	// The drive in another computer: another letter, same folders.
	cfg.Update(func(s *config.Settings) { s.ModelsDir = filepath.Join(usb, "own-models") })
	usb2 := filepath.Join(root, "usb2")
	if err := os.Rename(usb, usb2); err != nil {
		t.Fatal(err)
	}
	cfg, err = config.Open(filepath.Join(usb2, "ivme-data"))
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.Get().ModelsDir; got != filepath.Join(usb2, "own-models") {
		t.Fatalf("models folder: %s", got)
	}
}

func TestUpdateReplacesTheProgram(t *testing.T) {
	sum := ""
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/SHA256SUMS.txt" {
			fmt.Fprintf(w, "%s  other\n%s  Ivme.exe\n", sum, sum)
			return
		}
		fmt.Fprint(w, "version 2")
	}))
	defer srv.Close()
	exe := filepath.Join(t.TempDir(), "Ivme.exe")
	put(t, exe, "version 1")
	sum = fmt.Sprintf("%064d", 0)
	if err := replaceProgram(context.Background(), srv.Client(), srv.URL+"/", "Ivme.exe", exe); err == nil || text(exe) != "version 1" {
		t.Fatalf("a damaged download was installed: %v", err)
	}
	sum = fmt.Sprintf("%x", sha256.Sum256([]byte("version 2")))
	if err := replaceProgram(context.Background(), srv.Client(), srv.URL+"/", "Ivme.exe", exe); err != nil || text(exe) != "version 2" || text(exe+".old") != "version 1" {
		t.Fatalf("update: %v, %q", err, text(exe))
	}
}
