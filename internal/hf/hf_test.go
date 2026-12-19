package hf

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestQuantTag(t *testing.T) {
	cases := map[string]string{
		"Qwen3.6-35B-A3B-UD-Q4_K_M.gguf":                          "UD-Q4_K_M",
		"UD-IQ2_XXS/Qwen4-35B-A3B-UD-IQ2_XXS-00001-of-00002.gguf": "UD-IQ2_XXS",
		"gpt-oss-20b-mxfp4.gguf":                                  "MXFP4",
		"Llama-3.2-3B-Instruct-Q4_K_M.gguf":                       "Q4_K_M",
		"model-Q8_0.gguf":                                         "Q8_0",
		"gemma-4-E4B-it-BF16.gguf":                                "BF16",
		"Ternary-Bonsai-27B-PQ2_0.gguf":                           "PQ2_0",
		"weird-name.gguf":                                         "",
	}
	for in, want := range cases {
		if got := QuantTag(in); got != want {
			t.Errorf("QuantTag(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestGroupShardsAndProjectors(t *testing.T) {
	files := []File{
		{Path: "README.md", Size: 10},
		{Path: "mmproj-BF16.gguf", Size: 900},
		{Path: "mmproj-F16.gguf", Size: 900},
		{Path: "UD-IQ2_XXS/Qwen4-35B-A3B-UD-IQ2_XXS-00002-of-00002.gguf", Size: 11520},
		{Path: "UD-IQ2_XXS/Qwen4-35B-A3B-UD-IQ2_XXS-00001-of-00002.gguf", Size: 11880},
		{Path: "Qwen4-35B-A3B-Q8_0.gguf", Size: 40000},
		{Path: "imatrix_unsloth.gguf", Size: 5},
	}
	r := Group(files)
	if len(r.Quants) != 2 {
		t.Fatalf("quants: %+v", r.Quants)
	}
	q, ok := r.Pick("ud-iq2_xxs")
	if !ok || len(q.Files) != 2 || q.Size != 23400 {
		t.Fatalf("pick: %+v", q)
	}
	if q.Main().Path != "UD-IQ2_XXS/Qwen4-35B-A3B-UD-IQ2_XXS-00001-of-00002.gguf" {
		t.Errorf("main shard = %s", q.Main().Path)
	}
	if len(r.MMProj) != 2 || r.MMProj[0].Path != "mmproj-F16.gguf" {
		t.Errorf("mmproj order: %+v", r.MMProj)
	}
}

func TestNormalizeRepo(t *testing.T) {
	cases := []struct{ in, repo, quant string }{
		{"unsloth/Qwen4-35B-A3B-GGUF", "unsloth/Qwen4-35B-A3B-GGUF", ""},
		{"https://huggingface.co/unsloth/Qwen4-35B-A3B-GGUF/tree/main", "unsloth/Qwen4-35B-A3B-GGUF", ""},
		{"hf.co/bartowski/Llama-3.2-3B-Instruct-GGUF:Q4_K_M", "bartowski/Llama-3.2-3B-Instruct-GGUF", "Q4_K_M"},
	}
	for _, c := range cases {
		repo, quant, err := NormalizeRepo(c.in)
		if err != nil || repo != c.repo || quant != c.quant {
			t.Errorf("NormalizeRepo(%q) = %q %q %v", c.in, repo, quant, err)
		}
	}
	if _, _, err := NormalizeRepo("not a repo"); err == nil {
		t.Error("expected error")
	}
}

func TestListPagination(t *testing.T) {
	mux := http.NewServeMux()
	var srv *httptest.Server
	mux.HandleFunc("/api/models/a/b/tree/main", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("cursor") == "" {
			w.Header().Set("Link", `<`+srv.URL+`/api/models/a/b/tree/main?recursive=true&cursor=2>; rel="next"`)
			json.NewEncoder(w).Encode([]map[string]any{
				{"type": "directory", "path": "Q4_K_M"},
				{"type": "file", "path": "x-Q4_K_M.gguf", "size": 135, "lfs": map[string]any{"oid": "abc", "size": 4000}},
			})
			return
		}
		json.NewEncoder(w).Encode([]map[string]any{{"type": "file", "path": "x-Q8_0.gguf", "size": 8000}})
	})
	mux.HandleFunc("/api/models/missing/repo/tree/main", func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	})
	srv = httptest.NewServer(mux)
	defer srv.Close()
	c := &Client{Endpoint: srv.URL}
	r, err := c.Fetch(context.Background(), "a/b")
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Quants) != 2 || r.Quants[0].Size != 4000 || r.Quants[0].Files[0].SHA256 != "abc" {
		t.Fatalf("unexpected: %+v", r)
	}
	if _, err := c.Fetch(context.Background(), "missing/repo"); err != ErrNotFound {
		t.Fatalf("err = %v", err)
	}
	if got := c.ResolveURL("a/b", "Q4 dir/x.gguf"); got != srv.URL+"/a/b/resolve/main/Q4%20dir/x.gguf" {
		t.Errorf("resolve = %s", got)
	}
}

func TestGroupSkipsHelperFiles(t *testing.T) {
	// Layout of unsloth/Qwen4-35B-A3B-GGUF: each quant in its own folder
	// (shard 2 is the n-gram table), MTP heads and engram tables beside them.
	files := []File{
		{Path: "UD-IQ2_XXS/Qwen4-35B-A3B-UD-IQ2_XXS-00001-of-00002.gguf", Size: 11_900_000_000},
		{Path: "UD-IQ2_XXS/Qwen4-35B-A3B-UD-IQ2_XXS-00002-of-00002.gguf", Size: 11_500_000_000},
		{Path: "UD-Q3_K_XL/Qwen4-35B-A3B-UD-Q3_K_XL-00001-of-00002.gguf", Size: 19_400_000_000},
		{Path: "UD-Q3_K_XL/Qwen4-35B-A3B-UD-Q3_K_XL-00002-of-00002.gguf", Size: 11_500_000_000},
		{Path: "MTP/mtp-Qwen4-35B-A3B-BF16.gguf", Size: 3_763_559_936},
		{Path: "MTP/mtp-Qwen4-35B-A3B-Q8_0.gguf", Size: 2_000_000_000},
		{Path: "engram/Qwen4-35B-A3B-engram-IQ4_NL.gguf_file", Size: 11_520_000_000},
		{Path: "mmproj-F16.gguf", Size: 899_283_200},
		{Path: "mmproj-BF16.gguf", Size: 899_283_200},
	}
	r := Group(files)
	if len(r.Quants) != 2 || r.Quants[0].Tag != "UD-IQ2_XXS" || r.Quants[1].Tag != "UD-Q3_K_XL" {
		t.Fatalf("quants: %+v", r.Quants)
	}
	if len(r.Quants[0].Files) != 2 || r.Quants[0].Size != 23_400_000_000 {
		t.Fatalf("UD-IQ2_XXS should be both shards: %+v", r.Quants[0])
	}
	if len(r.MMProj) != 2 || r.MMProj[0].Path != "mmproj-F16.gguf" {
		t.Fatalf("mmproj: %+v", r.MMProj)
	}
}
