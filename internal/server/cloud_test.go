package server

import (
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"ivme/internal/config"
	"ivme/web"
)

func newTestApp(t *testing.T) (*App, client, *config.Store) {
	t.Helper()
	data := t.TempDir()
	cfg, _ := config.Open(data)
	app, err := New("test", data, true, cfg, web.Files(), log.New(io.Discard, "", 0))
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(app.Handler())
	t.Cleanup(srv.Close)
	return app, client{t, srv.URL}, cfg
}

func TestCloudKeysStayInIvme(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer sk-cloud-secret" {
			w.WriteHeader(401)
			io.WriteString(w, `{"error":{"message":"bad key"}}`)
			return
		}
		switch r.URL.Path {
		case "/v1/models":
			io.WriteString(w, `{"data":[{"id":"big-model"},{"id":"eye-model","architecture":{"input_modalities":["text","image"]}}]}`)
		case "/v1/chat/completions":
			io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"buluttan selam\"}}]}\n\ndata: [DONE]\n\n")
		}
	}))
	defer upstream.Close()
	_, c, cfg := newTestApp(t)

	resp, b := c.do("POST", "/ivme/cloud", map[string]any{"provider": "custom", "key": " sk-cloud-secret ", "baseUrl": upstream.URL + "/v1/"}, nil)
	if resp.StatusCode != 200 || strings.Contains(string(b), "sk-cloud-secret") {
		t.Fatalf("save: %d %s", resp.StatusCode, b)
	}
	if got := cfg.Get().Cloud["custom"]; got.Key != "sk-cloud-secret" || got.BaseURL != upstream.URL+"/v1" {
		t.Fatalf("stored: %+v", got)
	}
	if resp, _ := c.do("POST", "/ivme/cloud", map[string]any{"provider": "custom", "baseUrl": "file:///etc"}, nil); resp.StatusCode != 400 {
		t.Fatalf("bad address accepted: %d", resp.StatusCode)
	}
	if resp, _ := c.do("POST", "/ivme/cloud", map[string]any{"provider": "nope"}, nil); resp.StatusCode != 400 {
		t.Fatalf("unknown provider accepted: %d", resp.StatusCode)
	}

	resp, b = c.do("GET", "/ivme/cloud/models?provider=custom", nil, nil)
	var ml struct{ Models []map[string]any }
	json.Unmarshal(b, &ml)
	if resp.StatusCode != 200 || len(ml.Models) != 2 {
		t.Fatalf("models: %d %s", resp.StatusCode, b)
	}
	c.do("POST", "/ivme/cloud", map[string]any{"provider": "custom", "models": []map[string]any{{"id": "eye-model", "name": "Eye", "vision": true}}}, nil)

	_, b = c.do("GET", "/ivme/state", nil, nil)
	if strings.Contains(string(b), "sk-cloud-secret") || !strings.Contains(string(b), `"provider":"custom"`) || !strings.Contains(string(b), `"vision":true`) {
		t.Fatalf("state leaks the key or misses the model: %s", b)
	}
	_, b = c.do("POST", "/ivme/settings", map[string]any{"theme": "dark"}, nil)
	if strings.Contains(string(b), "sk-cloud-secret") {
		t.Fatal("settings response leaks the key")
	}
	if cfg.Get().Cloud["custom"].Key != "sk-cloud-secret" {
		t.Fatal("saving settings lost the cloud key")
	}

	msgs := []map[string]any{{"role": "user", "content": []map[string]any{{"type": "text", "text": "selam"}}}}
	resp, b = c.do("POST", "/ivme/cloud/chat", map[string]any{"provider": "custom", "model": "eye-model", "messages": msgs}, nil)
	if resp.StatusCode != 200 || !strings.Contains(string(b), "buluttan selam") || !strings.Contains(string(b), "[DONE]") {
		t.Fatalf("chat: %d %s", resp.StatusCode, b)
	}
	// A wrong key is answered with a status the chat can explain.
	c.do("POST", "/ivme/cloud", map[string]any{"provider": "custom", "key": "wrong"}, nil)
	resp, b = c.do("POST", "/ivme/cloud/chat", map[string]any{"provider": "custom", "model": "eye-model", "messages": msgs}, nil)
	if resp.StatusCode != 401 || !strings.Contains(string(b), "not accepted") {
		t.Fatalf("bad key: %d %s", resp.StatusCode, b)
	}
	// Other websites cannot use the key.
	resp, _ = c.do("POST", "/ivme/cloud/chat", map[string]any{"provider": "custom", "model": "m"}, map[string]string{"X-Ivme": ""})
	if resp.StatusCode != 403 {
		t.Fatalf("unguarded cloud chat: %d", resp.StatusCode)
	}
	c.do("POST", "/ivme/cloud", map[string]any{"provider": "custom", "forget": true}, nil)
	if _, ok := cfg.Get().Cloud["custom"]; ok {
		t.Fatal("forget kept the account")
	}
}

func TestChatHistory(t *testing.T) {
	_, c, _ := newTestApp(t)
	resp, b := c.do("GET", "/ivme/chats", nil, nil)
	if resp.StatusCode != 200 || strings.TrimSpace(string(b)) != `{"chats":[]}` {
		t.Fatalf("empty list: %d %s", resp.StatusCode, b)
	}
	chat := map[string]any{"title": "Tatil planı", "model": "C:anthropic|claude-opus-5-5", "messages": []map[string]any{{"role": "user", "content": "selam"}}}
	if resp, b := c.do("PUT", "/ivme/chats/abc-1", chat, nil); resp.StatusCode/100 != 2 {
		t.Fatalf("put: %d %s", resp.StatusCode, b)
	}
	c.do("PUT", "/ivme/chats/abc-2", map[string]any{"title": "İkinci"}, nil)
	_, b = c.do("GET", "/ivme/chats", nil, nil)
	var list struct{ Chats []ChatSummary }
	json.Unmarshal(b, &list)
	if len(list.Chats) != 2 || list.Chats[0].ID != "abc-2" || list.Chats[1].Title != "Tatil planı" {
		t.Fatalf("list: %s", b)
	}
	_, b = c.do("GET", "/ivme/chats/abc-1", nil, nil)
	if !strings.Contains(string(b), `"selam"`) || !strings.Contains(string(b), `"id":"abc-1"`) {
		t.Fatalf("get: %s", b)
	}
	for _, bad := range []string{"..%2Fconfig", "ABC", "a.json"} {
		if resp, _ := c.do("GET", "/ivme/chats/"+bad, nil, nil); resp.StatusCode == 200 {
			t.Fatalf("%q was served", bad)
		}
	}
	if resp, _ := c.do("DELETE", "/ivme/chats/abc-1", nil, nil); resp.StatusCode/100 != 2 {
		t.Fatalf("delete: %d", resp.StatusCode)
	}
	if resp, _ := c.do("GET", "/ivme/chats/abc-1", nil, nil); resp.StatusCode != 404 {
		t.Fatalf("deleted chat still served: %d", resp.StatusCode)
	}
}
