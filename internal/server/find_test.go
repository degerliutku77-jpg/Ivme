package server

import (
	"encoding/json"
	"io"
	"log"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"ivme/internal/config"
	"ivme/web"
)

func TestFindInChats(t *testing.T) {
	cfg, _ := config.Open(t.TempDir())
	app, err := New("test", t.TempDir(), true, cfg, web.Files(), log.New(io.Discard, "", 0))
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(app.Handler())
	defer srv.Close()
	c := client{t, srv.URL}
	c.do("PUT", "/ivme/chats/a", map[string]any{"title": "Gezi", "messages": []map[string]string{{"role": "user", "content": "Bana " + strings.Repeat("çok ", 30) + "güzel bir\nİSTANBUL ışık turu yaz"}}}, nil)
	c.do("PUT", "/ivme/chats/b", map[string]any{"title": "Istanbul bütçesi"}, nil)
	c.do("PUT", "/ivme/chats/c", map[string]any{"title": "Kek", "messages": []map[string]string{{"role": "user", "content": "tarif"}}}, nil)
	find := func(q string) []ChatHit {
		_, b := c.do("GET", "/ivme/find?q="+url.QueryEscape(q), nil, nil)
		var v struct{ Chats []ChatHit }
		if err := json.Unmarshal(b, &v); err != nil {
			t.Fatalf("%s: %v", b, err)
		}
		return v.Chats
	}
	hits := find("istanbul IŞIK")
	if len(hits) != 1 || hits[0].ID != "a" || !strings.HasPrefix(hits[0].Snippet, "…") || !strings.Contains(hits[0].Snippet, "güzel bir İSTANBUL ışık") {
		t.Fatalf("hits: %+v", hits)
	}
	if hits := find("istanbul"); len(hits) != 2 {
		t.Fatalf("title and text: %+v", hits)
	}
	if hits := find("x"); len(hits) != 0 {
		t.Fatalf("one letter: %+v", hits)
	}
}
