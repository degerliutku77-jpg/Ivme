// Package download fetches large files with resume, verification and a
// simple job queue.
package download

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// Task is one file to fetch.
type Task struct {
	URL    string      `json:"url"`
	Dest   string      `json:"dest"`
	Size   int64       `json:"size"`
	SHA256 string      `json:"sha256,omitempty"`
	Header http.Header `json:"-"`
}

// State of a job.
type State string

const (
	Queued   State = "queued"
	Running  State = "running"
	Paused   State = "paused"
	Done     State = "done"
	Failed   State = "failed"
	Canceled State = "canceled"
)

// ErrNoSpace means the destination drive is too full.
var ErrNoSpace = errors.New("not enough free disk space")

// Job is a group of files downloaded together (for example the shards of a model).
type Job struct {
	ID    string            `json:"id"`
	Title string            `json:"title"`
	Kind  string            `json:"kind"`
	Meta  map[string]string `json:"meta,omitempty"`
	Tasks []Task            `json:"-"`

	// OnDone runs after every file is in place. Returning an error fails the job.
	OnDone func(*Job) error `json:"-"`
	// OnCancel runs when the user cancels (to remove leftovers).
	OnCancel func(*Job) `json:"-"`
	// Work replaces the downloading for jobs that are not downloads (for
	// example moving models to another drive). It reports bytes done
	// through progress. Total is then taken from WorkSize.
	Work     func(ctx context.Context, j *Job, progress func(int64)) error `json:"-"`
	WorkSize int64                                                         `json:"-"`
	// Urgent jobs go first. A download that is running waits for them and
	// continues afterwards where it was.
	Urgent bool `json:"-"`

	total   int64
	done    atomic.Int64
	state   State
	err     string
	phase   atomic.Value // string
	created time.Time
	ended   time.Time
	cancel  context.CancelFunc
	reason  string // why the context was canceled: "pause" or "cancel"
	speed   speedometer
}

// Snapshot is a read-only view for the UI.
type Snapshot struct {
	ID      string            `json:"id"`
	Title   string            `json:"title"`
	Kind    string            `json:"kind"`
	Meta    map[string]string `json:"meta,omitempty"`
	State   State             `json:"state"`
	Phase   string            `json:"phase,omitempty"`
	Checked int               `json:"checked"` // percent, in the phase "verify"
	Total   int64             `json:"total"`
	Done    int64             `json:"done"`
	Speed   float64           `json:"speed"`
	ETA     int64             `json:"eta"` // seconds, 0 when unknown
	Error   string            `json:"error,omitempty"`
	Created time.Time         `json:"created"`
	Ended   time.Time         `json:"ended,omitzero"` // when it last stopped running
}

// Manager runs jobs one at a time so a spinning disk is not thrashed.
type Manager struct {
	mu       sync.Mutex
	jobs     []*Job
	wake     chan struct{}
	client   *http.Client
	DiskFree func(dir string) uint64
	seq      int
}

