package download

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

// Large files are fetched over several connections at once. A single
// connection to a CDN is often limited to a fraction of the line speed,
// so this is what makes big models download quickly.

// ParallelMin is the smallest file fetched over several connections.
var ParallelMin int64 = 48 << 20

// Connections is how many connections one large file uses.
var Connections = 4

// errNoRanges means the server cannot send parts of a file.
var errNoRanges = errors.New("the server does not support partial downloads")

// segments remembers which parts of a .part file are already written.
// It lives next to it as <file>.part.json.
type segments struct {
	Size int64   `json:"size"`
	Seg  int64   `json:"seg"`  // length of every segment but the last
	Done []int64 `json:"done"` // bytes written from the start of each segment
}

func stateFile(dest string) string { return dest + ".part.json" }

func newSegments(size int64) *segments {
	seg := size / 32
	seg = (seg + 1<<20 - 1) &^ (1<<20 - 1) // whole MiB
	if seg < 8<<20 {
		seg = 8 << 20
	}
	n := (size + seg - 1) / seg
	return &segments{Size: size, Seg: seg, Done: make([]int64, n)}
}

// bounds returns where segment i starts and how long it is.
func (s *segments) bounds(i int) (start, length int64) {
	start = int64(i) * s.Seg
	length = s.Seg
	if start+length > s.Size {
		length = s.Size - start
	}
	return
}

func (s *segments) sum() int64 {
	var n int64
	for _, d := range s.Done {
		n += d
	}
	return n
}

func (s *segments) valid(size int64) bool {
	if s.Size != size || s.Seg <= 0 || int64(len(s.Done)) != (size+s.Seg-1)/s.Seg {
		return false
	}
	for i, d := range s.Done {
		if _, l := s.bounds(i); d < 0 || d > l {
			return false
		}
	}
	return true
}

func loadSegments(dest string, size int64) *segments {
	b, err := os.ReadFile(stateFile(dest))
	if err != nil {
		return nil
	}
	var s segments
	if json.Unmarshal(b, &s) != nil || !s.valid(size) {
		return nil
	}
	return &s
}

func saveSegments(dest string, s *segments) error {
	b, _ := json.Marshal(s)
	tmp := stateFile(dest) + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, stateFile(dest))
}

// partHave is how many bytes of t are already downloaded.
func partHave(t Task) int64 {
	if s := loadSegments(t.Dest, t.Size); s != nil {
		return s.sum()
	}
	if fi, err := os.Stat(t.Dest + ".part"); err == nil {
		if t.Size > 0 && fi.Size() > t.Size {
			return 0
		}
		return fi.Size()
	}
	return 0
}

// removePart deletes the partial file and its state.
func removePart(dest string) {
	os.Remove(dest + ".part")
	os.Remove(stateFile(dest))
	os.Remove(stateFile(dest) + ".tmp")
}

// useParallel reports whether t should be fetched in segments. A partial file
// left by the one-connection download keeps using it, so nothing is lost.
func useParallel(t Task) bool {
	if t.Size < ParallelMin || Connections < 2 {
		return false
	}
	if _, err := os.Stat(t.Dest + ".part"); err == nil {
		return loadSegments(t.Dest, t.Size) != nil
	}
	return true
}

// FetchParallel downloads t over several connections, resuming from the
// saved segment state. It returns errNoRanges when the server cannot send
// parts of the file; nothing is kept on disk in that case.
func FetchParallel(ctx context.Context, client *http.Client, t Task, progress func(int64), phase func(string)) error {
	if t.Size <= 0 {
		return errors.New("size unknown")
	}
	if err := os.MkdirAll(filepath.Dir(t.Dest), 0o755); err != nil {
		return err
	}
	part := t.Dest + ".part"
	st := loadSegments(t.Dest, t.Size)
	if st == nil {
		removePart(t.Dest)
		st = newSegments(t.Size)
	}
	f, err := os.OpenFile(part, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	if fi, err := f.Stat(); err == nil && fi.Size() != t.Size {
		// Reserve the space up front: a full disk fails now, not at 95%.
		if err := f.Truncate(t.Size); err != nil {
			return fmt.Errorf("cannot create a %d MB file here: %w", t.Size>>20, err)
		}
	}
	if err := saveSegments(t.Dest, st); err != nil {
		return err
	}

	var (
		mu    sync.Mutex // guards st.Done
		have  atomic.Int64
		first error
		once  sync.Once
	)
	have.Store(st.sum())
	progress(have.Load())

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	fail := func(err error) {
		once.Do(func() { first = err; cancel() })
	}

	// Checkpoint: data is flushed before the state that describes it, so
	// after a crash the state never claims bytes that are not on disk.
	checkpoint := func() error {
		mu.Lock()
		snap := segments{Size: st.Size, Seg: st.Seg, Done: append([]int64(nil), st.Done...)}
		mu.Unlock()
		if err := f.Sync(); err != nil {
			return err
		}
		return saveSegments(t.Dest, &snap)
	}
	stopSaver := make(chan struct{})
	saverDone := make(chan struct{})
	go func() {
		defer close(saverDone)
		tick := time.NewTicker(5 * time.Second)
		defer tick.Stop()
		for {
			select {
			case <-stopSaver:
				return
			case <-tick.C:
				checkpoint()
			}
		}
	}()

	todo := make(chan int, len(st.Done))
	for i, d := range st.Done {
		if _, l := st.bounds(i); d < l {
			todo <- i
		}
	}
	close(todo)

	var wg sync.WaitGroup
	for w := 0; w < Connections; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			buf := make([]byte, 256<<10)
			for i := range todo {
				if err := fetchSegment(ctx, client, t, f, st, &mu, i, buf, func(n int64) {
					progress(have.Add(n))
				}); err != nil {
					fail(err)
					return
				}
			}
		}()
	}
	wg.Wait()
	close(stopSaver)
	<-saverDone
	if err := checkpoint(); err != nil && first == nil {
		first = err
	}
	if first != nil {
		if errors.Is(first, errNoRanges) {
			f.Close()
			removePart(t.Dest)
		}
		return first
	}
	if got := st.sum(); got != t.Size {
		return fmt.Errorf("incomplete download: %d of %d bytes", got, t.Size)
	}

	if t.SHA256 != "" {
		h := sha256.New()
		if err := check(ctx, h, io.NewSectionReader(f, 0, t.Size), t.Size, phase); err != nil {
			return err
		}
		if phase != nil {
			phase("download")
		}
		if hex.EncodeToString(h.Sum(nil)) != t.SHA256 {
			f.Close()
			removePart(t.Dest)
			return errChecksum
		}
	}
	if err := f.Close(); err != nil {
		return err
	}
	os.Remove(t.Dest)
	if err := os.Rename(part, t.Dest); err != nil {
		return err
	}
	os.Remove(stateFile(t.Dest))
	return nil
}

