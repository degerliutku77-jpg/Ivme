// Package hf talks to the Hugging Face Hub: it lists the GGUF files of a
// repository and groups them into quantization variants.
package hf

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// File is one file in a repository.
type File struct {
	Path   string `json:"path"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256,omitempty"`
}

// Quant groups the files that make up one variant (shards included).
type Quant struct {
	Tag   string `json:"tag"`
	Dir   string `json:"dir,omitempty"`
	Files []File `json:"files"`
	Size  int64  `json:"size"`
}

// Main is the file passed to the engine (the first shard).
func (q Quant) Main() File {
	if len(q.Files) == 0 {
		return File{}
	}
	return q.Files[0]
}

// Repo is the grouped content of a repository.
type Repo struct {
	ID     string  `json:"id"`
	Quants []Quant `json:"quants"`
	MMProj []File  `json:"mmproj"`
}

// Client is a small Hub API client.
type Client struct {
	Endpoint string
	Token    string
	HTTP     *http.Client
}

// ErrNotFound means the repository does not exist or is private.
var ErrNotFound = errors.New("repository not found")

// ErrGated means the repository needs an access token.
var ErrGated = errors.New("repository requires a Hugging Face token")

type treeEntry struct {
	Type string `json:"type"`
	Path string `json:"path"`
	Size int64  `json:"size"`
	LFS  *struct {
		OID  string `json:"oid"`
		Size int64  `json:"size"`
	} `json:"lfs"`
}

