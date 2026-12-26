package cloud

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

var png = []byte("\x89PNG\r\n\x1a\n-not-really")

func TestGeminiImage(t *testing.T) {
	RetryDelay = time.Millisecond
	b64 := base64.StdEncoding.EncodeToString(png)
	var got map[string]any
	calls := 0
	answer := `{"candidates":[{"content":{"parts":[{"thought":true,"inlineData":{"mimeType":"image/png","data":"AAAA"}},{"text":"Here"},{"inlineData":{"mimeType":"image/png","data":"` + b64 + `"}}]}}]}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-goog-api-key") != "k" {
			t.Error("no key")
		}
		switch r.URL.Path {
		case "/v1beta/models":
			io.WriteString(w, `{"models":[{"name":"models/g-3-pro-image","supportedGenerationMethods":["generateContent"]},{"name":"models/g-2-flash-image","supportedGenerationMethods":["generateContent"]},{"name":"models/g-3-flash-image","displayName":"G3","supportedGenerationMethods":["generateContent"]},{"name":"models/g-3-flash","supportedGenerationMethods":["generateContent"]},{"name":"models/old-image","supportedGenerationMethods":["predict"]}]}`)
		case "/v1beta/models/g-3-flash-image:generateContent":
			if calls++; calls == 1 {
				w.WriteHeader(503)
				return
			}
			json.NewDecoder(r.Body).Decode(&got)
			io.WriteString(w, answer)
		}
	}))
	defer srv.Close()
	p, _ := Find("gemini")
	acc := Account{Provider: p, Key: "k", BaseURL: srv.URL + "/v1beta/openai"}
	c := New()
	ms, err := c.ImageModels(context.Background(), acc)
	if err != nil || len(ms) != 3 || ms[0].ID != "g-3-flash-image" || ms[2].ID != "g-3-pro-image" {
		t.Fatalf("models: %+v %v", ms, err)
	}
	img, err := c.MakeImage(context.Background(), acc, ms[0].ID, ImageRequest{Prompt: "kedi", Aspect: "16:9", Source: "data:image/png;base64," + b64})
	if err != nil || string(img.Data) != string(png) || img.Type != "image/png" || calls != 2 {
		t.Fatalf("image: %+v %v (%d calls)", img, err, calls)
	}
	b, _ := json.Marshal(got)
	for _, want := range []string{`"aspectRatio":"16:9"`, `"responseModalities":["TEXT","IMAGE"]`, `"text":"kedi"`, `"mimeType":"image/png"`} {
		if !strings.Contains(string(b), want) {
			t.Errorf("request misses %s: %s", want, b)
		}
	}
	answer = `{"candidates":[{"finishReason":"STOP","content":{"parts":[{"text":"I can't draw that."}]}}]}`
	if _, err := c.MakeImage(context.Background(), acc, ms[0].ID, ImageRequest{Prompt: "x"}); err == nil || !strings.Contains(err.Error(), "can't draw that") {
		t.Fatalf("refusal: %v", err)
	}
}

func TestOpenAIImage(t *testing.T) {
	var got map[string]any
	data := base64.StdEncoding.EncodeToString(png)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			io.WriteString(w, `{"data":[{"id":"gpt-5"},{"id":"gpt-image-2"}]}`)
			return
		}
		got = nil
		json.NewDecoder(r.Body).Decode(&got)
		io.WriteString(w, `{"data":[{"b64_json":"`+data+`"}]}`)
	}))
	defer srv.Close()
	p, _ := Find("openai")
	acc := Account{Provider: p, Key: "k", BaseURL: srv.URL + "/v1"}
	c := New()
	if ms, err := c.ImageModels(context.Background(), acc); err != nil || len(ms) != 1 {
		t.Fatalf("models: %+v %v", ms, err)
	}
	if _, err := c.MakeImage(context.Background(), acc, "gpt-image-2", ImageRequest{Prompt: "kedi", Aspect: "9:16"}); err != nil {
		t.Fatal(err)
	}
	if got["size"] != "1024x1536" || got["response_format"] != nil {
		t.Fatalf("request: %v", got)
	}
	data = base64.StdEncoding.EncodeToString([]byte("<svg onload=alert(1)>"))
	if _, err := c.MakeImage(context.Background(), acc, "gpt-image-2", ImageRequest{Prompt: "x"}); err == nil {
		t.Fatal("accepted something that is not a picture")
	}
}
