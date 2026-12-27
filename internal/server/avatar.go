package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

var ownerRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,95}$`)

// handleAvatar serves the profile picture of a Hugging Face account, for
// models whose maker has no logo in the app. Pictures are kept on disk.
func (a *App) handleAvatar(w http.ResponseWriter, r *http.Request) {
	owner := r.PathValue("owner")
	if !ownerRe.MatchString(owner) {
		http.NotFound(w, r)
		return
	}
	file := filepath.Join(a.DataDir, "avatars", strings.ToLower(owner))
	st, err := os.Stat(file)
	if err != nil || time.Since(st.ModTime()) > 30*24*time.Hour {
		ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
		defer cancel()
		b, ferr := a.fetchAvatar(ctx, owner)
		if ferr != nil && err != nil {
			http.NotFound(w, r)
			return
		}
		if ferr == nil {
			os.MkdirAll(filepath.Dir(file), 0o755)
			if err := os.WriteFile(file, b, 0o644); err != nil {
				a.Log.Printf("avatar: %v", err)
			}
		}
	}
	b, err := os.ReadFile(file)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", http.DetectContentType(b))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "max-age=86400")
	w.Write(b)
}

func (a *App) fetchAvatar(ctx context.Context, owner string) ([]byte, error) {
	c := a.hfClient()
	get := func(u string, limit int64) ([]byte, error) {
		req, err := http.NewRequestWithContext(ctx, "GET", u, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("User-Agent", "ivme")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()
		if resp.StatusCode != 200 {
			return nil, errors.New(resp.Status)
		}
		b, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
		if err == nil && int64(len(b)) > limit {
			err = errors.New("too large")
		}
		return b, err
	}
	base, err := url.Parse(strings.TrimRight(c.Endpoint, "/"))
	if err != nil {
		return nil, err
	}
	var b []byte
	for _, kind := range []string{"organizations", "users"} {
		if b, err = get(base.String()+"/api/"+kind+"/"+owner+"/overview", 1<<20); err == nil {
			break
		}
	}
	if err != nil {
		return nil, err
	}
	var info struct {
		Avatar string `json:"avatarUrl"`
	}
	if err := json.Unmarshal(b, &info); err != nil {
		return nil, err
	}
	ref, err := url.Parse(info.Avatar)
	if err != nil || info.Avatar == "" {
		return nil, errors.New("no picture")
	}
	u := base.ResolveReference(ref)
	if u.Host != base.Host && !(u.Scheme == "https" && strings.HasSuffix(u.Hostname(), ".huggingface.co")) {
		return nil, fmt.Errorf("picture on another site: %s", u.Host)
	}
	if b, err = get(u.String(), 3<<20); err != nil {
		return nil, err
	}
	if !strings.HasPrefix(http.DetectContentType(b), "image/") {
		return nil, errors.New("not a picture")
	}
	return b, nil
}
