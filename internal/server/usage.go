package server

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"sync"
	"time"
)

// Use adds up what one model did on one day. Only numbers are kept, never
// text.
type Use struct {
	Requests int     `json:"requests"`
	Input    int     `json:"input"`  // tokens read, cached ones included
	Cached   int     `json:"cached"` // of these, taken from the cache
	Output   int     `json:"output"`
	GenMS    float64 `json:"genMs"`   // time spent writing
	FirstMS  float64 `json:"firstMs"` // sum of waits for the first word
	Firsts   int     `json:"firsts"`  // answers in FirstMS
}

// usageDays is how long the numbers are kept: a bit over a year.
const usageDays = 380

// usageLog keeps usage by day ("2026-12-27") and model id.
type usageLog struct {
	mu   sync.Mutex
	path string
	days map[string]map[string]*Use
}

func (u *usageLog) load() {
	if u.days != nil {
		return
	}
	u.days = map[string]map[string]*Use{}
	if b, err := os.ReadFile(u.path); err == nil {
		if json.Unmarshal(b, &u.days) != nil || u.days == nil {
			u.days = map[string]map[string]*Use{}
		}
	}
}

func (u *usageLog) add(at time.Time, model string, n Use) error {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.load()
	day := at.Format(time.DateOnly)
	if u.days[day] == nil {
		u.days[day] = map[string]*Use{}
		oldest := at.AddDate(0, 0, -usageDays).Format(time.DateOnly)
		for d := range u.days {
			if d < oldest {
				delete(u.days, d)
			}
		}
	}
	s := u.days[day][model]
	if s == nil {
		s = &Use{}
		u.days[day][model] = s
	}
	s.Requests += n.Requests
	s.Input += n.Input
	s.Cached += n.Cached
	s.Output += n.Output
	s.GenMS += n.GenMS
	s.FirstMS += n.FirstMS
	s.Firsts += n.Firsts
	b, err := json.Marshal(u.days)
	if err != nil {
		return err
	}
	if err := os.WriteFile(u.path+".tmp", b, 0o600); err != nil {
		return err
	}
	return os.Rename(u.path+".tmp", u.path)
}

func (u *usageLog) json() ([]byte, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.load()
	return json.Marshal(map[string]any{"days": u.days})
}

func (a *App) handleUsage(w http.ResponseWriter, r *http.Request) {
	if r.Method == "DELETE" {
		a.usage.mu.Lock()
		a.usage.days = map[string]map[string]*Use{}
		err := os.Remove(a.usage.path)
		a.usage.mu.Unlock()
		if err != nil && !os.IsNotExist(err) {
			fail(w, 500, err)
			return
		}
	}
	b, err := a.usage.json()
	if err != nil {
		fail(w, 500, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Write(b)
}

// meter reads the engine's answer on its way to the client and counts it.
// The numbers come at the end, so only the last part is kept.
type meter struct {
	io.ReadCloser
	start, first time.Time
	stream       bool
	tail         []byte
	done         func(Use)
	once         sync.Once
}

const meterTail = 16 << 10

func (m *meter) Read(p []byte) (int, error) {
	n, err := m.ReadCloser.Read(p)
	if n > 0 {
		if m.first.IsZero() {
			m.first = time.Now()
		}
		m.tail = append(m.tail, p[:n]...)
		if len(m.tail) > 2*meterTail {
			m.tail = append(m.tail[:0], m.tail[len(m.tail)-meterTail:]...)
		}
	}
	if err == io.EOF {
		m.finish()
	}
	return n, err
}

func (m *meter) Close() error {
	m.finish()
	return m.ReadCloser.Close()
}

func (m *meter) finish() {
	m.once.Do(func() {
		u, ok := parseUse(m.tail)
		if !ok {
			return // stopped early, or not an answer
		}
		if m.stream && !m.first.IsZero() {
			u.FirstMS, u.Firsts = float64(m.first.Sub(m.start).Microseconds())/1000, 1
			if u.GenMS == 0 {
				u.GenMS = float64(time.Since(m.first).Microseconds()) / 1000
			}
		}
		m.done(u)
	})
}

var useRe = map[string]*regexp.Regexp{}

func init() {
	for _, k := range []string{"prompt_n", "cache_n", "predicted_n", "predicted_ms", "input_tokens", "cache_read_input_tokens", "cached_tokens", "output_tokens"} {
		useRe[k] = regexp.MustCompile(`"` + k + `"\s*:\s*([0-9.]+)`)
	}
}

// parseUse finds the token counts at the end of an answer, in the engine's
// own "timings" or in the Anthropic and Responses "usage".
func parseUse(tail []byte) (Use, bool) {
	last := func(key string) (float64, bool) {
		all := useRe[key].FindAllSubmatch(tail, -1)
		if len(all) == 0 {
			return 0, false
		}
		v, err := strconv.ParseFloat(string(all[len(all)-1][1]), 64)
		return v, err == nil
	}
	u := Use{Requests: 1}
	if out, ok := last("predicted_n"); ok {
		in, _ := last("prompt_n")
		cached, _ := last("cache_n")
		u.GenMS, _ = last("predicted_ms")
		u.Input, u.Cached, u.Output = int(in+cached), int(cached), int(out)
		return u, true
	}
	out, ok := last("output_tokens")
	if !ok {
		return u, false
	}
	in, _ := last("input_tokens")
	u.Input, u.Output = int(in), int(out)
	if c, ok := last("cache_read_input_tokens"); ok { // counted apart from the input
		u.Cached = int(c)
		u.Input += u.Cached
	} else if c, ok := last("cached_tokens"); ok {
		u.Cached = int(c)
	}
	return u, true
}

func usagePath(dataDir string) string { return filepath.Join(dataDir, "usage.json") }