// check feeds size bytes of r to h and reports how far it is. Reading a big
// model back from a hard disk takes minutes, so it can be stopped as well.
func check(ctx context.Context, h io.Writer, r io.Reader, size int64, phase func(string)) error {
	buf := make([]byte, 1<<20)
	last := int64(-1)
	for pos := int64(0); pos < size; {
		if err := ctx.Err(); err != nil {
			return err
		}
		if p := pos * 100 / size; p != last && phase != nil {
			phase(fmt.Sprintf("verify:%d", p))
			last = p
		}
		n, err := io.ReadFull(r, buf[:min(int64(len(buf)), size-pos)])
		h.Write(buf[:n])
		pos += int64(n)
		if err != nil {
			return err
		}
	}
	return nil
}

// fetchSegment downloads what is missing of segment i. It retries on its own
// so one bad connection does not stop the others.
func fetchSegment(ctx context.Context, client *http.Client, t Task, f *os.File, st *segments, mu *sync.Mutex, i int, buf []byte, add func(int64)) error {
	start, length := st.bounds(i)
	fails := 0
	for {
		mu.Lock()
		done := st.Done[i]
		mu.Unlock()
		if done >= length {
			return nil
		}
		got, err := fetchRange(ctx, client, t, f, start+done, start+length-1, buf, func(n int64) {
			mu.Lock()
			st.Done[i] += n
			mu.Unlock()
			add(n)
		})
		if err == nil {
			continue // the loop checks whether the segment is complete
		}
		if ctx.Err() != nil || errors.Is(err, errNoRanges) || !transient(err) {
			return err
		}
		if got > 0 {
			fails = 0 // it was moving; this is a fresh problem
		}
		fails++
		if fails > 6 {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Duration(1<<(fails-1)) * time.Second):
		}
	}
}

// fetchRange writes bytes [from, to] of t into f at the same offsets.
func fetchRange(ctx context.Context, client *http.Client, t Task, f *os.File, from, to int64, buf []byte, add func(int64)) (int64, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var stalled atomic.Bool
	watchdog := time.AfterFunc(StallTimeout, func() { stalled.Store(true); cancel() })
	defer watchdog.Stop()
	req, err := http.NewRequestWithContext(ctx, "GET", t.URL, nil)
	if err != nil {
		return 0, err
	}
	for k, v := range t.Header {
		req.Header[k] = v
	}
	req.Header.Set("User-Agent", "ivme")
	req.Header.Set("Range", "bytes="+strconv.FormatInt(from, 10)+"-"+strconv.FormatInt(to, 10))
	resp, err := client.Do(req)
	if err != nil {
		if stalled.Load() {
			return 0, errStalled
		}
		return 0, err
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusPartialContent:
		if !rangeStartsAt(resp.Header.Get("Content-Range"), from) {
			return 0, errNoRanges
		}
	case http.StatusOK:
		return 0, errNoRanges
	default:
		return 0, httpError{resp.StatusCode}
	}
	pos, want := from, to-from+1
	var got int64
	for got < want {
		n, rerr := resp.Body.Read(buf[:min(int64(len(buf)), want-got)])
		watchdog.Reset(StallTimeout)
		if n > 0 {
			if _, err := f.WriteAt(buf[:n], pos); err != nil {
				return got, err
			}
			pos += int64(n)
			got += int64(n)
			add(int64(n))
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			if stalled.Load() {
				return got, errStalled
			}
			return got, rerr
		}
	}
	if got < want {
		return got, io.ErrUnexpectedEOF
	}
	return got, nil
}

// rangeStartsAt checks "bytes <from>-<to>/<size>".
func rangeStartsAt(cr string, from int64) bool {
	var a, b int64
	var size string
	if _, err := fmt.Sscanf(cr, "bytes %d-%d/%s", &a, &b, &size); err != nil {
		return false
	}
	return a == from
}