// New creates a manager and starts its worker.
func New() *Manager {
	m := &Manager{
		wake: make(chan struct{}, 1),
		client: &http.Client{Transport: &http.Transport{
			Proxy:                 http.ProxyFromEnvironment,
			DialContext:           (&net.Dialer{Timeout: 20 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
			TLSHandshakeTimeout:   20 * time.Second,
			ResponseHeaderTimeout: 60 * time.Second,
			MaxIdleConns:          16,
			MaxIdleConnsPerHost:   8,
			IdleConnTimeout:       90 * time.Second,
			// HTTP/1.1 on purpose: large files use several connections at
			// once, and HTTP/2 would squeeze them into one.
		}},
	}
	go m.worker()
	return m
}

// Client returns the HTTP client used for downloads.
func (m *Manager) Client() *http.Client { return m.client }

// Add queues a job and returns its id.
func (m *Manager) Add(j *Job) string { return m.add(j, Queued) }

// AddPaused adds a job that waits for Resume. Used for downloads that were
// interrupted when Ivme last closed.
func (m *Manager) AddPaused(j *Job) string { return m.add(j, Paused) }

func (m *Manager) add(j *Job, st State) string {
	have, _ := onDisk(j)
	j.done.Store(have)
	m.mu.Lock()
	m.seq++
	if j.ID == "" {
		j.ID = strconv.FormatInt(time.Now().UnixNano(), 36) + strconv.Itoa(m.seq)
	}
	j.state = st
	j.created = time.Now()
	j.total = j.WorkSize
	for _, t := range j.Tasks {
		j.total += t.Size
	}
	m.jobs = append(m.jobs, j)
	if j.Urgent {
		copy(m.jobs[1:], m.jobs)
		m.jobs[0] = j
		for _, o := range m.jobs {
			if o.state == Running && !o.Urgent && o.Work == nil && o.reason == "" {
				o.reason = "yield"
				o.cancel()
			}
		}
	}
	m.mu.Unlock()
	if st == Queued {
		m.kick()
	}
	return j.ID
}

// onDisk counts the bytes already downloaded and the bytes still missing.
func onDisk(j *Job) (have, need int64) {
	for _, t := range j.Tasks {
		if fi, err := os.Stat(t.Dest); err == nil && (t.Size == 0 || fi.Size() == t.Size) {
			have += fi.Size()
			continue
		}
		n := partHave(t)
		have += n
		if runtime.GOOS == "windows" && loadSegments(t.Dest, t.Size) != nil {
			continue // the full size was reserved when the download started
		}
		need += t.Size - n
	}
	return have, need
}

func (m *Manager) kick() {
	select {
	case m.wake <- struct{}{}:
	default:
	}
}

func (m *Manager) find(id string) *Job {
	for _, j := range m.jobs {
		if j.ID == id {
			return j
		}
	}
	return nil
}

// Pause stops a job but keeps the partial files.
func (m *Manager) Pause(id string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	j := m.find(id)
	if j == nil {
		return false
	}
	switch j.state {
	case Running:
		j.reason = "pause"
		j.cancel()
	case Queued:
		j.state = Paused
	}
	return true
}

// Resume re-queues a paused or failed job.
func (m *Manager) Resume(id string) bool {
	m.mu.Lock()
	j := m.find(id)
	if j == nil || (j.state != Paused && j.state != Failed) {
		m.mu.Unlock()
		return false
	}
	j.state, j.err = Queued, ""
	m.mu.Unlock()
	m.kick()
	return true
}

// Cancel stops a job and deletes its partial files.
func (m *Manager) Cancel(id string) bool {
	m.mu.Lock()
	j := m.find(id)
	if j == nil {
		m.mu.Unlock()
		return false
	}
	if j.state == Running {
		j.reason = "cancel"
		j.cancel()
		m.mu.Unlock()
		return true
	}
	if j.state == Done || j.state == Canceled {
		m.mu.Unlock()
		return false
	}
	j.state = Canceled
	m.mu.Unlock()
	m.cleanup(j)
	return true
}

// Dismiss removes a finished job from the list.
func (m *Manager) Dismiss(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i, j := range m.jobs {
		if j.ID == id && (j.state == Done || j.state == Canceled || j.state == Failed) {
			m.jobs = append(m.jobs[:i], m.jobs[i+1:]...)
			return
		}
	}
}

func (m *Manager) cleanup(j *Job) {
	for _, t := range j.Tasks {
		removePart(t.Dest)
	}
	if j.OnCancel != nil {
		j.OnCancel(j)
	}
}

// List returns snapshots, newest first.
func (m *Manager) List() []Snapshot {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]Snapshot, 0, len(m.jobs))
	for i := len(m.jobs) - 1; i >= 0; i-- {
		out = append(out, m.snapshot(m.jobs[i]))
	}
	return out
}

// Get returns one snapshot.
func (m *Manager) Get(id string) (Snapshot, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if j := m.find(id); j != nil {
		return m.snapshot(j), true
	}
	return Snapshot{}, false
}

func (m *Manager) snapshot(j *Job) Snapshot {
	phase, _ := j.phase.Load().(string)
	phase, pct, _ := strings.Cut(phase, ":")
	checked, _ := strconv.Atoi(pct)
	s := Snapshot{ID: j.ID, Title: j.Title, Kind: j.Kind, Meta: j.Meta, State: j.state, Phase: phase, Checked: checked,
		Total: j.total, Done: j.done.Load(), Error: j.err, Created: j.created, Ended: j.ended}
	if j.state == Done && s.Total > 0 {
		s.Done = s.Total // nothing is missing, whatever the last progress tick said
	}
	if j.state == Running {
		s.Speed = j.speed.rate()
		if s.Speed > 0 && s.Total > s.Done {
			s.ETA = int64(float64(s.Total-s.Done) / s.Speed)
		}
	}
	return s
}

// Busy reports whether anything is queued or running.
func (m *Manager) Busy() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, j := range m.jobs {
		if j.state == Running || j.state == Queued {
			return true
		}
	}
	return false
}

// Wait blocks until the job leaves the queued and running states.
func (m *Manager) Wait(ctx context.Context, id string) Snapshot {
	for {
		s, ok := m.Get(id)
		if !ok || (s.State != Queued && s.State != Running) {
			return s
		}
		select {
		case <-ctx.Done():
			return s
		case <-time.After(300 * time.Millisecond):
		}
	}
}

