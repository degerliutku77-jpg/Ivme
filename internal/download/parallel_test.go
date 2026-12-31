package download

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func smallParallel(t *testing.T) {
	old := ParallelMin
	ParallelMin = 1 << 20
	t.Cleanup(func() { ParallelMin = old })
}

// countingServer serves data with ranges and counts requests and bytes.
func countingServer(data []byte, delay time.Duration, reqs, bytesOut *atomic.Int64) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reqs.Add(1)
		if delay > 0 {
			time.Sleep(delay)
		}
		cw := &countWriter{ResponseWriter: w, n: bytesOut}
		http.ServeContent(cw, r, "m.gguf", time.Time{}, bytes.NewReader(data))
	}))
}

type countWriter struct {
	http.ResponseWriter
	n *atomic.Int64
}

func (c *countWriter) Write(b []byte) (int, error) {
	n, err := c.ResponseWriter.Write(b)
	c.n.Add(int64(n))
	return n, err
}

func TestParallelDownload(t *testing.T) {
	smallParallel(t)
	data := payload(30<<20 + 4321)
	var reqs, out atomic.Int64
	srv := countingServer(data, 0, &reqs, &out)
	defer srv.Close()
	dest := filepath.Join(t.TempDir(), "m.gguf")
	m := New()
	id := m.Add(&Job{Title: "p", Tasks: []Task{{URL: srv.URL, Dest: dest, Size: int64(len(data)), SHA256: sum(data)}}})
	s := m.Wait(context.Background(), id)
	if s.State != Done || s.Done != s.Total {
		t.Fatalf("snapshot: %+v", s)
	}
	got, _ := os.ReadFile(dest)
	if !bytes.Equal(got, data) {
		t.Fatal("content differs")
	}
	if reqs.Load() < 2 {
		t.Fatalf("only %d requests: not parallel", reqs.Load())
	}
	for _, f := range []string{dest + ".part", stateFile(dest)} {
		if _, err := os.Stat(f); !os.IsNotExist(err) {
			t.Fatalf("%s left behind", f)
		}
	}
}

func TestParallelResumeKeepsWhatWasDownloaded(t *testing.T) {
	smallParallel(t)
	data := payload(24 << 20)
	var reqs, out atomic.Int64
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reqs.Add(1)
		cw := &countWriter{ResponseWriter: &slowWriter{w}, n: &out}
		http.ServeContent(cw, r, "m", time.Time{}, bytes.NewReader(data))
	}))
	defer slow.Close()
	dest := filepath.Join(t.TempDir(), "m.gguf")
	task := Task{URL: slow.URL, Dest: dest, Size: int64(len(data)), SHA256: sum(data)}

	ctx, cancel := context.WithCancel(context.Background())
	var pos atomic.Int64
	done := make(chan error, 1)
	go func() { done <- FetchParallel(ctx, slow.Client(), task, func(p int64) { pos.Store(p) }, nil) }()
	for pos.Load() < 4<<20 {
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("interrupted: %v", err)
	}
	saved := partHave(task)
	if saved < 4<<20 {
		t.Fatalf("state only remembers %d bytes", saved)
	}

	var start int64 = -1
	var fastOut atomic.Int64
	fast := countingServer(data, 0, &reqs, &fastOut)
	defer fast.Close()
	task.URL = fast.URL
	err := FetchParallel(context.Background(), fast.Client(), task, func(p int64) {
		if start < 0 {
			start = p
		}
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if start != saved {
		t.Fatalf("resumed at %d, saved %d", start, saved)
	}
	if sent := fastOut.Load(); sent > int64(len(data))-saved {
		t.Fatalf("downloaded %d bytes again, only %d were missing", sent, int64(len(data))-saved)
	}
	if got, _ := os.ReadFile(dest); !bytes.Equal(got, data) {
		t.Fatal("content differs")
	}
}

type slowWriter struct{ http.ResponseWriter }

func (s *slowWriter) Write(b []byte) (int, error) {
	const chunk = 64 << 10
	n := 0
	for len(b) > 0 {
		c := min(len(b), chunk)
		m, err := s.ResponseWriter.Write(b[:c])
		n += m
		if err != nil {
			return n, err
		}
		s.ResponseWriter.(http.Flusher).Flush()
		time.Sleep(2 * time.Millisecond)
		b = b[c:]
	}
	return n, nil
}

// A server that ignores Range still works, over one connection.
func TestParallelFallsBackWithoutRanges(t *testing.T) {
	smallParallel(t)
	data := payload(10<<20 + 7)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "10485767")
		w.WriteHeader(200)
		w.Write(data)
	}))
	defer srv.Close()
	dest := filepath.Join(t.TempDir(), "m.gguf")
	m := New()
	id := m.Add(&Job{Title: "p", Tasks: []Task{{URL: srv.URL, Dest: dest, Size: int64(len(data)), SHA256: sum(data)}}})
	if s := m.Wait(context.Background(), id); s.State != Done {
		t.Fatalf("snapshot: %+v", s)
	}
	if got, _ := os.ReadFile(dest); !bytes.Equal(got, data) {
		t.Fatal("content differs")
	}
}

