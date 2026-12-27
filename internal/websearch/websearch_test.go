package websearch

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"testing"
)

func fake(t *testing.T, blocked bool) (*Client, *httptest.Server) {
	t.Helper()
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	link := func(p string) string {
		return "//duckduckgo.com/l/?uddg=" + url.QueryEscape(srv.URL+p) + "&amp;rut=1"
	}
	mux.HandleFunc("/ddg", func(w http.ResponseWriter, r *http.Request) {
		if blocked {
			w.WriteHeader(202)
			io.WriteString(w, `<form id="challenge-form"><div class="anomaly-modal">bots</div></form>`)
			return
		}
		if r.URL.Query().Get("q") != "köprü uzunluğu" || r.URL.Query().Get("kl") != "tr-tr" {
			t.Errorf("query: %s", r.URL.RawQuery)
		}
		io.WriteString(w, `<div class="results">
<div class="result result--ad"><a class="result__a" href="https://ad.example/">Reklam</a></div>
<div class="result web-result"><h2><a class="result__a" href="`+link("/a")+`">Köprü <b>A</b></a></h2><a class="result__snippet">Özet <b>A</b></a></div>
<div class="result web-result"><a class="result__a" href="`+link("/pdf")+`">Dosya</a><a class="result__snippet">Özet B</a></div>
<div class="result web-result"><a class="result__a" href="javascript:alert(1)">Kötü</a></div>
</div>`)
	})
	mux.HandleFunc("/a", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=windows-1254")
		// "Köprünün uzunluğu 2023 metredir" in windows-1254
		io.WriteString(w, "<html><head><title>x</title><script>gizli()</script></head><body><nav>MENU</nav><div>"+
			strings.Repeat("<p>Bu paragraf ilgisiz uzun bir metindir ve sadece yer doldurmak icin burada durur.</p>", 60)+
			"<p>K\xf6pr\xfcn\xfcn uzunlu\xf0u iki ayak aras\xfdnda tam 2023 metredir.</p></div></body></html>")
	})
	mux.HandleFunc("/pdf", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/pdf")
		io.WriteString(w, "%PDF")
	})
	mux.HandleFunc("/wiki", func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"query":{"pages":[{"index":2,"title":"İki","extract":"ikinci","fullurl":"https://tr.wikipedia.org/wiki/2"},{"index":1,"title":"Bir","extract":"birinci","fullurl":"https://tr.wikipedia.org/wiki/1"}]}}`)
	})
	return &Client{DuckDuckGo: srv.URL + "/ddg", Wikipedia: srv.URL + "/wiki", HTTP: srv.Client(), pages: srv.Client()}, srv
}

func TestSearchReadsPages(t *testing.T) {
	c, srv := fake(t, false)
	res, from, err := c.Search(context.Background(), "köprü uzunluğu", "tr", 3000)
	if err != nil || from != "DuckDuckGo" || len(res) != 2 {
		t.Fatalf("%v %s %+v", err, from, res)
	}
	if res[0].Title != "Köprü A" || res[0].URL != srv.URL+"/a" || res[0].Site != "127.0.0.1" {
		t.Fatalf("first: %+v", res[0])
	}
	// The one useful line is at the end of a long page in an old Turkish encoding.
	if !strings.Contains(res[0].Text, "Köprünün uzunluğu iki ayak arasında tam 2023 metredir") {
		t.Fatalf("text: %s", res[0].Text)
	}
	if strings.Contains(res[0].Text, "gizli") || strings.Contains(res[0].Text, "MENU") {
		t.Fatalf("menus or scripts in the text: %s", res[0].Text)
	}
	if res[1].Text != "Özet B" {
		t.Fatalf("a PDF keeps its snippet: %q", res[1].Text)
	}
	if n := len(res[0].Text) + len(res[1].Text); n > 3000 {
		t.Fatalf("over budget: %d", n)
	}
}

func TestSearchFallsBackToWikipedia(t *testing.T) {
	c, _ := fake(t, true)
	c.pages = &http.Client{Transport: failing{}}
	res, from, err := c.Search(context.Background(), "x", "tr", 1000)
	if err != nil || from != "Wikipedia" || len(res) != 2 || res[0].Title != "Bir" || res[0].Text != "birinci" {
		t.Fatalf("%v %s %+v", err, from, res)
	}
	c.Wikipedia = "http://127.0.0.1:1/"
	if _, _, err = c.Search(context.Background(), "x", "tr", 1000); !errors.Is(err, ErrBlocked) {
		t.Fatalf("want ErrBlocked, got %v", err)
	}
}

type failing struct{}

func (failing) RoundTrip(*http.Request) (*http.Response, error) { return nil, io.ErrUnexpectedEOF }

func TestPagesStayOnThePublicInternet(t *testing.T) {
	for _, k := range []string{"HTTP_PROXY", "HTTPS_PROXY", "http_proxy", "https_proxy"} {
		t.Setenv(k, "")
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { t.Error("reached a local server") }))
	defer srv.Close()
	port := srv.URL[strings.LastIndex(srv.URL, ":"):]
	c := New()
	for _, u := range []string{srv.URL, "http://localhost" + port, "http://[::1]" + port, "http://0.0.0.0" + port, "http://192.168.1.1/"} {
		if _, err := c.page(context.Background(), u); err == nil {
			t.Errorf("%s was allowed", u)
		}
	}
	for ip, want := range map[string]bool{"8.8.8.8": true, "2606:4700::1111": true, "10.1.2.3": false, "169.254.169.254": false,
		"100.100.1.1": false, "::ffff:127.0.0.1": false, "fd00::1": false, "::": false} {
		if public(netip.MustParseAddr(ip)) != want {
			t.Errorf("public(%s) != %v", ip, want)
		}
	}
}

func TestCut(t *testing.T) {
	if s := cut("ığüşöç", 7); s != "ığ…" {
		t.Fatalf("%q", s)
	}
	if s := cut("abc", 0); s != "…" {
		t.Fatalf("%q", s)
	}
}
