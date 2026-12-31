// Command fakellama imitates llama-server closely enough to develop and test
// Ivme without a GPU or a real model.
//
// Environment:
//
//	FAKE_LOAD_MS   loading time before /health turns green (default 300)
//	FAKE_FAIL_ON   comma separated flags that make startup fail, e.g. "-ctk"
//	FAKE_TPS       reported generation speed (default 42.5)
//	FAKE_REPLY     text of every answer (markdown is fine)
//	FAKE_THINK     reasoning text sent before the answer
package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

func main() {
	args := os.Args[1:]
	if len(args) > 0 && args[0] == "serve" {
		args = args[1:]
	}
	get := func(name string) string {
		for i, a := range args {
			if a == name && i+1 < len(args) {
				return args[i+1]
			}
		}
		return ""
	}
	has := func(name string) bool {
		for _, a := range args {
			if a == name {
				return true
			}
		}
		return false
	}
	if has("--list-devices") {
		fmt.Println("ggml_vulkan: Found 1 Vulkan devices:")
		fmt.Println("Available devices:")
		fmt.Println("  Vulkan0: Fake GPU (8192 MiB, 7000 MiB free)")
		return
	}
	for _, f := range strings.Split(os.Getenv("FAKE_FAIL_ON"), ",") {
		if f != "" && has(f) {
			fmt.Fprintln(os.Stderr, "llama_model_load: error loading model: unable to allocate Vulkan0 buffer")
			os.Exit(1)
		}
	}
	// A broken graphics driver: "basic" works without new features, "all" never.
	if d := os.Getenv("FAKE_BAD_DRIVER"); d != "" && os.Getenv("GGML_VK_VISIBLE_DEVICES") != "," && (d == "all" || os.Getenv("GGML_VK_DISABLE_F16") == "") {
		fmt.Fprintln(os.Stderr, "ggml_vulkan: shader module creation failed for mul_f32_f32_f32: vk::Device::createShaderModule: ErrorInitializationFailed")
		os.Exit(9)
	}
	if os.Getenv("FAKE_BAD_DRIVER") == "hang" && os.Getenv("GGML_VK_VISIBLE_DEVICES") != "," {
		time.Sleep(time.Hour) // only reached without the new features
	}
	// An engine that is too old for every model: a file "old" next to it.
	if exe, err := os.Executable(); err == nil {
		if _, err := os.Stat(filepath.Join(filepath.Dir(exe), "old")); err == nil {
			fmt.Fprintln(os.Stderr, "llama_model_load: error loading model: unknown model architecture: 'new'")
			fmt.Fprintln(os.Stderr, "srv  server_run_i: exiting due to model loading error")
			os.Exit(1)
		}
	}
	model := get("-m")
	b := make([]byte, 4)
	f, err := os.Open(model)
	if err == nil {
		f.Read(b)
		f.Close()
	}
	if err != nil || string(b) != "GGUF" {
		fmt.Fprintf(os.Stderr, "error: failed to load model '%s'\n", model)
		os.Exit(1)
	}
	alias := get("--alias")
	if alias == "" {
		alias = model
	}
	loadMS, _ := strconv.Atoi(os.Getenv("FAKE_LOAD_MS"))
	if loadMS == 0 {
		loadMS = 300
	}
	tps, _ := strconv.ParseFloat(os.Getenv("FAKE_TPS"), 64)
	if tps == 0 {
		tps = 42.5
	}
	var ready atomic.Bool
	go func() {
		fmt.Println("load_tensors: offloading 48 repeating layers to GPU")
		time.Sleep(time.Duration(loadMS) * time.Millisecond)
		ready.Store(true)
		fmt.Println("main: server is listening on http://127.0.0.1:" + get("--port"))
	}()

	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		if !ready.Load() {
			w.WriteHeader(503)
			fmt.Fprint(w, `{"error":{"message":"Loading model"}}`)
			return
		}
		fmt.Fprint(w, `{"status":"ok"}`)
	})
	mux.HandleFunc("/v1/models", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"object": "list", "data": []map[string]any{{"id": alias, "object": "model"}}})
	})
	timings := map[string]any{"prompt_n": 18, "prompt_per_second": 310.2, "predicted_n": 24, "predicted_ms": 24000 / tps, "predicted_per_second": tps}
	reply := os.Getenv("FAKE_REPLY")
	if reply == "" {
		reply = "Merhaba! Ben yerel olarak çalışan bir modelim. Bu cevap test motorundan geliyor ve gerçek bir model kullanılmıyor."
	}
	think := os.Getenv("FAKE_THINK")
	if think == "" {
		think = "Kısa bir selam vereyim."
	}
	words := regexp.MustCompile(`\s*\S+`).FindAllString(reply, -1)
	mux.HandleFunc("/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Stream bool `json:"stream"`
		}
		json.NewDecoder(r.Body).Decode(&req)
		fmt.Println("srv  log_server_r: request: POST /v1/chat/completions 200")
		if !req.Stream {
			json.NewEncoder(w).Encode(map[string]any{
				"id": "chatcmpl-1", "object": "chat.completion", "model": alias,
				"choices": []map[string]any{{"index": 0, "finish_reason": "stop", "message": map[string]any{"role": "assistant", "content": reply}}},
				"usage":   map[string]any{"prompt_tokens": 18, "completion_tokens": len(words), "total_tokens": 18 + len(words)},
				"timings": timings,
			})
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fl := w.(http.Flusher)
		send := func(v any) {
			b, _ := json.Marshal(v)
			fmt.Fprintf(w, "data: %s\n\n", b)
			fl.Flush()
		}
		send(map[string]any{"choices": []map[string]any{{"index": 0, "delta": map[string]any{"role": "assistant", "reasoning_content": think}}}})
		for _, word := range words {
			if r.Context().Err() != nil {
				return
			}
			send(map[string]any{"choices": []map[string]any{{"index": 0, "delta": map[string]any{"content": word}}}})
			time.Sleep(25 * time.Millisecond)
		}
		send(map[string]any{"choices": []map[string]any{{"index": 0, "delta": map[string]any{}, "finish_reason": "stop"}}, "timings": timings})
		fmt.Fprint(w, "data: [DONE]\n\n")
		fl.Flush()
	})
	mux.HandleFunc("/v1/messages", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"type": "message", "role": "assistant", "model": alias,
			"content": []map[string]any{{"type": "text", "text": reply}}})
	})

	srv := &http.Server{Addr: get("--host") + ":" + get("--port"), Handler: mux}
	go func() {
		c := make(chan os.Signal, 1)
		signal.Notify(c, os.Interrupt)
		<-c
		os.Exit(0)
	}()
	if err := srv.ListenAndServe(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