func (m *Manager) worker() {
	for {
		m.mu.Lock()
		var next *Job
		for _, j := range m.jobs {
			if j.state == Queued {
				next = j
				break
			}
		}
		if next == nil {
			m.mu.Unlock()
			<-m.wake
			continue
		}
		ctx, cancel := context.WithCancel(context.Background())
		next.cancel, next.reason, next.state, next.err = cancel, "", Running, ""
		next.speed = speedometer{}
		m.mu.Unlock()

		err := m.run(ctx, next)
		cancel()

		m.mu.Lock()
		reason := next.reason
		m.mu.Unlock()
		if reason == "cancel" {
			m.cleanup(next)
		}
		m.mu.Lock()
		next.phase.Store("")
		next.ended = time.Now()
		switch {
		case err == nil:
			next.state = Done
		case reason == "yield":
			next.state = Queued
		case reason == "pause":
			next.state = Paused
		case reason == "cancel":
			next.state = Canceled
		default:
			next.state, next.err = Failed, err.Error()
		}
		m.mu.Unlock()
	}
}

func (m *Manager) run(ctx context.Context, j *Job) error {
	if j.Work != nil {
		j.done.Store(0)
		j.phase.Store(j.Kind)
		err := j.Work(ctx, j, func(n int64) {
			j.done.Store(n)
			j.speed.add(n)
		})
		if err != nil {
			return err
		}
	}
	// Count what is already on disk and check free space for the rest.
	have, need := onDisk(j)
	j.done.Store(have)
	if m.DiskFree != nil && len(j.Tasks) > 0 && need > 0 {
		dir := filepath.Dir(j.Tasks[0].Dest)
		os.MkdirAll(dir, 0o755)
		if free := m.DiskFree(dir); free > 0 && uint64(need)+64<<20 > free {
			return fmt.Errorf("%w: %.1f GB needed, %.1f GB free", ErrNoSpace, float64(need)/1e9, float64(free)/1e9)
		}
	}
	for _, t := range j.Tasks {
		if err := ctx.Err(); err != nil {
			return err
		}
		if fi, err := os.Stat(t.Dest); err == nil && (t.Size == 0 || fi.Size() == t.Size) {
			continue
		}
		base := j.done.Load() - partHave(t)
		report := func(pos int64) {
			j.done.Store(base + pos)
			j.speed.add(base + pos)
		}
		phase := func(p string) { j.phase.Store(p) }
		err := retry(ctx, 6, j.done.Load, func() error {
			j.phase.Store("download")
			if useParallel(t) {
				err := FetchParallel(ctx, m.client, t, report, phase)
				if !errors.Is(err, errNoRanges) {
					return err
				}
				report(0)
			}
			return Fetch(ctx, m.client, t, report, phase)
		})
		if err != nil {
			return err
		}
	}
	if j.OnDone != nil {
		j.phase.Store("finish")
		if err := j.OnDone(j); err != nil {
			return err
		}
	}
	return nil
}

// retry runs fn until it succeeds. The attempts only count failures in a
// row without progress: a long download over a flaky line keeps going.
func retry(ctx context.Context, attempts int, progress func() int64, fn func() error) error {
	var err error
	for i := 0; i < attempts; i++ {
		before := progress()
		if err = fn(); err == nil || ctx.Err() != nil || !transient(err) {
			return err
		}
		if progress() > before {
			i = 0
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Duration(1<<i) * time.Second):
		}
	}
	return err
}

type httpError struct{ code int }

func (e httpError) Error() string {
	return "server returned " + strconv.Itoa(e.code) + " " + http.StatusText(e.code)
}

func transient(err error) bool {
	var he httpError
	if errors.As(err, &he) {
		return he.code == 429 || he.code >= 500
	}
	return !errors.Is(err, ErrNoSpace) && !errors.Is(err, errChecksum) && !diskFull(err)
}

// diskFull recognizes "no space left on device" from the OS.
func diskFull(err error) bool {
	var errno syscall.Errno
	if !errors.As(err, &errno) {
		return false
	}
	if runtime.GOOS == "windows" {
		return errno == 112 || errno == 39 // ERROR_DISK_FULL, ERROR_HANDLE_DISK_FULL
	}
	return errno == syscall.ENOSPC
}

var errChecksum = errors.New("checksum mismatch, the file was damaged during download")

var errStalled = errors.New("the download stalled: no data received for a while")

