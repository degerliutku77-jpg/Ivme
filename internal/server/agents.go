package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"

	"ivme/internal/runner"
)

// agent is a coding agent that can use Ivme's models.
type agent struct {
	id, name, exe, url string
	// config is the file Connect adds Ivme to; "" for agents that take
	// everything on the command line.
	config func(home string) string
	// path leads to Ivme's entry in that file.
	path  []string
	entry func(base string, models []agentModel) any
}

type agentModel struct {
	id, name string
	context  int
	vision   bool
}

func (m agentModel) input() []string {
	if m.vision {
		return []string{"text", "image"}
	}
	return []string{"text"}
}

func (m agentModel) output() int { return min(8192, m.context/2) }

var agents = []agent{
	{id: "claude", name: "Claude Code", exe: "claude", url: "https://code.claude.com/docs/en/overview"},
	{id: "opencode", name: "OpenCode", exe: "opencode", url: "https://opencode.ai", path: []string{"provider", "ivme"},
		config: func(home string) string {
			if p := os.Getenv("OPENCODE_CONFIG"); p != "" {
				return p
			}
			dir := os.Getenv("XDG_CONFIG_HOME")
			if dir == "" {
				dir = filepath.Join(home, ".config")
			}
			p := filepath.Join(dir, "opencode", "opencode.json")
			if _, err := os.Stat(p); err != nil {
				if _, err := os.Stat(p + "c"); err == nil {
					return p + "c"
				}
			}
			return p
		},
		entry: func(base string, models []agentModel) any {
			list := map[string]any{}
			for _, m := range models {
				list[m.id] = map[string]any{"name": m.name, "limit": map[string]int{"context": m.context, "output": m.output()},
					"modalities": map[string]any{"input": m.input(), "output": []string{"text"}}}
			}
			return map[string]any{"npm": "@ai-sdk/openai-compatible", "name": "Ivme", "options": map[string]string{"baseURL": base, "apiKey": "ivme"}, "models": list}
		}},
	{id: "codex", name: "Codex", exe: "codex", url: "https://developers.openai.com/codex/cli"},
	{id: "pi", name: "Pi", exe: "pi", url: "https://pi.dev", path: []string{"providers", "ivme"},
		config: func(home string) string {
			dir := os.Getenv("PI_CODING_AGENT_DIR")
			if dir == "" {
				dir = filepath.Join(home, ".pi", "agent")
			}
			return filepath.Join(dir, "models.json")
		},
		entry: func(base string, models []agentModel) any {
			list := []any{}
			for _, m := range models {
				list = append(list, map[string]any{"id": m.id, "name": m.name, "reasoning": false, "input": m.input(),
					"cost":          map[string]int{"input": 0, "output": 0, "cacheRead": 0, "cacheWrite": 0},
					"contextWindow": m.context, "maxTokens": m.output()})
			}
			return map[string]any{"baseUrl": base, "api": "openai-completions", "apiKey": "ivme", "models": list}
		}},
}

// AgentView is an agent as the UI shows it.
type AgentView struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	URL       string `json:"url"`
	Installed bool   `json:"installed"`
	NeedsFile bool   `json:"needsFile"` // Connect writes its settings file
	File      string `json:"file,omitempty"`
	Connected bool   `json:"connected"`
	Stale     bool   `json:"stale"` // connected, but the models have changed since
	Error     string `json:"error,omitempty"`
}

func findAgent(exe, home string) bool {
	if _, err := exec.LookPath(exe); err == nil {
		return true
	}
	dirs := []string{filepath.Join(home, ".local", "bin"), filepath.Join(home, "."+exe, "bin")}
	names := []string{exe}
	if runtime.GOOS == "windows" {
		dirs = append(dirs, filepath.Join(os.Getenv("APPDATA"), "npm"))
		names = []string{exe + ".exe", exe + ".cmd"}
	}
	for _, d := range dirs {
		for _, n := range names {
			if st, err := os.Stat(filepath.Join(d, n)); err == nil && !st.IsDir() {
				return true
			}
		}
	}
	return false
}

func (a *App) agentModels() []agentModel {
	s := a.Cfg.Get()
	opts := runner.Options{ContextSize: s.ContextSize}
	var out []agentModel
	for _, m := range a.Lib.List() {
		if len(m.Missing()) == 0 {
			out = append(out, agentModel{id: m.ID, name: m.Name, context: runner.Context(m, opts), vision: m.MMProj != ""})
		}
	}
	return out
}

var errComments = errors.New("comments")

