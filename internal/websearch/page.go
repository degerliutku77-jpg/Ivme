package websearch

import (
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/net/html"
	"golang.org/x/net/html/charset"
)

var errPrivate = errors.New("address is not on the public internet")

// cgnat is shared address space (also used by VPNs such as Tailscale).
var cgnat = netip.MustParsePrefix("100.64.0.0/10")

func public(ip netip.Addr) bool {
	ip = ip.Unmap()
	return ip.IsGlobalUnicast() && !ip.IsPrivate() && !cgnat.Contains(ip)
}

// pageClient reads pages chosen by a search engine. It refuses addresses on
// this computer and the home network, also after a redirect or a DNS trick:
// the check runs on the address that is really being connected to.
func pageClient() *http.Client {
	var proxies sync.Map // the user's own proxy may well be on a private address
	dial := func(ctx context.Context, network, addr string) (net.Conn, error) {
		d := net.Dialer{Timeout: 5 * time.Second}
		if _, ok := proxies.Load(addr); !ok {
			d.Control = func(_, address string, _ syscall.RawConn) error {
				ap, err := netip.ParseAddrPort(address)
				if err != nil || !public(ap.Addr()) {
					return errPrivate
				}
				return nil
			}
		}
		return d.DialContext(ctx, network, addr)
	}
	proxy := func(r *http.Request) (*url.URL, error) {
		// Behind a proxy the address is not ours to look up; names and
		// numbers that are plainly private are still refused.
		host := strings.ToLower(r.URL.Hostname())
		if ip, err := netip.ParseAddr(host); err == nil && !public(ip) {
			return nil, errPrivate
		} else if err != nil && (!strings.Contains(host, ".") || strings.HasSuffix(host, ".local") || strings.HasSuffix(host, ".localhost") || strings.HasSuffix(host, ".internal")) {
			return nil, errPrivate
		}
		u, err := http.ProxyFromEnvironment(r)
		if u != nil {
			port := u.Port()
			if port == "" {
				port = map[string]string{"https": "443", "socks5": "1080", "socks5h": "1080"}[u.Scheme]
				if port == "" {
					port = "80"
				}
			}
			proxies.Store(net.JoinHostPort(u.Hostname(), port), true)
		}
		return u, err
	}
	return &http.Client{
		Timeout:   pageTime,
		Transport: &http.Transport{Proxy: proxy, DialContext: dial, TLSHandshakeTimeout: 5 * time.Second, IdleConnTimeout: 20 * time.Second},
		CheckRedirect: func(r *http.Request, via []*http.Request) error {
			if len(via) > 4 {
				return errors.New("too many redirects")
			}
			return nil
		},
	}
}

// page returns the readable text of a web page.
func (c *Client) page(ctx context.Context, u string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", u, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", agent)
	req.Header.Set("Accept", "text/html,text/plain;q=0.8")
	resp, err := c.pages.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return "", errors.New(resp.Status)
	}
	ct := resp.Header.Get("Content-Type")
	kind, _, _ := mime.ParseMediaType(ct)
	if kind != "text/html" && kind != "application/xhtml+xml" && kind != "text/plain" {
		return "", fmt.Errorf("not a text page: %s", kind)
	}
	// Turkish pages are not always UTF-8.
	body, err := charset.NewReader(io.LimitReader(resp.Body, 3<<20), ct)
	if err != nil {
		return "", err
	}
	if kind == "text/plain" {
		b, err := io.ReadAll(body)
		return strings.TrimSpace(string(b)), err
	}
	doc, err := html.Parse(body)
	if err != nil {
		return "", err
	}
	return readable(doc), nil
}

var skipTags = map[string]bool{"script": true, "style": true, "noscript": true, "nav": true, "header": true, "footer": true, "aside": true,
	"form": true, "svg": true, "button": true, "select": true, "iframe": true, "template": true, "dialog": true, "head": true}

var blockTags = map[string]bool{"p": true, "div": true, "li": true, "ul": true, "ol": true, "br": true, "tr": true, "table": true, "section": true,
	"article": true, "h1": true, "h2": true, "h3": true, "h4": true, "h5": true, "h6": true, "blockquote": true, "pre": true, "dt": true, "dd": true, "figcaption": true}

// readable is the text of a page without menus and the like: one paragraph per line.
func readable(doc *html.Node) string {
	for _, tag := range []string{"article", "main"} {
		if n := find(doc, func(x *html.Node) bool { return x.Data == tag }); n != nil {
			if s := blocks(n); len(s) > 400 {
				return s
			}
		}
	}
	return blocks(doc)
}

