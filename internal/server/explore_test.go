package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"ivme/internal/config"
	"ivme/internal/hf"
	"ivme/internal/hw"
	"ivme/internal/library"
	"ivme/web"
)

func testApp(t *testing.T) *App {
	t.Helper()
	dir := t.TempDir()
	cfg, err := config.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	a, err := New("test", dir, false, cfg, web.Files(), log.New(io.Discard, "", 0))
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func TestExplorePagesAndFilters(t *testing.T) {
	var asked []string
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		asked = append(asked, r.URL.RawQuery)
		if q.Get("cursor") == "" {
			w.Header().Set("Link", `<https://evil.example/api/models?cursor=TWO>; rel="next"`)
			fmt.Fprint(w, `[{"id":"a/Small-1B-GGUF","gated":false,"downloads":5,"pipeline_tag":"text-generation","tags":["license:mit","base_model:quantized:lab/Small-1B","base_model:lab/Small-1B"],"gguf":{"total":1000000000,"architecture":"llama","context_length":4096}},
				{"id":"a/Painter-GGUF","gated":false,"pipeline_tag":"text-to-image","gguf":{"total":9,"architecture":"flux"}},
				{"id":"a/Vectors-GGUF","gguf":{"total":9,"architecture":"nomic-bert"}},
				{"id":"a/Giant-900B-A30B-GGUF","gated":"manual","gguf":{"total":900000000000,"architecture":"llama"}}]`)
			return
		}
		fmt.Fprint(w, `[{"id":"b/Unknown-GGUF"},{"id":"b/Flash-GGUF","gguf":{"total":1700000000,"architecture":"deepseek4"}},{"id":"b/Helper-35B-A3B-GGUF","gguf":{"total":30000000,"architecture":"qwen4moe"}}]`)
	}))
	defer hub.Close()
	a := testApp(t)
	a.Cfg.Update(func(s *config.Settings) { s.HFEndpoint = hub.URL })
	a.profile, a.profAt = hw.Profile{RAMTotal: 16 * hw.GiB, RAMAvail: 12 * hw.GiB, DiskFree: 500 * hw.GiB}, time.Now()
	get := func(query string) (names []string, body string) {
		rec := httptest.NewRecorder()
		a.handleExplore(rec, httptest.NewRequest("GET", "/ivme/explore?"+query, nil))
		var res struct{ Models []WorldModel }
		json.Unmarshal(rec.Body.Bytes(), &res)
		for _, m := range res.Models {
			names = append(names, m.Name)
		}
		return names, rec.Body.String()
	}
	names, body := get("q=https://huggingface.co/a/Small-1B-GGUF&kind=tr")
	if strings.Join(names, " ") != "Small-1B Giant-900B-A30B Unknown Flash Helper-35B-A3B" {
		t.Fatalf("models %v", names)
	}
	if !strings.Contains(body, `"license":"mit"`) || !strings.Contains(body, `"base":"lab/Small-1B"`) || !strings.Contains(body, `"active":30`) || !strings.Contains(body, `"gated":true`) || !strings.Contains(body, `"params":35,`) {
		t.Fatalf("details missing: %s", body)
	}
	if i := strings.Index(body, `"name":"Flash"`); i < 0 || !strings.Contains(body[i:i+120], `"params":0`) {
		t.Fatalf("a helper file was taken for a small model: %s", body)
	}
	if len(asked) != 2 || !strings.Contains(asked[0], "search=a%2FSmall-1B-GGUF") || !strings.Contains(asked[0], "filter=gguf&filter=tr") || !strings.Contains(asked[1], "cursor=TWO") {
		t.Fatalf("asked %q", asked)
	}
	if names, _ := get("fits=1"); strings.Join(names, " ") != "Small-1B Helper-35B-A3B" {
		t.Fatalf("models that fit: %v", names)
	}
	if _, body := get("sort=hack"); !strings.Contains(body, "unknown filter") {
		t.Fatal("a wrong filter was accepted")
	}
}

func TestSearchError(t *testing.T) {
	hub := httptest.NewServer(http.NotFoundHandler())
	defer hub.Close()
	if _, _, err := (&hf.Client{Endpoint: hub.URL}).Search(t.Context(), hf.Query{Sort: "likes", Limit: 1}); err == nil {
		t.Fatal("no error")
	}
}

func TestUsageCounting(t *testing.T) {
	for name, c := range map[string]struct {
		tail string
		want Use
		ok   bool
	}{
		"openai":    {`data: {"timings":{"cache_n":100,"prompt_n":20,"predicted_n":7,"predicted_ms":350.5}}` + "\n\ndata: [DONE]\n\n", Use{Requests: 1, Input: 120, Cached: 100, Output: 7, GenMS: 350.5}, true},
		"anthropic": {`{"usage":{"cache_read_input_tokens":10,"input_tokens":5,"output_tokens":0}} {"usage":{"output_tokens":9}}`, Use{Requests: 1, Input: 15, Cached: 10, Output: 9}, true},
		"stopped":   {`data: {"choices":[]}`, Use{}, false},
	} {
		if got, ok := parseUse([]byte(c.tail)); ok != c.ok || ok && got != c.want {
			t.Errorf("%s: %+v %v", name, got, ok)
		}
	}
	// A long streamed answer: only the end is kept, everything is passed on.
	long := strings.Repeat("data: {}\n\n", 20000) + `data: {"timings":{"prompt_n":3,"predicted_n":4,"predicted_ms":8}}`
	path := filepath.Join(t.TempDir(), "usage.json")
	u := usageLog{path: path}
	now := time.Date(2026, 12, 27, 23, 0, 0, 0, time.Local)
	u.add(now.AddDate(-2, 0, 0), "m", Use{Requests: 1})
	m := &meter{ReadCloser: io.NopCloser(strings.NewReader(long)), start: time.Now().Add(-time.Second), stream: true, done: func(n Use) { u.add(now, "m", n); u.add(now, "m", n) }}
	b, _ := io.ReadAll(m)
	m.Close()
	if string(b) != long {
		t.Fatal("the answer was changed")
	}
	again := usageLog{path: path}
	again.load()
	if s := again.days["2026-12-27"]["m"]; s == nil || s.Requests != 2 || s.Output != 8 || s.GenMS != 16 || s.FirstMS < 2000 || len(again.days) != 1 {
		t.Fatalf("saved %+v in %d days", s, len(again.days))
	}
}