// StallTimeout is how long a transfer may go without receiving a byte
// before the connection is dropped and the download retried.
var StallTimeout = 90 * time.Second

// Fetch downloads one file, resuming from Dest+".part" when present.
// progress receives the byte position within this file.
func Fetch(ctx context.Context, client *http.Client, t Task, progress func(int64), phase func(string)) error {
	if err := os.MkdirAll(filepath.Dir(t.Dest), 0o755); err != nil {
		return err
	}
	part := t.Dest + ".part"
	f, err := os.OpenFile(part, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	offset, err := f.Seek(0, io.SeekEnd)
	if err != nil {
		return err
	}
	if t.Size > 0 && offset > t.Size {
		f.Truncate(0)
		offset = 0
	}
	var h hash.Hash
	if t.SHA256 != "" {
		h = sha256.New()
		if offset > 0 {
			if _, err := f.Seek(0, io.SeekStart); err != nil {
				return err
			}
			if err := check(ctx, h, f, offset, phase); err != nil {
				return err
			}
			if phase != nil {
				phase("download")
			}
		}
	}
	progress(offset)

	if t.Size == 0 || offset < t.Size {
		// A connection can go silent without closing; without this watchdog
		// the read would wait forever and block the whole download queue.
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		var stalled atomic.Bool
		watchdog := time.AfterFunc(StallTimeout, func() { stalled.Store(true); cancel() })
		defer watchdog.Stop()
		req, err := http.NewRequestWithContext(ctx, "GET", t.URL, nil)
		if err != nil {
			return err
		}
		for k, v := range t.Header {
			req.Header[k] = v
		}
		req.Header.Set("User-Agent", "ivme")
		if offset > 0 {
			req.Header.Set("Range", "bytes="+strconv.FormatInt(offset, 10)+"-")
		}
		resp, err := client.Do(req)
		if err != nil {
			if stalled.Load() {
				return errStalled
			}
			return err
		}
		defer resp.Body.Close()
		switch resp.StatusCode {
		case http.StatusPartialContent:
		case http.StatusOK:
			if offset > 0 { // server ignored the range: start over
				if err := f.Truncate(0); err != nil {
					return err
				}
				offset = 0
				if h != nil {
					h.Reset()
				}
				progress(0)
			}
		case http.StatusRequestedRangeNotSatisfiable:
			if t.Size > 0 && offset >= t.Size {
				break
			}
			f.Truncate(0)
			return httpError{503}
		default:
			return httpError{resp.StatusCode}
		}
		if _, err := f.Seek(offset, io.SeekStart); err != nil {
			return err
		}
		if resp.StatusCode != http.StatusRequestedRangeNotSatisfiable {
			buf := make([]byte, 1<<20)
			pos := offset
			for {
				n, rerr := resp.Body.Read(buf)
				watchdog.Reset(StallTimeout)
				if n > 0 {
					if _, err := f.Write(buf[:n]); err != nil {
						return err
					}
					if h != nil {
						h.Write(buf[:n])
					}
					pos += int64(n)
					progress(pos)
				}
				if rerr == io.EOF {
					break
				}
				if rerr != nil {
					if stalled.Load() {
						return errStalled
					}
					return rerr
				}
			}
			offset = pos
		}
	}
	if t.Size > 0 && offset != t.Size {
		return fmt.Errorf("incomplete download: %d of %d bytes", offset, t.Size)
	}
	if h != nil {
		if got := hex.EncodeToString(h.Sum(nil)); got != t.SHA256 {
			f.Close()
			os.Remove(part)
			return errChecksum
		}
	}
	if err := f.Sync(); err != nil {
		return err
	}
	f.Close()
	os.Remove(t.Dest)
	return os.Rename(part, t.Dest)
}

// speedometer keeps a few seconds of samples to compute a smooth rate.
type speedometer struct {
	mu      sync.Mutex
	samples []sample
}

type sample struct {
	t time.Time
	n int64
}

func (s *speedometer) add(n int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	if len(s.samples) > 0 && now.Sub(s.samples[len(s.samples)-1].t) < 200*time.Millisecond {
		return
	}
	s.samples = append(s.samples, sample{now, n})
	cut := 0
	for cut < len(s.samples) && now.Sub(s.samples[cut].t) > 6*time.Second {
		cut++
	}
	s.samples = s.samples[cut:]
}

func (s *speedometer) rate() float64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.samples) < 2 {
		return 0
	}
	a, b := s.samples[0], s.samples[len(s.samples)-1]
	dt := b.t.Sub(a.t).Seconds()
	if dt <= 0 {
		return 0
	}
	return float64(b.n-a.n) / dt
}
