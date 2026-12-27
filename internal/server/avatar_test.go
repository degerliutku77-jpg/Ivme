package server

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"ivme/internal/config"
)

func TestAvatar(t *testing.T) {
	calls := 0
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		switch r.URL.Path {
		case "/api/organizations/lab/overview":
			fmt.Fprint(w, `{"avatarUrl":"/pic.png"}`)
		case "/api/users/me/overview":
			fmt.Fprint(w, `{"avatarUrl":"/pic.png"}`)
		case "/api/organizations/page/overview":
			fmt.Fprint(w, `{"avatarUrl":"/page"}`)
		case "/api/organizations/away/overview":
			fmt.Fprint(w, `{"avatarUrl":"http://127.0.0.1:1/pic.png"}`)
		case "/pic.png":
			w.Write([]byte("\x89PNG\r\n\x1a\nrest"))
		case "/page":
			fmt.Fprint(w, `<html><script>1</script>`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer hub.Close()
	a := testApp(t)
	a.Cfg.Update(func(s *config.Settings) { s.HFEndpoint = hub.URL })
	get := func(owner string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("GET", "/", nil)
		r.SetPathValue("owner", owner)
		w := httptest.NewRecorder()
		a.handleAvatar(w, r)
		return w
	}
	for _, owner := range []string{"lab", "me"} {
		if w := get(owner); w.Code != 200 || w.Header().Get("Content-Type") != "image/png" {
			t.Errorf("%s: %d %s", owner, w.Code, w.Header())
		}
	}
	before := calls
	if w := get("lab"); w.Code != 200 || calls != before {
		t.Error("the picture was not kept")
	}
	for _, owner := range []string{"page", "away", "nobody", "..", "a/b"} {
		if w := get(owner); w.Code != 404 {
			t.Errorf("%s: %d", owner, w.Code)
		}
	}
}