func TestAgentConnection(t *testing.T) {
	home := t.TempDir()
	for _, k := range []string{"OPENCODE_CONFIG", "XDG_CONFIG_HOME", "PI_CODING_AGENT_DIR"} {
		t.Setenv(k, "")
	}
	a := testApp(t)
	gguf := filepath.Join(home, "m.gguf")
	os.WriteFile(gguf, []byte("x"), 0o600)
	a.Lib.Add(library.Model{ID: "qwen:q4", Name: "Qwen", Files: []string{gguf}})
	file := filepath.Join(home, ".config", "opencode", "opencode.json")
	os.MkdirAll(filepath.Dir(file), 0o755)
	before := `{"theme":"x<y","big":12345678901234567890,"provider":{"other":{"a":1}}}`
	os.WriteFile(file, []byte(before), 0o640)
	view := func(id string) AgentView {
		for _, v := range a.agentViews(home) {
			if v.ID == id {
				return v
			}
		}
		return AgentView{}
	}
	if view("opencode").Connected {
		t.Fatal("connected before Connect")
	}
	if err := a.connectAgent(home, "opencode", true); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(file)
	for _, want := range []string{`"x<y"`, "12345678901234567890", `"other"`, `"qwen:q4"`, "http://127.0.0.1:11500/v1"} {
		if !strings.Contains(string(b), want) {
			t.Fatalf("%s missing in %s", want, b)
		}
	}
	if v := view("opencode"); !v.Connected || v.Stale {
		t.Fatalf("after Connect: %+v", v)
	}
	a.Cfg.Update(func(s *config.Settings) { s.ContextSize = 32768 })
	if !view("opencode").Stale {
		t.Fatal("changed settings were not noticed")
	}
	if err := a.connectAgent(home, "opencode", false); err != nil {
		t.Fatal(err)
	}
	b, _ = os.ReadFile(file)
	saved, _ := os.ReadFile(file + ".before-ivme")
	if strings.Contains(string(b), "ivme") || !strings.Contains(string(b), `"other"`) || string(saved) != before {
		t.Fatalf("after disconnecting: %s, copy %s", b, saved)
	}
	if st, _ := os.Stat(file); st.Mode().Perm() != 0o640 {
		t.Fatalf("mode %v", st.Mode())
	}
	// A file with comments is left alone.
	commented := []byte("{\n  // mine\n  \"a\": 1\n}")
	os.WriteFile(file, commented, 0o600)
	if err := a.connectAgent(home, "opencode", true); err == nil {
		t.Fatal("a file with comments was rewritten")
	}
	if b, _ := os.ReadFile(file); !bytes.Equal(b, commented) {
		t.Fatal("the file changed")
	}
	// Pi has no file yet.
	if err := a.connectAgent(home, "pi", true); err != nil || !view("pi").Connected {
		t.Fatalf("pi: %v", err)
	}
	if a.connectAgent(home, "claude", true) == nil {
		t.Fatal("claude has no file to write")
	}
}

func TestFindModelsOfOtherApps(t *testing.T) {
	a := testApp(t)
	root := t.TempDir()
	put := func(p string) string {
		p = filepath.Join(root, p)
		os.MkdirAll(filepath.Dir(p), 0o755)
		os.WriteFile(p, []byte("x"), 0o600)
		return p
	}
	put("lm/big-Q4_K_M-00001-of-00002.gguf")
	put("lm/big-Q4_K_M-00002-of-00002.gguf")
	put("lm/mmproj-big.gguf")
	blob := put("hub/blobs/abc")
	os.MkdirAll(filepath.Join(root, "hub/snapshots/1"), 0o755)
	if err := os.Symlink(blob, filepath.Join(root, "hub/snapshots/1/small-Q8_0.gguf")); err != nil {
		t.Skip("no links here")
	}
	os.Symlink(filepath.Join(root, "gone"), filepath.Join(root, "hub/snapshots/1/gone.gguf"))
	a.Lib.Add(library.Model{ID: "s", Name: "s", Files: []string{blob}})
	got := a.findModels([]appFolder{{"LM Studio", filepath.Join(root, "lm")}, {"Hugging Face", filepath.Join(root, "hub")}, {"none", filepath.Join(root, "none")}})
	if len(got) != 2 || got[0].Name != "big-Q4_K_M" || len(got[0].files) != 3 || got[0].Size != 2 || got[0].Added || got[1].App != "Hugging Face" || !got[1].Added {
		t.Fatalf("%+v", got)
	}
}