// A .part file from the one-connection download is continued, not thrown away.
func TestOldPartFileIsContinued(t *testing.T) {
	smallParallel(t)
	data := payload(12 << 20)
	var reqs, out atomic.Int64
	srv := countingServer(data, 0, &reqs, &out)
	defer srv.Close()
	dest := filepath.Join(t.TempDir(), "m.gguf")
	os.WriteFile(dest+".part", data[:5<<20], 0o644)
	task := Task{URL: srv.URL, Dest: dest, Size: int64(len(data)), SHA256: sum(data)}
	if useParallel(task) {
		t.Fatal("old part file should keep the one-connection download")
	}
	m := New()
	id := m.Add(&Job{Title: "p", Tasks: []Task{task}})
	if s := m.Wait(context.Background(), id); s.State != Done {
		t.Fatalf("snapshot: %+v", s)
	}
	if out.Load() > 8<<20 {
		t.Fatalf("downloaded %d bytes, 7 MB were missing", out.Load())
	}
	if got, _ := os.ReadFile(dest); !bytes.Equal(got, data) {
		t.Fatal("content differs")
	}
}

func TestParallelBadChecksum(t *testing.T) {
	smallParallel(t)
	data := payload(9 << 20)
	var reqs, out atomic.Int64
	srv := countingServer(data, 0, &reqs, &out)
	defer srv.Close()
	dest := filepath.Join(t.TempDir(), "m.gguf")
	err := FetchParallel(context.Background(), srv.Client(), Task{URL: srv.URL, Dest: dest, Size: int64(len(data)), SHA256: sum([]byte("x"))}, func(int64) {}, nil)
	if !errors.Is(err, errChecksum) {
		t.Fatalf("err = %v", err)
	}
	for _, f := range []string{dest, dest + ".part", stateFile(dest)} {
		if _, err := os.Stat(f); !os.IsNotExist(err) {
			t.Fatalf("%s kept", f)
		}
	}
}

func TestCancelRemovesSegmentState(t *testing.T) {
	smallParallel(t)
	data := payload(16 << 20)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(&slowWriter{w}, r, "m", time.Time{}, bytes.NewReader(data))
	}))
	defer srv.Close()
	dest := filepath.Join(t.TempDir(), "m.gguf")
	m := New()
	id := m.Add(&Job{Title: "p", Tasks: []Task{{URL: srv.URL, Dest: dest, Size: int64(len(data))}}})
	for {
		if s, _ := m.Get(id); s.State == Running && s.Done > 1<<20 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	m.Cancel(id)
	if s := m.Wait(context.Background(), id); s.State != Canceled {
		t.Fatalf("state %s", s.State)
	}
	for _, f := range []string{dest + ".part", stateFile(dest)} {
		if _, err := os.Stat(f); !os.IsNotExist(err) {
			t.Fatalf("%s kept", f)
		}
	}
}

func TestWorkJob(t *testing.T) {
	m := New()
	ran := false
	id := m.Add(&Job{Title: "move", Kind: "move", WorkSize: 100, Work: func(ctx context.Context, j *Job, progress func(int64)) error {
		progress(60)
		ran = true
		return nil
	}})
	s := m.Wait(context.Background(), id)
	if !ran || s.State != Done || s.Done != 100 || s.Total != 100 {
		t.Fatalf("snapshot: %+v ran=%v", s, ran)
	}
}

// The check of a big file shows how far it is and stops when asked to.
func TestCheckReportsAndStops(t *testing.T) {
	data := bytes.Repeat([]byte("ivme"), 1<<20) // 4 MiB, read in four steps
	var seen []string
	var out bytes.Buffer
	if err := check(context.Background(), &out, bytes.NewReader(data), int64(len(data)), func(p string) { seen = append(seen, p) }); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(out.Bytes(), data) || strings.Join(seen, " ") != "verify:0 verify:25 verify:50 verify:75" {
		t.Fatalf("%d bytes, phases %v", out.Len(), seen)
	}
	ctx, cancel := context.WithCancel(context.Background())
	err := check(ctx, io.Discard, bytes.NewReader(data), int64(len(data)), func(string) { cancel() })
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("not stopped: %v", err)
	}
	j := &Job{}
	j.phase.Store("verify:42")
	if s := New().snapshot(j); s.Phase != "verify" || s.Checked != 42 {
		t.Fatalf("snapshot: %+v", s)
	}
}

// A small urgent job does not wait behind a big download, which goes on
// afterwards.
func TestUrgentGoesFirst(t *testing.T) {
	m := New()
	slow := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/big" {
			w.Header().Set("Content-Length", "8")
			w.Write([]byte("1234"))
			w.(http.Flusher).Flush()
			select {
			case <-slow:
				w.Write([]byte("5678"))
			case <-r.Context().Done():
			}
			return
		}
		w.Write([]byte("ok"))
	}))
	defer srv.Close()
	dir := t.TempDir()
	big := m.Add(&Job{Tasks: []Task{{URL: srv.URL + "/big", Dest: filepath.Join(dir, "big"), Size: 8}}})
	for i := 0; i < 200; i++ {
		if s, _ := m.Get(big); s.Done == 4 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	small := m.Add(&Job{Urgent: true, Tasks: []Task{{URL: srv.URL + "/small", Dest: filepath.Join(dir, "small"), Size: 2}}})
	if s := m.Wait(ctx, small); s.State != Done {
		t.Fatalf("urgent: %+v", s)
	}
	close(slow)
	if s := m.Wait(ctx, big); s.State != Done {
		t.Fatalf("big: %+v", s)
	}
}
