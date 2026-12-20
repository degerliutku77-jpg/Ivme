package server

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"time"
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
