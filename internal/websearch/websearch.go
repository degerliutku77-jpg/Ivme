// Package websearch looks something up on the web and reads the best pages,
// so that a model without internet access can answer from them.
package websearch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/html"
)

// Result is one page that was found.
type Result struct {
	Title string `json:"title"`
	URL   string `json:"url"`
	Site  string `json:"site"`
	Text  string `json:"text"` // what the page says, or the search engine's snippet
}

// Client searches the web. The addresses are fields so tests can use local fakes.
type Client struct {
	DuckDuckGo string
	Wikipedia  string // "%s" is the language
	HTTP       *http.Client
	pages      *http.Client
}

// New returns a client for the real web.
func New() *Client {
	return &Client{
		DuckDuckGo: "https://html.duckduckgo.com/html/",
		Wikipedia:  "https://%s.wikipedia.org/w/api.php",
		HTTP:       &http.Client{Timeout: 8 * time.Second},
		pages:      pageClient(),
	}
}

// ErrBlocked means the search engine asked for a captcha instead of answering.
var ErrBlocked = errors.New("the search engine is limiting searches right now")

const (
	maxResults = 6
	maxPages   = 5 // how many results are opened and read
	pageTime   = 7 * time.Second
	agent      = "Mozilla/5.0 (compatible; Ivme)"
)

// Search finds pages about query and fills in their text. budget is about
// how many characters of text the model can take. It also returns who answered.
func (c *Client) Search(ctx context.Context, query, lang string, budget int) ([]Result, string, error) {
	from := "DuckDuckGo"
	res, err := c.duckDuckGo(ctx, query, lang)
	if err != nil || len(res) == 0 {
		if ctx.Err() != nil {
			return nil, "", ctx.Err()
		}
		wiki, werr := c.wikipedia(ctx, query, lang)
		if werr != nil || len(wiki) == 0 {
			switch {
			case err != nil:
				return nil, "", err
			case werr != nil:
				return nil, "", werr
			}
			return nil, from, nil
		}
		res, from = wiki, "Wikipedia"
	}
	c.read(ctx, res, query, budget)
	return res, from, nil
}

func (c *Client) get(ctx context.Context, u, agent string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", agent)
	resp, err := c.HTTP.Do(req)
	if err != nil && ctx.Err() == nil {
		resp, err = c.HTTP.Do(req) // a first connection sometimes hangs
	}
	return resp, err
}

func (c *Client) duckDuckGo(ctx context.Context, query, lang string) ([]Result, error) {
	region := "wt-wt"
	switch lang {
	case "tr", "de", "es", "fr":
		region = lang + "-" + lang
	}
	resp, err := c.get(ctx, c.DuckDuckGo+"?"+url.Values{"q": {query}, "kl": {region}}.Encode(), agent)
	if err != nil {
		return nil, fmt.Errorf("could not reach the search engine: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == 202 || resp.StatusCode == 403 || resp.StatusCode == 429 {
		return nil, ErrBlocked
	}
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("search engine: %s", resp.Status)
	}
	doc, err := html.Parse(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return nil, err
	}
	out := parseDuckDuckGo(doc)
	if len(out) == 0 && find(doc, func(n *html.Node) bool { return strings.Contains(attr(n, "class"), "anomaly") }) != nil {
		return nil, ErrBlocked
	}
	return out, nil
}

func parseDuckDuckGo(doc *html.Node) []Result {
	var out []Result
	seen := map[string]bool{}
	walk(doc, func(n *html.Node) bool {
		if n.Type != html.ElementNode || !hasClass(n, "result") {
			return true
		}
		if hasClass(n, "result--ad") || len(out) == maxResults {
			return false
		}
		a := find(n, func(x *html.Node) bool { return x.Data == "a" && hasClass(x, "result__a") })
		if a == nil {
			return false
		}
		r := Result{Title: squeeze(textOf(a)), URL: target(attr(a, "href"))}
		if s := find(n, func(x *html.Node) bool { return hasClass(x, "result__snippet") }); s != nil {
			r.Text = squeeze(textOf(s))
		}
		if r.Site = site(r.URL); r.Site != "" && r.Title != "" && !seen[r.URL] {
			seen[r.URL] = true
			out = append(out, r)
		}
		return false
	})
	return out
}

// target unwraps DuckDuckGo's redirect links.
func target(href string) string {
	if strings.HasPrefix(href, "//") {
		href = "https:" + href
	}
	u, err := url.Parse(href)
	if err != nil {
		return ""
	}
	if host := u.Hostname(); host == "duckduckgo.com" || strings.HasSuffix(host, ".duckduckgo.com") {
		return u.Query().Get("uddg") // "" for ads and the engine's own pages
	}
	return href
}

// site is the host shown to the user, "" unless the address is a web page.
func site(s string) string {
	u, err := url.Parse(s)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil {
		return ""
	}
	return strings.TrimPrefix(strings.ToLower(u.Hostname()), "www.")
}

func (c *Client) wikipedia(ctx context.Context, query, lang string) ([]Result, error) {
	switch lang {
	case "tr", "de", "es", "fr":
	default:
		lang = "en"
	}
	api := c.Wikipedia
	if strings.Contains(api, "%s") {
		api = fmt.Sprintf(api, lang)
	}
	resp, err := c.get(ctx, api+"?"+url.Values{
		"action": {"query"}, "format": {"json"}, "formatversion": {"2"},
		"generator": {"search"}, "gsrsearch": {query}, "gsrlimit": {"4"},
		"prop": {"extracts|info"}, "inprop": {"url"}, "exintro": {"1"}, "explaintext": {"1"}, "exlimit": {"4"},
	}.Encode(), "ivme") // Wikipedia refuses clients that look like browsers
	if err != nil {
		return nil, fmt.Errorf("could not reach the search engine: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("wikipedia: %s", resp.Status)
	}
	var j struct {
		Query struct {
			Pages []struct {
				Title   string `json:"title"`
				Index   int    `json:"index"`
				Extract string `json:"extract"`
				URL     string `json:"fullurl"`
			} `json:"pages"`
		} `json:"query"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 2<<20)).Decode(&j); err != nil {
		return nil, err
	}
	out := make([]Result, 0, len(j.Query.Pages))
	for i := 1; i <= 10; i++ { // "index" is the search order, counted from 1
		for _, p := range j.Query.Pages {
			if s := site(p.URL); p.Index == i && s != "" {
				out = append(out, Result{Title: p.Title, URL: p.URL, Site: s, Text: strings.TrimSpace(p.Extract)})
			}
		}
	}
	return out, nil
}

// read opens the first pages at the same time and swaps the snippets for
// the parts of the pages that fit the query. A page that cannot be read
// keeps its snippet.
func (c *Client) read(ctx context.Context, res []Result, query string, budget int) {
	ctx, cancel := context.WithTimeout(ctx, pageTime)
	defer cancel()
	n := min(len(res), maxPages)
	texts := make([]string, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			texts[i], _ = c.page(ctx, res[i].URL)
		}()
	}
	wg.Wait()
	// Short pages leave their share to the others.
	left := budget
	for i := range res {
		share := left / (len(res) - i)
		text := res[i].Text
		if i < n && len(texts[i]) > len(text) {
			text = pickParts(texts[i], res[i].Text, query, share)
		}
		res[i].Text = cut(text, share)
		left -= len(res[i].Text)
	}
}
