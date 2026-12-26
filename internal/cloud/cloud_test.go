package cloud

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func collect(t *testing.T, fn func(*Writer) error) (string, error) {
	t.Helper()
	var buf bytes.Buffer
	err := fn(NewWriter(&buf, func() {}))
	return buf.String(), err
}

// A fake Claude API: model list, model info and a streamed answer.
func fakeAnthropic(t *testing.T, got *map[string]any, header *http.Header) *httptest.Server {
	model := map[string]any{
		"id": "claude-opus-5-5", "display_name": "Claude Opus 5.5", "type": "model", "created_at": "2026-01-01T00:00:00Z",
		"lifecycle": "active", "max_tokens": 128000, "max_input_tokens": 1000000,
		"capabilities": map[string]any{
			"image_input": map[string]any{"supported": true}, "pdf_input": map[string]any{"supported": true},
			"thinking": map[string]any{"supported": true, "types": map[string]any{"adaptive": map[string]any{"supported": true}}},
			"effort":   map[string]any{"supported": true, "low": map[string]any{"supported": true}},
		},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/models", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Api-Key") != "sk-test" && r.Header.Get("Authorization") != "Bearer sk-test" {
			w.WriteHeader(401)
			io.WriteString(w, `{"type":"error","error":{"type":"authentication_error","message":"invalid x-api-key"}}`)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"data": []any{model}, "has_more": false, "first_id": "claude-opus-5-5", "last_id": "claude-opus-5-5"})
	})
	mux.HandleFunc("GET /v1/models/{id}", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(model)
	})
	mux.HandleFunc("POST /v1/messages", func(w http.ResponseWriter, r *http.Request) {
		json.NewDecoder(r.Body).Decode(got)
		*header = r.Header.Clone()
		w.Header().Set("Content-Type", "text/event-stream")
		events := []string{
			`{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","content":[],"model":"claude-opus-5-5","stop_reason":null,"usage":{"input_tokens":5,"output_tokens":0}}}`,
			`{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"","signature":""}}`,
			`{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"Bir selam."}}`,
			`{"type":"content_block_stop","index":0}`,
			`{"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}`,
			`{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"Merhaba!"}}`,
			`{"type":"content_block_stop","index":1}`,
			`{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":3}}`,
			`{"type":"message_stop"}`,
		}
		for _, e := range events {
			var head struct{ Type string }
			json.Unmarshal([]byte(e), &head)
			fmt.Fprintf(w, "event: %s\ndata: %s\n\n", head.Type, e)
		}
	})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestClaudeThroughSDK(t *testing.T) {
	var got map[string]any
	var header http.Header
	srv := fakeAnthropic(t, &got, &header)
	p, _ := Find("anthropic")
	acc := Account{Provider: p, Key: "sk-test", BaseURL: srv.URL}
	c := New()

	models, err := c.Models(context.Background(), acc)
	if err != nil || len(models) != 1 || !models[0].Vision || !models[0].PDF || models[0].Name != "Claude Opus 5.5" {
		t.Fatalf("models: %+v %v", models, err)
	}
	bad := acc
	bad.Key = "wrong"
	if _, err := c.Models(context.Background(), bad); err == nil || !strings.Contains(err.Error(), "not accepted") {
		t.Fatalf("bad key: %v", err)
	}

	img := `data:image/png;base64,iVBORw0KGgo=`
	msgs := []Message{
		{Role: "system", Content: json.RawMessage(`"Kısa cevap ver."`)},
		{Role: "user", Content: json.RawMessage(`"selam"`)},
		{Role: "assistant", Content: json.RawMessage(`"Selam!"`)},
		{Role: "user", Content: json.RawMessage(`[{"type":"text","text":"Bu ne?"},{"type":"image_url","image_url":{"url":"` + img + `"}}]`)},
	}
	out, err := collect(t, func(w *Writer) error { return c.Chat(context.Background(), acc, "claude-opus-5-5", msgs, w, Options{}) })
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, `"content":"Merhaba!"`) || !strings.Contains(out, `"reasoning_content":"Bir selam."`) || !strings.HasSuffix(out, "data: [DONE]\n\n") {
		t.Fatalf("stream: %s", out)
	}
	// What reached the API.
	if got["model"] != "claude-opus-5-5" || got["stream"] != true || got["fallbacks"] != "default" {
		t.Fatalf("request: %v", got)
	}
	if th, _ := got["thinking"].(map[string]any); th["type"] != "adaptive" || th["display"] != "summarized" {
		t.Fatalf("thinking: %v", got["thinking"])
	}
	if !strings.Contains(header.Get("Anthropic-Beta"), "server-side-fallback-2026-07-01") {
		t.Fatalf("beta header: %q", header.Get("Anthropic-Beta"))
	}
	sys, _ := got["system"].([]any)
	if len(sys) != 1 {
		t.Fatalf("system: %v", got["system"])
	}
	ms, _ := got["messages"].([]any)
	if len(ms) != 3 {
		t.Fatalf("messages: %v", ms)
	}
	last := ms[2].(map[string]any)["content"].([]any)
	if last[0].(map[string]any)["type"] != "image" || last[1].(map[string]any)["type"] != "text" {
		t.Fatalf("image should come before the question: %v", last)
	}
	src := last[0].(map[string]any)["source"].(map[string]any)
	if src["media_type"] != "image/png" || src["data"] != "iVBORw0KGgo=" {
		t.Fatalf("image source: %v", src)
	}

	// A title request: small, low effort, no thinking shown.
	got = nil
	if _, err := collect(t, func(w *Writer) error {
		return c.Chat(context.Background(), acc, "claude-opus-5-5", msgs[:2], w, Options{Short: true})
	}); err != nil {
		t.Fatal(err)
	}
	if oc, _ := got["output_config"].(map[string]any); oc["effort"] != "low" || got["max_tokens"] != float64(2048) || got["thinking"] != nil {
		t.Fatalf("short request: %v", got)
	}
}

