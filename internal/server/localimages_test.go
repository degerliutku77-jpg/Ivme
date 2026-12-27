package server

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"ivme/internal/config"
	"ivme/internal/websearch"
)

const fakeSD = `#!/bin/sh
for a; do [ "$last" = --output ] && out=$a; [ "$last" = --prompt ] && prompt=$a; last=$a; done
case "$prompt" in *kedi*) ;; *) exit 1;; esac
printf '\211PNG\r\n\032\nIEND\256B\140\202' > "$out"
`

// The whole way: install the engine and a model from fakes, draw a picture.
func TestLocalImages(t *testing.T) {
	if runtime.GOOS != "linux" || runtime.GOARCH != "amd64" {
		t.Skip("the fake engine is a shell script in a Linux package")
	}
	var pkg bytes.Buffer
	zw := zip.NewWriter(&pkg)
	f, _ := zw.Create("sd-cli")
	io.WriteString(f, fakeSD)
	zw.Close()
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch p := r.URL.Path; {
		case p == "/releases":
			fmt.Fprintf(w, `[{"tag_name":"master-1-abc","assets":[{"name":"sd-master-abc-bin-Linux-Ubuntu-24.04-x86_64-vulkan.zip","browser_download_url":"%s/pkg.zip","size":%d}]}]`, srv.URL, pkg.Len())
		case p == "/pkg.zip":
			http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(pkg.Bytes()))
		case strings.HasSuffix(p, "/tree/main"):
			io.WriteString(w, `[{"type":"file","path":"old/sd_turbo-q8_0.gguf","size":9},{"type":"file","path":"sd_turbo-f16-q8_0.gguf","size":4}]`)
		case strings.HasSuffix(p, "/sd_turbo-f16-q8_0.gguf"):
			io.WriteString(w, "GGUF")
		default:
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()
	app, c, cfg := newTestApp(t)
	app.ImageAPI = srv.URL + "/releases"
	cfg.Update(func(s *config.Settings) { s.HFEndpoint = srv.URL })

	if resp, b := c.do("POST", "/ivme/images", map[string]any{"provider": "local", "model": "sd-turbo", "prompt": "kedi"}, nil); resp.StatusCode != 400 {
		t.Fatalf("not installed: %d %s", resp.StatusCode, b)
	}
	if resp, b := c.do("POST", "/ivme/image-local", map[string]any{"id": "sd-turbo", "action": "install"}, nil); resp.StatusCode != 200 {
		t.Fatalf("install: %s", b)
	}
	var st struct {
		Engine struct{ Installed bool }
		Models []struct {
			ID        string
			Installed bool
		}
	}
	for i := 0; i < 100 && !(st.Engine.Installed && len(st.Models) > 0 && st.Models[0].Installed); i++ {
		time.Sleep(50 * time.Millisecond)
		_, b := c.do("GET", "/ivme/image-local", nil, nil)
		json.Unmarshal(b, &st)
	}
	if !st.Engine.Installed || !st.Models[0].Installed || st.Models[1].Installed {
		t.Fatalf("state: %+v %+v", st, app.DL.List())
	}
	resp, b := c.do("POST", "/ivme/images", map[string]any{"provider": "local", "model": "sd-turbo", "prompt": "kedi", "aspect": "1:1"}, nil)
	var v ImageView
	json.Unmarshal(b, &v)
	if resp.StatusCode != 200 || v.Provider != "local" {
		t.Fatalf("make: %d %s", resp.StatusCode, b)
	}
	if resp, _ := c.do("GET", "/ivme/images/"+v.ID, nil, nil); resp.Header.Get("Content-Type") != "image/png" {
		t.Fatalf("type: %s", resp.Header.Get("Content-Type"))
	}
	c.do("POST", "/ivme/image-local", map[string]any{"id": "sd-turbo", "action": "remove"}, nil)
	if _, err := os.Stat(filepath.Join(app.Lib.Root(), imageModelsDir, "sd-turbo-q8.gguf")); !os.IsNotExist(err) {
		t.Fatalf("not removed: %v", err)
	}
}

func TestSearchEndpoint(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/ddg" {
			w.WriteHeader(202)
			return
		}
		io.WriteString(w, `{"query":{"pages":[{"index":1,"title":"Ankara","extract":"Başkent","fullurl":"https://ansiklopedi.invalid/Ankara"}]}}`)
	}))
	defer srv.Close()
	app, c, _ := newTestApp(t)
	app.Web = websearch.New()
	app.Web.DuckDuckGo, app.Web.Wikipedia = srv.URL+"/ddg", srv.URL+"/wiki"
	if resp, _ := c.do("POST", "/ivme/search", map[string]any{"query": "  "}, nil); resp.StatusCode != 400 {
		t.Fatalf("empty: %d", resp.StatusCode)
	}
	resp, b := c.do("POST", "/ivme/search", map[string]any{"query": " başkent  neresi ", "lang": "tr"}, nil)
	if resp.StatusCode != 200 || !strings.Contains(string(b), `"query":"başkent neresi"`) || !strings.Contains(string(b), "Ankara") {
		t.Fatalf("%d %s", resp.StatusCode, b)
	}
	app.Web.Wikipedia = srv.URL + "/ddg"
	if resp, _ := c.do("POST", "/ivme/search", map[string]any{"query": "x"}, nil); resp.StatusCode != 429 {
		t.Fatalf("blocked: %d", resp.StatusCode)
	}
}