func blocks(root *html.Node) string {
	var sb strings.Builder
	var rec func(n *html.Node)
	rec = func(n *html.Node) {
		if n.Type == html.TextNode {
			sb.WriteString(strings.Map(func(r rune) rune {
				if unicode.IsSpace(r) {
					return ' '
				}
				return r
			}, n.Data))
			return
		}
		if n.Type == html.ElementNode && (skipTags[n.Data] || attr(n, "aria-hidden") == "true" || hasAttr(n, "hidden")) {
			return
		}
		block := n.Type == html.ElementNode && blockTags[n.Data]
		if block {
			sb.WriteByte('\n')
		} else if n.Data == "td" || n.Data == "th" {
			sb.WriteString(" | ")
		}
		for k := n.FirstChild; k != nil; k = k.NextSibling {
			rec(k)
		}
		if block {
			sb.WriteByte('\n')
		}
	}
	rec(root)
	var out []string
	for _, line := range strings.Split(sb.String(), "\n") {
		if line = strings.Trim(squeeze(line), "| "); line != "" {
			out = append(out, line)
		}
	}
	return strings.Join(out, "\n")
}

// pickParts keeps the paragraphs of a long page that share words with the
// question, in the order of the page, and starts with the snippet.
func pickParts(text, snippet, query string, limit int) string {
	if len(text) <= limit {
		return text
	}
	words := map[string]bool{}
	for _, w := range tokens(query) {
		words[stem(w)] = true
	}
	type part struct{ i, score int }
	lines := strings.Split(text, "\n")
	var parts []part
	for i, l := range lines {
		if len(l) < 40 {
			continue // menu entries and buttons
		}
		hit := map[string]bool{}
		for _, w := range tokens(l) {
			if s := stem(w); words[s] {
				hit[s] = true
			}
		}
		score := len(hit) * 10
		if i < 12 {
			score += 5 // the beginning says what the page is about
		}
		parts = append(parts, part{i, score})
	}
	sort.SliceStable(parts, func(a, b int) bool { return parts[a].score > parts[b].score })
	left := limit - len(snippet) - 1
	var keep []int
	for _, p := range parts {
		n := min(len(lines[p.i]), 900) + 1
		if n > left {
			continue
		}
		left -= n
		keep = append(keep, p.i)
	}
	sort.Ints(keep)
	out := []string{snippet}
	for _, i := range keep {
		out = append(out, cut(lines[i], 900))
	}
	return strings.TrimSpace(strings.Join(out, "\n"))
}

func tokens(s string) []string {
	return strings.FieldsFunc(strings.ToLower(s), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
}

// stem keeps the start of a word: Turkish puts its endings after it.
func stem(w string) string {
	r := []rune(w)
	if len(r) > 5 {
		r = r[:5]
	}
	if len(r) < 3 {
		return "\x00" // too short to mean anything
	}
	return string(r)
}

// cut shortens s to at most n bytes, at a letter boundary.
func cut(s string, n int) string {
	if len(s) <= n {
		return s
	}
	n = max(0, n-len("…"))
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + "…"
}

func squeeze(s string) string { return strings.Join(strings.Fields(s), " ") }

// walk visits n and everything under it; visit returns false to skip the children.
func walk(n *html.Node, visit func(*html.Node) bool) {
	if !visit(n) {
		return
	}
	for k := n.FirstChild; k != nil; k = k.NextSibling {
		walk(k, visit)
	}
}

func find(root *html.Node, ok func(*html.Node) bool) *html.Node {
	var hit *html.Node
	walk(root, func(n *html.Node) bool {
		if hit == nil && n.Type == html.ElementNode && ok(n) {
			hit = n
		}
		return hit == nil
	})
	return hit
}

func attr(n *html.Node, key string) string {
	for _, a := range n.Attr {
		if a.Key == key {
			return a.Val
		}
	}
	return ""
}

func hasAttr(n *html.Node, key string) bool {
	for _, a := range n.Attr {
		if a.Key == key {
			return true
		}
	}
	return false
}

func hasClass(n *html.Node, class string) bool {
	for _, c := range strings.Fields(attr(n, "class")) {
		if c == class {
			return true
		}
	}
	return false
}

func textOf(n *html.Node) string {
	var sb strings.Builder
	walk(n, func(x *html.Node) bool {
		if x.Type == html.TextNode {
			sb.WriteString(x.Data)
		}
		return true
	})
	return sb.String()
}
