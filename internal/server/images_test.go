package server

import (
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

func TestImages(t *testing.T) {
	png := "\x89PNG\r\n\x1a\nx"
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			io.WriteString(w, `{"data":[{"id":"flux"},{"id":"chatty"}]}`)
			return
		}
		b, _ := io.ReadAll(r.Body)
		if !strings.Contains(string(b), "kedi") || !strings.Contains(string(b), "watercolor") {
			t.Errorf("prompt: %s", b)
		}
		io.WriteString(w, `{"data":[{"b64_json":"`+base64.StdEncoding.EncodeToString([]byte(png))+`"}]}`)
	}))
	defer up.Close()
	app, c, _ := newTestApp(t)
	c.do("POST", "/ivme/cloud", map[string]any{"provider": "custom", "baseUrl": up.URL + "/v1"}, nil)
	_, b := c.do("GET", "/ivme/image-models", nil, nil)
	if !strings.Contains(string(b), `"flux"`) || strings.Contains(string(b), "chatty") {
		t.Fatalf("models: %s", b)
	}
	resp, b := c.do("POST", "/ivme/images", map[string]any{"provider": "custom", "model": "flux", "prompt": "kedi", "style": "water", "extra": "watercolor", "aspect": "1:1"}, nil)
	var v ImageView
	json.Unmarshal(b, &v)
	if resp.StatusCode != 200 || v.ID == "" || v.Prompt != "kedi" {
		t.Fatalf("make: %d %s", resp.StatusCode, b)
	}
	resp, b = c.do("GET", "/ivme/images/"+v.ID, nil, nil)
	if string(b) != png || resp.Header.Get("Content-Type") != "image/png" {
		t.Fatalf("file: %q %s", b, resp.Header.Get("Content-Type"))
	}
	if _, b = c.do("GET", "/ivme/images", nil, nil); !strings.Contains(string(b), v.ID) {
		t.Fatalf("list: %s", b)
	}
	if resp, _ = c.do("POST", "/ivme/images", map[string]any{"provider": "custom", "model": "../x", "prompt": "a"}, nil); resp.StatusCode != 400 {
		t.Fatalf("bad model: %d", resp.StatusCode)
	}
	if resp, _ = c.do("DELETE", "/ivme/images/"+v.ID, nil, nil); resp.StatusCode != 204 {
		t.Fatalf("delete: %d", resp.StatusCode)
	}
	if left, _ := os.ReadDir(app.imagesDir()); len(left) != 0 {
		t.Fatalf("left behind: %v", left)
	}
}
