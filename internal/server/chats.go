package server

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode"
)

// Chats are kept in <data>/chats, one file each, so they survive a restart
// and stay on this computer.

var chatID = regexp.MustCompile(`^[a-z0-9-]{1,40}$`)

// ChatSummary is a chat in the list.
type ChatSummary struct {
	ID       string    `json:"id"`
	Title    string    `json:"title"`
	Model    string    `json:"model,omitempty"`
	Provider string    `json:"provider,omitempty"`
	Updated  time.Time `json:"updated"`
}

func (a *App) chatsDir() string { return filepath.Join(a.DataDir, "chats") }

func (a *App) chatPath(r *http.Request) (string, error) {
	id := r.PathValue("id")
	if !chatID.MatchString(id) {
		return "", errors.New("bad chat id")
	}
	return filepath.Join(a.chatsDir(), id+".json"), nil
}

func (a *App) handleChats(w http.ResponseWriter, r *http.Request) {
	entries, _ := os.ReadDir(a.chatsDir())
	out := []ChatSummary{}
	for _, e := range entries {
		if e.IsDir() || filepath.Ext(e.Name()) != ".json" {
			continue
		}
		b, err := os.ReadFile(filepath.Join(a.chatsDir(), e.Name()))
		if err != nil {
			continue
		}
		var c ChatSummary
		if json.Unmarshal(b, &c) == nil && chatID.MatchString(c.ID) {
			out = append(out, c)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Updated.After(out[j].Updated) })
	writeJSON(w, 200, map[string]any{"chats": out})
}

// ChatHit is a chat that contains the searched words.
type ChatHit struct {
	ChatSummary
	Snippet string `json:"snippet,omitempty"` // text around the first match
}

// handleChatFind looks for words in titles and messages, newest chats first.
func (a *App) handleChatFind(w http.ResponseWriter, r *http.Request) {
	q := fold(strings.TrimSpace(r.URL.Query().Get("q")))
	out := []ChatHit{}
	if len(q) >= 2 {
		entries, _ := os.ReadDir(a.chatsDir())
		for _, e := range entries {
			if e.IsDir() || filepath.Ext(e.Name()) != ".json" {
				continue
			}
			b, err := os.ReadFile(filepath.Join(a.chatsDir(), e.Name()))
			if err != nil {
				continue
			}
			var c struct {
				ChatSummary
				Messages []struct {
					Content string `json:"content"`
				} `json:"messages"`
			}
			if json.Unmarshal(b, &c) != nil || !chatID.MatchString(c.ID) {
				continue
			}
			hit := ChatHit{ChatSummary: c.ChatSummary}
			found := false
			for _, m := range c.Messages {
				if hit.Snippet, found = around(m.Content, q); found {
					break
				}
			}
			if _, title := around(c.Title, q); found || title {
				out = append(out, hit)
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Updated.After(out[j].Updated) })
	if len(out) > 30 {
		out = out[:30]
	}
	writeJSON(w, 200, map[string]any{"chats": out})
}

// fold makes letters comparable: lower case, with the Turkish dotted and
// dotless i as one letter. It keeps the number of letters.
func fold(s string) []rune {
	out := []rune(s)
	for i, r := range out {
		switch r {
		case 'I', 'İ', 'ı':
			out[i] = 'i'
		default:
			out[i] = unicode.ToLower(r)
		}
	}
	return out
}

// around returns the text near the first q in s, on one line.
func around(s string, q []rune) (string, bool) {
	folded := fold(s)
	i := strings.Index(string(folded), string(q))
	if i < 0 {
		return "", false
	}
	at := len([]rune(string(folded)[:i]))
	text := []rune(s)
	from, to := max(0, at-30), min(len(text), at+len(q)+70)
	out := strings.Join(strings.Fields(string(text[from:to])), " ")
	if from > 0 {
		out = "…" + out
	}
	if to < len(text) {
		out += "…"
	}
	return out, true
}

func (a *App) handleChatGet(w http.ResponseWriter, r *http.Request) {
	p, err := a.chatPath(r)
	if err != nil {
		fail(w, 400, err)
		return
	}
	b, err := os.ReadFile(p)
	if err != nil {
		fail(w, 404, errors.New("chat not found"))
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Write(b)
}

func (a *App) handleChatPut(w http.ResponseWriter, r *http.Request) {
	p, err := a.chatPath(r)
	if err != nil {
		fail(w, 400, err)
		return
	}
	var c map[string]json.RawMessage
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<20)).Decode(&c); err != nil {
		fail(w, 400, err)
		return
	}
	c["id"], _ = json.Marshal(r.PathValue("id"))
	c["updated"], _ = json.Marshal(time.Now())
	b, _ := json.Marshal(c)
	if err := os.MkdirAll(a.chatsDir(), 0o755); err != nil {
		fail(w, 500, err)
		return
	}
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		fail(w, 500, err)
		return
	}
	if err := os.Rename(tmp, p); err != nil {
		fail(w, 500, err)
		return
	}
	w.WriteHeader(204)
}

func (a *App) handleChatDelete(w http.ResponseWriter, r *http.Request) {
	p, err := a.chatPath(r)
	if err != nil {
		fail(w, 400, err)
		return
	}
	os.Remove(p)
	w.WriteHeader(204)
}