// readObject reads a JSON settings file; a missing or empty one is {}.
func readObject(path string) (map[string]any, error) {
	b, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	obj := map[string]any{}
	b = bytes.TrimPrefix(b, []byte("\xef\xbb\xbf"))
	if len(bytes.TrimSpace(b)) == 0 {
		return obj, nil
	}
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	if err := d.Decode(&obj); err != nil || obj == nil || d.More() {
		// Rewriting it would lose what this parser cannot read.
		return nil, fmt.Errorf("%s has %w or is not plain JSON", path, errComments)
	}
	return obj, nil
}

func (g agent) current(obj map[string]any) (any, bool) {
	group, _ := obj[g.path[0]].(map[string]any)
	v, ok := group[g.path[1]]
	return v, ok
}

func sameJSON(a, b any) bool {
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return bytes.Equal(x, y)
}

func (a *App) agentViews(home string) []AgentView {
	out := []AgentView{}
	for _, g := range agents {
		v := AgentView{ID: g.id, Name: g.name, URL: g.url, Installed: findAgent(g.exe, home), NeedsFile: g.config != nil}
		if g.config != nil {
			v.File = g.config(home)
			if obj, err := readObject(v.File); err != nil {
				v.Error = err.Error()
			} else if cur, ok := g.current(obj); ok {
				v.Connected = true
				v.Stale = !sameJSON(cur, g.entry(a.apiBase(), a.agentModels()))
			}
		}
		out = append(out, v)
	}
	return out
}

func (a *App) apiBase() string { return fmt.Sprintf("http://127.0.0.1:%d/v1", a.Cfg.Get().Port) }

// connectAgent adds Ivme to the agent's settings, or takes it out. Nothing
// else in the file changes, and the first version is kept beside it.
func (a *App) connectAgent(home, id string, connect bool) error {
	for _, g := range agents {
		if g.id != id || g.config == nil {
			continue
		}
		file := g.config(home)
		obj, err := readObject(file)
		if err != nil {
			return err
		}
		raw, exists := obj[g.path[0]]
		group, ok := raw.(map[string]any)
		if exists && !ok {
			return fmt.Errorf("%s: %q is not an object", file, g.path[0])
		}
		if connect {
			if group == nil {
				group = map[string]any{}
			}
			group[g.path[1]] = g.entry(a.apiBase(), a.agentModels())
			obj[g.path[0]] = group
		} else {
			if _, ok := group[g.path[1]]; !ok {
				return nil
			}
			delete(group, g.path[1])
			if len(group) == 0 {
				delete(obj, g.path[0])
			}
		}
		var buf bytes.Buffer
		e := json.NewEncoder(&buf)
		e.SetEscapeHTML(false)
		e.SetIndent("", "  ")
		if err := e.Encode(obj); err != nil {
			return err
		}
		return replaceFile(file, buf.Bytes())
	}
	return errors.New("unknown agent")
}

// replaceFile writes b in one step, through links, keeping the file's
// permissions and a copy of the original.
func replaceFile(file string, b []byte) error {
	if p, err := filepath.EvalSymlinks(file); err == nil {
		file = p
	}
	mode := os.FileMode(0o600)
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		return err
	}
	if old, err := os.ReadFile(file); err == nil {
		if st, err := os.Stat(file); err == nil {
			mode = st.Mode().Perm()
		}
		backup := file + ".before-ivme"
		if _, err := os.Stat(backup); errors.Is(err, os.ErrNotExist) {
			if err := os.WriteFile(backup, old, mode); err != nil {
				return err
			}
		}
	}
	tmp := file + ".ivme-tmp"
	if err := os.WriteFile(tmp, b, mode); err != nil {
		return err
	}
	if err := os.Rename(tmp, file); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}

func (a *App) handleAgents(w http.ResponseWriter, r *http.Request) {
	home, err := os.UserHomeDir()
	if err != nil {
		fail(w, 500, err)
		return
	}
	writeJSON(w, 200, map[string]any{"agents": a.agentViews(home)})
}

func (a *App) handleAgentConnect(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID      string `json:"id"`
		Connect bool   `json:"connect"`
	}
	if err := decode(r, &req); err != nil {
		fail(w, 400, err)
		return
	}
	home, err := os.UserHomeDir()
	if err == nil {
		err = a.connectAgent(home, req.ID, req.Connect)
	}
	if err != nil {
		code := 500
		if errors.Is(err, errComments) {
			code = 409
		}
		fail(w, code, err)
		return
	}
	writeJSON(w, 200, map[string]any{"agents": a.agentViews(home)})
}
