package server

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"unicode/utf8"
)

// Memory is what Ivme keeps about the user, and the characters the user
// made. It is memory.json in the data folder, and goes where that goes.
type Memory struct {
	Off   bool         `json:"off"`   // remember nothing new, and tell the models nothing
	Cloud bool         `json:"cloud"` // tell cloud models too
	Items []MemoryItem `json:"items"`
	Roles []Role       `json:"roles"`
}

// MemoryItem is one thing the user said about themselves.
type MemoryItem struct {
	ID   string `json:"id"`
	Text string `json:"text"`
	At   string `json:"at,omitempty"`
}

// Role is a character: instructions with a name.
type Role struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Emoji string `json:"emoji,omitempty"`
	Text  string `json:"text"`
}

const maxMemory = 100

var memoryMu sync.Mutex

func (a *App) memoryPath() string { return filepath.Join(a.DataDir, "memory.json") }

func (a *App) handleMemory(w http.ResponseWriter, r *http.Request) {
	memoryMu.Lock()
	defer memoryMu.Unlock()
	m := Memory{Items: []MemoryItem{}, Roles: []Role{}}
	b, err := os.ReadFile(a.memoryPath())
	if err == nil {
		err = json.Unmarshal(b, &m)
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		fail(w, 500, err)
		return
	}
	writeJSON(w, 200, m)
}

func (a *App) handleMemorySave(w http.ResponseWriter, r *http.Request) {
	var m Memory
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&m); err != nil {
		fail(w, 400, err)
		return
	}
	items := []MemoryItem{}
	for _, it := range m.Items {
		if it.Text = strings.TrimSpace(it.Text); it.Text != "" && utf8.RuneCountInString(it.Text) <= 500 {
			items = append(items, it)
		}
	}
	m.Items = items[max(0, len(items)-maxMemory):]
	if m.Roles == nil {
		m.Roles = []Role{}
	}
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		fail(w, 500, err)
		return
	}
	memoryMu.Lock()
	defer memoryMu.Unlock()
	tmp := a.memoryPath() + ".tmp"
	if err = os.WriteFile(tmp, b, 0o600); err == nil {
		err = os.Rename(tmp, a.memoryPath())
	}
	if err != nil {
		fail(w, 500, err)
		return
	}
	writeJSON(w, 200, m)
}
