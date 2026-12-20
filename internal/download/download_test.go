package download

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

func payload(n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(i*7 + i/251)
	}
	return b
}

func serve(data []byte, slow *atomic.Bool) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if slow != nil && slow.Load() {
			time.Sleep(50 * time.Millisecond)
		}
		http.ServeContent(w, r, "model.gguf", time.Time{}, bytes.NewReader(data))
	}))
}

func sum(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

func TestFetchResumeAndVerify(t *testing.T) {
	data := payload(3<<20 + 123)
	srv := serve(data, nil)
	defer srv.Close()
	dir := t.TempDir()
	dest := filepath.Join(dir, "m.gguf")
	// Pretend an earlier run stopped half way.
	os.WriteFile(dest+".part", data[:1<<20], 0o644)
	var last int64
	err := Fetch(context.Background(), srv.Client(), Task{URL: srv.URL, Dest: dest, Size: int64(len(data)), SHA256: sum(data)},
		func(p int64) { last = p }, nil)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(dest)
	if !bytes.Equal(got, data) || last != int64(len(data)) {
		t.Fatalf("content mismatch (len %d, last %d)", len(got), last)
	}
	if _, err := os.Stat(dest + ".part"); !os.IsNotExist(err) {
		t.Fatal("part file left behind")
	}
}

func TestFetchBadChecksum(t *testing.T) {
	data := payload(4096)
	srv := serve(data, nil)
	defer srv.Close()
	dest := filepath.Join(t.TempDir(), "m.gguf")
	err := Fetch(context.Background(), srv.Client(), Task{URL: srv.URL, Dest: dest, Size: 4096, SHA256: sum([]byte("other"))}, func(int64) {}, nil)
	if !errors.Is(err, errChecksum) {
		t.Fatalf("err = %v", err)
	}
	if _, err := os.Stat(dest); err == nil {
		t.Fatal("damaged file kept")
	}
}

func TestManagerJobLifecycle(t *testing.T) {
	data := payload(2 << 20)
	var slow atomic.Bool
	srv := serve(data, &slow)
	defer srv.Close()
	dir := t.TempDir()
	m := New()
	finished := make(chan struct{}, 1)
	id := m.Add(&Job{Title: "test", Kind: "model", Tasks: []Task{
		{URL: srv.URL + "/a", Dest: filepath.Join(dir, "a.gguf"), Size: int64(len(data))},
		{URL: srv.URL + "/b", Dest: filepath.Join(dir, "b.gguf"), Size: int64(len(data))},
	}, OnDone: func(*Job) error { finished <- struct{}{}; return nil }})
	s := m.Wait(context.Background(), id)
	if s.State != Done || s.Done != s.Total {
		t.Fatalf("snapshot: %+v", s)
	}
	select {
	case <-finished:
	default:
		t.Fatal("OnDone not called")
	}
	if m.Busy() {
		t.Fatal("still busy")
	}
}

func TestManagerNoSpace(t *testing.T) {
	m := New()
	m.DiskFree = func(string) uint64 { return 1 << 20 }
	id := m.Add(&Job{Title: "big", Tasks: []Task{{URL: "http://127.0.0.1:1/x", Dest: filepath.Join(t.TempDir(), "x"), Size: 10 << 30}}})
	s := m.Wait(context.Background(), id)
	if s.State != Failed {
		t.Fatalf("state = %s", s.State)
	}
}

func TestManagerCancelRemovesParts(t *testing.T) {
	data := payload(8 << 20)
	var slow atomic.Bool
	slow.Store(true)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Trickle the body so the job is still running when we cancel.
		w.Header().Set("Content-Length", "8388608")
		w.WriteHeader(200)
		for i := 0; i < 64; i++ {
			if _, err := w.Write(data[i*131072 : (i+1)*131072]); err != nil {
				return
			}
			w.(http.Flusher).Flush()
			time.Sleep(20 * time.Millisecond)
		}
	}))
	defer srv.Close()
	dir := t.TempDir()
	dest := filepath.Join(dir, "c.gguf")
	m := New()
	canceled := false
	id := m.Add(&Job{Title: "c", Tasks: []Task{{URL: srv.URL, Dest: dest, Size: int64(len(data))}}, OnCancel: func(*Job) { canceled = true }})
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if s, _ := m.Get(id); s.State == Running && s.Done > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	m.Cancel(id)
	s := m.Wait(context.Background(), id)
	if s.State != Canceled || !canceled {
		t.Fatalf("state = %s canceled=%v", s.State, canceled)
	}
	if _, err := os.Stat(dest + ".part"); !os.IsNotExist(err) {
		t.Fatal("part file not removed")
	}
}

// A server that stops sending in the middle of a file must not hang the
// download forever: the connection is dropped and the transfer resumed.
func TestFetchRecoversFromStall(t *testing.T) {
	old := StallTimeout
	StallTimeout = 300 * time.Millisecond
	defer func() { StallTimeout = old }()
	data := payload(256 << 10)
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			// Send half, then go silent while keeping the connection open.
			w.Header().Set("Content-Length", "262144")
			w.WriteHeader(200)
			w.Write(data[:len(data)/2])
			w.(http.Flusher).Flush()
			<-r.Context().Done()
			return
		}
		http.ServeContent(w, r, "m", time.Time{}, bytes.NewReader(data))
	}))
	defer srv.Close()
	dest := filepath.Join(t.TempDir(), "m.gguf")
	task := Task{URL: srv.URL, Dest: dest, Size: int64(len(data)), SHA256: sum(data)}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err := Fetch(ctx, http.DefaultClient, task, func(int64) {}, nil)
	if !errors.Is(err, errStalled) {
		t.Fatalf("first attempt: %v", err)
	}
	if err := retry(ctx, 3, func() int64 { return 0 }, func() error { return Fetch(ctx, http.DefaultClient, task, func(int64) {}, nil) }); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(dest); !bytes.Equal(b, data) {
		t.Fatal("content differs")
	}
}
