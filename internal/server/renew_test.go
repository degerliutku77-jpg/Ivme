package server

import (
	"context"
	"encoding/json"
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
	"ivme/internal/runner"
	"ivme/web"
)

// A model the engine does not know: Ivme installs the newest engine and
// starts the model by itself. The older engine stays and takes over when the
// new one fails.
func TestEngineRenewsItselfForAModel(t *testing.T) {
	up := fakeUpstream(t)
	tag := "b1"
	gh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		resp, err := http.Get(up.URL + "/gh/releases")
		if err != nil {
			t.Error(err)
			return
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		io.WriteString(w, strings.ReplaceAll(string(b), "b1", tag))
	}))
	defer gh.Close()
	cfg, _ := config.Open(t.TempDir())
	cfg.Update(func(s *config.Settings) { s.HFEndpoint = up.URL })
	app, err := New("0.5.0", t.TempDir(), true, cfg, web.Files(), log.New(io.Discard, "", 0))
	if err != nil {
		t.Fatal(err)
	}
	app.GitHubAPI = gh.URL
	defer app.Run.Stop()
	srv := httptest.NewServer(app.Handler())
	defer srv.Close()
	c := client{t, srv.URL}
	c.do("POST", "/ivme/pull", map[string]any{"repo": "test/Tiny-GGUF", "quant": "Q4_K_M"}, nil)
	for end := time.Now().Add(30 * time.Second); app.DL.Busy() && time.Now().Before(end); {
		time.Sleep(50 * time.Millisecond)
	}
	const id = "tiny:q4_k_m"
	first, ok := app.Eng.Current()
	if !ok || first.Tag != "b1" {
		t.Fatalf("engine: %+v", first)
	}
	old := filepath.Join(filepath.Dir(app.Eng.Exe(first)), "old")
	os.WriteFile(old, nil, 0o644)

	ask := func() int {
		resp, b := c.do("POST", "/v1/chat/completions", map[string]any{"model": id, "messages": []any{}}, nil)
		if resp.StatusCode != 200 {
			t.Logf("%d %s", resp.StatusCode, b)
		}
		return resp.StatusCode
	}
	// Nothing newer: the real reason is shown, not the engine's last words.
	if ask() != 503 || !strings.Contains(app.Run.Status().Error, "unknown model architecture") {
		t.Fatalf("status: %+v", app.Run.Status())
	}
	tag = "b2"
	if ask() != 200 {
		t.Fatal("no answer with the new engine")
	}
	if in, _ := app.Eng.Current(); in.Tag != "b2" || app.Run.Status().Engine != "b2" {
		t.Fatalf("engine: %+v, runner %+v", in, app.Run.Status())
	}

	// Now the new engine is the broken one.
	app.Run.Stop()
	os.Remove(old)
	second, _ := app.Eng.Current()
	os.WriteFile(filepath.Join(filepath.Dir(app.Eng.Exe(second)), "old"), nil, 0o644)
	c.do("POST", "/ivme/model/start", map[string]string{"id": id}, nil)
	for end := time.Now().Add(20 * time.Second); app.Run.Status().State != runner.Ready && time.Now().Before(end); {
		time.Sleep(50 * time.Millisecond)
	}
	if st := app.Run.Status(); st.State != runner.Ready || st.Engine != "b1" {
		t.Fatalf("older engine did not take over: %+v", st)
	}
	if order := app.Eng.For(id); len(order) != 2 || order[0].Tag != "b1" {
		t.Fatalf("not remembered: %+v", order)
	}
	var st StateView
	_, b := c.do("GET", "/ivme/state", nil, nil)
	if json.Unmarshal(b, &st); st.Engine.Renewing != "" {
		t.Fatalf("still renewing: %q", st.Engine.Renewing)
	}
}

func TestNewerVersion(t *testing.T) {
	for _, c := range []struct {
		tag, have string
		want      bool
	}{{"v0.6.0", "0.5.0", true}, {"v0.10.0", "0.9.9", true}, {"v0.5.0", "0.5.0", false}, {"v0.4.9", "0.5.0", false}, {"v0.6.0", "dev", false}, {"nightly", "0.5.0", false}} {
		if got := newerVersion(c.tag, c.have); got != c.want {
			t.Errorf("%s over %s: %v", c.tag, c.have, got)
		}
	}
	up := fakeUpstream(t)
	cfg, _ := config.Open(t.TempDir())
	app, _ := New("0.5.0", t.TempDir(), true, cfg, web.Files(), log.New(io.Discard, "", 0))
	app.Home = up.URL + "/newer"
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go app.watchVersion(ctx)
	for end := time.Now().Add(5 * time.Second); app.State().Newer == "" && time.Now().Before(end); {
		time.Sleep(20 * time.Millisecond)
	}
	if v := app.State().Newer; v != "0.6.0" {
		t.Fatalf("newer: %q", v)
	}
}