// OpenAI-compatible providers: listing and a stream passed through, with
// "reasoning" renamed for the chat.
func TestOpenAICompatible(t *testing.T) {
	var body map[string]any
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/models", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer k" {
			w.WriteHeader(401)
			io.WriteString(w, `{"error":{"message":"Invalid API Key"}}`)
			return
		}
		io.WriteString(w, `{"data":[{"id":"models/gemini-2.5-flash"},{"id":"text-embedding-004"},{"id":"llama-3.3-70b"},{"id":"or/model","architecture":{"input_modalities":["text","image","file"]}}]}`)
	})
	mux.HandleFunc("POST /v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer k" {
			w.WriteHeader(429)
			io.WriteString(w, `{"error":{"message":"rate limited"}}`)
			return
		}
		json.NewDecoder(r.Body).Decode(&body)
		io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"reasoning\":\"düşün\"}}]}\n\n")
		io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"Selam\"}}]}\n\n")
		io.WriteString(w, "data: [DONE]\n\n")
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	p, _ := Find("custom")
	acc := Account{Provider: p, Key: "k", BaseURL: srv.URL + "/v1"}
	c := New()
	models, err := c.Models(context.Background(), acc)
	if err != nil || len(models) != 3 {
		t.Fatalf("models: %+v %v", models, err)
	}
	byID := map[string]Model{}
	for _, m := range models {
		byID[m.ID] = m
	}
	if !byID["gemini-2.5-flash"].Vision || byID["llama-3.3-70b"].Vision || !byID["or/model"].PDF {
		t.Fatalf("capabilities: %+v", byID)
	}
	out, err := collect(t, func(w *Writer) error {
		return c.Chat(context.Background(), acc, "llama-3.3-70b", []Message{{Role: "user", Content: json.RawMessage(`"hi"`)}}, w, Options{})
	})
	if err != nil || !strings.Contains(out, `"reasoning_content":"düşün"`) || !strings.Contains(out, `"content":"Selam"`) {
		t.Fatalf("stream %v: %s", err, out)
	}
	if body["model"] != "llama-3.3-70b" || body["stream"] != true {
		t.Fatalf("body: %v", body)
	}
	acc.Key = "x"
	_, err = collect(t, func(w *Writer) error {
		return c.Chat(context.Background(), acc, "m", []Message{{Role: "user", Content: json.RawMessage(`"hi"`)}}, w, Options{})
	})
	var ce *Error
	if err == nil || !strings.Contains(err.Error(), "rate limited") {
		t.Fatalf("error: %v", err)
	}
	if e, ok := err.(*Error); !ok || e.Status != 429 {
		t.Fatalf("status: %#v %v", err, ce)
	}
}

// Gemini answers "high demand" with a 503 and its error inside a list.
func TestBusyProviderIsRetried(t *testing.T) {
	RetryDelay = time.Millisecond
	calls, failFirst := 0, 2
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls <= failFirst {
			w.WriteHeader(503)
			io.WriteString(w, `[{"error":{"code":503,"message":"This model is currently experiencing high demand. Spikes in demand are usually temporary. Please try again later.","status":"UNAVAILABLE"}}]`)
			return
		}
		io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\ndata: [DONE]\n\n")
	}))
	defer srv.Close()
	p, _ := Find("custom")
	acc := Account{Provider: p, Key: "k", BaseURL: srv.URL}
	msgs := []Message{{Role: "user", Content: json.RawMessage(`"hi"`)}}
	out, err := collect(t, func(w *Writer) error { return New().Chat(context.Background(), acc, "m", msgs, w, Options{}) })
	if err != nil || !strings.Contains(out, `"content":"ok"`) || calls != 3 {
		t.Fatalf("retry: %d calls, %v, %s", calls, err, out)
	}
	calls, failFirst = 0, 99
	_, err = collect(t, func(w *Writer) error { return New().Chat(context.Background(), acc, "m", msgs, w, Options{}) })
	e, ok := err.(*Error)
	if !ok || e.Status != 503 || e.Message != "This model is currently experiencing high demand. Spikes in demand are usually temporary. Please try again later." || calls != 3 {
		t.Fatalf("busy: %d calls, %#v", calls, err)
	}
}