var validRepo = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*/[A-Za-z0-9][A-Za-z0-9._-]*$`)

// NormalizeRepo accepts "owner/name", a hub URL or "hf.co/owner/name[:quant]".
func NormalizeRepo(s string) (repo, quant string, err error) {
	s = strings.TrimSpace(s)
	for _, p := range []string{"https://", "http://"} {
		s = strings.TrimPrefix(s, p)
	}
	for _, p := range []string{"huggingface.co/", "hf.co/", "www.huggingface.co/"} {
		s = strings.TrimPrefix(s, p)
	}
	if i := strings.Index(s, "/tree/"); i >= 0 {
		s = s[:i]
	}
	if i := strings.Index(s, "/blob/"); i >= 0 {
		s = s[:i]
	}
	s = strings.TrimSuffix(s, "/")
	if i := strings.LastIndex(s, ":"); i > 0 {
		s, quant = s[:i], s[i+1:]
	}
	if !validRepo.MatchString(s) {
		return "", "", fmt.Errorf("%q is not a Hugging Face repository (expected owner/name)", s)
	}
	return s, quant, nil
}

// List returns every file in the repository (recursively).
func (c *Client) List(ctx context.Context, repo string) ([]File, error) {
	hc := c.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: 30 * time.Second}
	}
	next := strings.TrimRight(c.Endpoint, "/") + "/api/models/" + repo + "/tree/main?recursive=true"
	var files []File
	for page := 0; next != "" && page < 50; page++ {
		req, err := http.NewRequestWithContext(ctx, "GET", next, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("User-Agent", "ivme")
		if c.Token != "" {
			req.Header.Set("Authorization", "Bearer "+c.Token)
		}
		resp, err := hc.Do(req)
		if err != nil {
			return nil, err
		}
		var entries []treeEntry
		switch {
		case resp.StatusCode == 404:
			resp.Body.Close()
			return nil, ErrNotFound
		case resp.StatusCode == 401 || resp.StatusCode == 403:
			resp.Body.Close()
			return nil, ErrGated
		case resp.StatusCode != 200:
			resp.Body.Close()
			return nil, fmt.Errorf("hugging face: %s", resp.Status)
		}
		err = json.NewDecoder(resp.Body).Decode(&entries)
		link := resp.Header.Get("Link")
		resp.Body.Close()
		if err != nil {
			return nil, err
		}
		for _, e := range entries {
			if e.Type != "file" {
				continue
			}
			f := File{Path: e.Path, Size: e.Size}
			if e.LFS != nil {
				f.SHA256 = e.LFS.OID
				if e.LFS.Size > 0 {
					f.Size = e.LFS.Size
				}
			}
			files = append(files, f)
		}
		next = nextLink(link, c.Endpoint)
	}
	return files, nil
}

var linkRe = regexp.MustCompile(`<([^>]+)>;\s*rel="next"`)

func nextLink(h, endpoint string) string {
	m := linkRe.FindStringSubmatch(h)
	if m == nil {
		return ""
	}
	u, err := url.Parse(m[1])
	if err != nil {
		return ""
	}
	if !u.IsAbs() {
		base, _ := url.Parse(endpoint)
		u = base.ResolveReference(u)
	}
	return u.String()
}

// Fetch lists and groups a repository.
func (c *Client) Fetch(ctx context.Context, repo string) (Repo, error) {
	files, err := c.List(ctx, repo)
	if err != nil {
		return Repo{}, err
	}
	r := Group(files)
	r.ID = repo
	if len(r.Quants) == 0 {
		return r, fmt.Errorf("%s has no GGUF files", repo)
	}
	return r, nil
}

// ResolveURL is the download address of a file.
func (c *Client) ResolveURL(repo, file string) string {
	parts := strings.Split(file, "/")
	for i, p := range parts {
		parts[i] = url.PathEscape(p)
	}
	return strings.TrimRight(c.Endpoint, "/") + "/" + repo + "/resolve/main/" + strings.Join(parts, "/")
}

var (
	quantRe = regexp.MustCompile(`(?i)(?:^|[-_.])((?:UD-)?(?:IQ[1-4]_(?:XXS|XS|NL|S|M)|Q[2-8]_K(?:_(?:XL|L|M|S))?|Q[2-8]_[01]|TQ[12]_0|PTQ1_0|PQ2_0|BF16|F16|F32|MXFP4(?:_MOE)?))(?:[-_.]|$)`)
	shardRe = regexp.MustCompile(`(?i)-(\d{5})-of-(\d{5})\.gguf$`)
)

// QuantTag extracts the quantization name from a file name.
func QuantTag(name string) string {
	base := shardRe.ReplaceAllString(path.Base(name), ".gguf")
	m := quantRe.FindAllStringSubmatch(base, -1)
	if len(m) == 0 {
		return ""
	}
	return strings.ToUpper(m[len(m)-1][1])
}

// Group sorts GGUF files into variants and projector files.
func Group(files []File) Repo {
	var r Repo
	groups := map[string]*Quant{}
	for _, f := range files {
		lower := strings.ToLower(f.Path)
		if !strings.HasSuffix(lower, ".gguf") || strings.Contains(lower, "imatrix") {
			continue
		}
		if strings.Contains(path.Base(lower), "mmproj") {
			r.MMProj = append(r.MMProj, f)
			continue
		}
		if auxiliary(lower) {
			continue
		}
		tag := QuantTag(f.Path)
		if tag == "" {
			tag = strings.TrimSuffix(shardRe.ReplaceAllString(path.Base(f.Path), ".gguf"), ".gguf")
		}
		dir := path.Dir(f.Path)
		if dir == "." {
			dir = ""
		}
		key := dir + "|" + tag
		q, ok := groups[key]
		if !ok {
			q = &Quant{Tag: tag, Dir: dir}
			groups[key] = q
		}
		q.Files = append(q.Files, f)
		q.Size += f.Size
	}
	for _, q := range groups {
		sort.Slice(q.Files, func(i, j int) bool { return q.Files[i].Path < q.Files[j].Path })
		r.Quants = append(r.Quants, *q)
	}
	sort.Slice(r.Quants, func(i, j int) bool {
		if r.Quants[i].Size != r.Quants[j].Size {
			return r.Quants[i].Size < r.Quants[j].Size
		}
		return r.Quants[i].Tag < r.Quants[j].Tag
	})
	sort.Slice(r.MMProj, func(i, j int) bool { return mmprojRank(r.MMProj[i].Path) < mmprojRank(r.MMProj[j].Path) })
	return r
}

// auxiliary reports files that help a model but are not one: separate
// multi-token-prediction heads (unsloth puts them in MTP/ as mtp-*.gguf) and
// draft models for speculative decoding.
func auxiliary(lowerPath string) bool {
	base := path.Base(lowerPath)
	if strings.HasPrefix(base, "mtp-") || strings.HasPrefix(base, "draft-") {
		return true
	}
	for _, dir := range strings.Split(path.Dir(lowerPath), "/") {
		if dir == "mtp" || dir == "draft" {
			return true
		}
	}
	return false
}

// mmprojRank prefers full precision projectors; they are small and quantizing them hurts.
func mmprojRank(p string) int {
	u := strings.ToUpper(path.Base(p))
	switch {
	case strings.Contains(u, "F16") && !strings.Contains(u, "BF16"):
		return 0
	case strings.Contains(u, "BF16"):
		return 1
	case strings.Contains(u, "Q8"):
		return 2
	case strings.Contains(u, "F32"):
		return 3
	}
	return 4
}

// Pick finds the variant with the given tag (case-insensitive). When several
// folders hold the same tag the smaller one wins.
func (r Repo) Pick(tag string) (Quant, bool) {
	tag = strings.ToUpper(strings.TrimSpace(tag))
	for _, q := range r.Quants {
		if strings.ToUpper(q.Tag) == tag {
			return q, true
		}
	}
	return Quant{}, false
}

// Query is a search for GGUF models on the hub.
type Query struct {
	Text   string
	Sort   string // trendingScore, downloads, likes, createdAt
	Tags   []string
	Task   string // pipeline tag
	Cursor string // from the previous page
	Limit  int
}

// Hit is one repository found by Search.
type Hit struct {
	ID        string    `json:"id"`
	Gated     bool      `json:"gated"`
	Likes     int       `json:"likes"`
	Downloads int       `json:"downloads"`
	Created   time.Time `json:"created"`
	Task      string    `json:"task"`
	Tags      []string  `json:"tags"`
	Params    int64     `json:"params"` // 0 when the hub does not know
	Arch      string    `json:"arch"`
	Context   int       `json:"context"`
}

// Search lists repositories with GGUF files and the cursor of the next page.
func (c *Client) Search(ctx context.Context, q Query) ([]Hit, string, error) {
	hc := c.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: 30 * time.Second}
	}
	v := url.Values{"filter": append([]string{"gguf"}, q.Tags...), "sort": {q.Sort}, "direction": {"-1"}, "limit": {strconv.Itoa(q.Limit)},
		"expand[]": {"gguf", "downloads", "likes", "gated", "pipeline_tag", "createdAt", "tags"}}
	if q.Text != "" {
		v.Set("search", q.Text)
	}
	if q.Task != "" {
		v.Set("pipeline_tag", q.Task)
	}
	if q.Cursor != "" {
		v.Set("cursor", q.Cursor)
	}
	req, err := http.NewRequestWithContext(ctx, "GET", strings.TrimRight(c.Endpoint, "/")+"/api/models?"+v.Encode(), nil)
	if err != nil {
		return nil, "", err
	}
	req.Header.Set("User-Agent", "ivme")
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, "", fmt.Errorf("hugging face: %s", resp.Status)
	}
	var raw []struct {
		ID        string    `json:"id"`
		Gated     any       `json:"gated"` // false, "auto" or "manual"
		Likes     int       `json:"likes"`
		Downloads int       `json:"downloads"`
		Created   time.Time `json:"createdAt"`
		Task      string    `json:"pipeline_tag"`
		Tags      []string  `json:"tags"`
		GGUF      struct {
			Total   int64  `json:"total"`
			Arch    string `json:"architecture"`
			Context int    `json:"context_length"`
		} `json:"gguf"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<20)).Decode(&raw); err != nil {
		return nil, "", err
	}
	var hits []Hit
	for _, m := range raw {
		gated := m.Gated != nil && m.Gated != false
		hits = append(hits, Hit{ID: m.ID, Gated: gated, Likes: m.Likes, Downloads: m.Downloads, Created: m.Created, Task: m.Task,
			Tags: m.Tags, Params: m.GGUF.Total, Arch: m.GGUF.Arch, Context: m.GGUF.Context})
	}
	cursor := ""
	if u, err := url.Parse(nextLink(resp.Header.Get("Link"), c.Endpoint)); err == nil {
		cursor = u.Query().Get("cursor")
	}
	return hits, cursor, nil
}
