package localimg

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"ivme/internal/engine"
	"ivme/internal/platform"
)

// Progress is how far the picture being made is.
type Progress struct {
	Busy    bool   `json:"busy"`
	Phase   string `json:"phase"` // "load", "draw", "finish"
	Step    int    `json:"step"`
	Steps   int    `json:"steps"`
	Preview int    `json:"preview"` // counts up with every new preview, 0 = none yet
}

type runState struct {
	mu   sync.Mutex // held while the program runs
	pmu  sync.Mutex
	prog Progress
	pic  []byte // the newest preview
}

// Progress returns the state of the running picture.
func (e *Engine) Progress() Progress {
	e.run.pmu.Lock()
	defer e.run.pmu.Unlock()
	return e.run.prog
}

// Preview returns the picture as it looks so far, or nil.
func (e *Engine) Preview() []byte {
	e.run.pmu.Lock()
	defer e.run.pmu.Unlock()
	return e.run.pic
}

func (e *Engine) set(fn func(*Progress)) {
	e.run.pmu.Lock()
	fn(&e.run.prog)
	e.run.pmu.Unlock()
}

// Request describes a picture to make.
type Request struct {
	Model  Model
	Dir    string // folder with the model's files
	Prompt string
	Aspect string
	Small  bool   // fewer pixels, for computers without a strong card
	Log    string // file that gets the program's output
}

// ErrBusy means another picture is still being made.
var ErrBusy = errors.New("another picture is still being made")

// barRe matches the sampling bar: "|=====>    | 3/8 - 1.20it/s".
var barRe = regexp.MustCompile(`\|[=> ]*\|\s*(\d+)/(\d+)\s`)

// Make draws a picture and returns it as PNG. It runs the program once and
// lets it end, so all memory is free again afterwards.
func (e *Engine) Make(ctx context.Context, r Request) ([]byte, error) {
	in, ok := e.Current()
	if !ok {
		return nil, errors.New("the picture engine is not installed")
	}
	if !e.run.mu.TryLock() {
		return nil, ErrBusy
	}
	defer e.run.mu.Unlock()
	tmp, err := os.MkdirTemp("", "ivme-image-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp)

	exe := filepath.Join(e.dir, filepath.FromSlash(in.Program))
	// A broken graphics driver ends the program: then use less of the card,
	// and at last only the processor.
	var pic []byte
	for _, env := range [][]string{nil, engine.BasicGPU, engine.NoGPU} {
		var driver bool
		if pic, driver, err = e.draw(ctx, exe, env, tmp, r); !driver {
			break
		}
	}
	return pic, err
}

// draw runs the program once. driver reports that it failed because of the
// graphics driver.
func (e *Engine) draw(ctx context.Context, exe string, env []string, tmp string, r Request) (_ []byte, driver bool, _ error) {
	out, preview := filepath.Join(tmp, "out.png"), filepath.Join(tmp, "preview.png")
	cmd := exec.CommandContext(ctx, exe, args(r, out, preview)...)
	cmd.Dir = filepath.Dir(exe)
	cmd.Env = append(engine.LibraryEnv(cmd.Dir), env...)
	cmd.WaitDelay = waitDelay
	platform.PrepareChild(cmd)
	logw := &output{steps: r.Model.Steps, on: e.set}
	if r.Log != "" {
		os.MkdirAll(filepath.Dir(r.Log), 0o755)
		if f, err := os.Create(r.Log); err == nil {
			defer f.Close()
			logw.file = f
		}
	}
	cmd.Stdout, cmd.Stderr = logw, logw

	e.run.pmu.Lock()
	e.run.prog, e.run.pic = Progress{Busy: true, Phase: "load", Steps: r.Model.Steps}, nil
	e.run.pmu.Unlock()
	defer e.set(func(p *Progress) { *p = Progress{} })

	if err := cmd.Start(); err != nil {
		return nil, false, err
	}
	platform.TieToParent(cmd.Process)
	stop, watched := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(watched)
		e.watch(preview, stop)
	}()
	err := cmd.Wait()
	close(stop)
	<-watched
	if ctx.Err() != nil {
		return nil, false, ctx.Err()
	}
	pic, rerr := os.ReadFile(out)
	if err != nil || rerr != nil || !wholePNG(pic) {
		return nil, slices.ContainsFunc(logw.lines, engine.DriverFailed), fmt.Errorf("the picture could not be made: %s", logw.reason(err))
	}
	return pic, false, nil
}

func args(r Request, out, preview string) []string {
	var a []string
	for _, f := range r.Model.Files {
		a = append(a, f.Flag, filepath.Join(r.Dir, f.Name))
	}
	w, h := r.Model.size(r.Aspect, r.Small)
	return append(a,
		"--prompt", r.Prompt, "--cfg-scale", "1", "--steps", strconv.Itoa(r.Model.Steps), "--sampling-method", "euler",
		"--width", strconv.Itoa(w), "--height", strconv.Itoa(h), "--seed", "-1",
		"--preview", "proj", "--preview-path", preview, "--output", out)
}

// watch keeps the newest complete preview in memory.
func (e *Engine) watch(path string, stop <-chan struct{}) {
	t := time.NewTicker(400 * time.Millisecond)
	defer t.Stop()
	var last time.Time
	for {
		select {
		case <-stop:
			return
		case <-t.C:
		}
		st, err := os.Stat(path)
		if err != nil || st.ModTime().Equal(last) {
			continue
		}
		b, err := os.ReadFile(path)
		if err != nil || !wholePNG(b) {
			continue // still being written: look again
		}
		last = st.ModTime()
		e.run.pmu.Lock()
		e.run.pic = b
		e.run.prog.Preview++
		e.run.pmu.Unlock()
	}
}

func wholePNG(b []byte) bool {
	return bytes.HasPrefix(b, []byte("\x89PNG\r\n\x1a\n")) && bytes.HasSuffix(b, []byte("IEND\xaeB`\x82"))
}

// output reads what the program prints: the progress bar and, if it fails,
// the reason.
type output struct {
	steps int
	on    func(func(*Progress))
	file  io.Writer
	buf   []byte
	lines []string
}

func (o *output) Write(b []byte) (int, error) {
	if o.file != nil {
		o.file.Write(b)
	}
	o.buf = append(o.buf, b...)
	for {
		i := bytes.IndexAny(o.buf, "\r\n")
		if i < 0 {
			break
		}
		o.line(string(o.buf[:i]))
		o.buf = o.buf[i+1:]
	}
	// The bar is rewritten in place: it may not end its line for a while.
	o.bar(string(o.buf))
	if len(o.buf) > 64<<10 {
		o.buf = nil
	}
	return len(b), nil
}

func (o *output) bar(s string) bool {
	m := barRe.FindStringSubmatch(s)
	if m == nil {
		return false
	}
	step, _ := strconv.Atoi(m[1])
	steps, _ := strconv.Atoi(m[2])
	if steps != o.steps {
		return true // a bar for something else
	}
	o.on(func(p *Progress) {
		if p.Phase == "finish" {
			return
		}
		p.Phase, p.Step = "draw", step
		if step >= steps {
			p.Phase = "finish"
		}
	})
	return true
}

func (o *output) line(s string) {
	if s = strings.TrimSpace(s); s == "" || o.bar(s) {
		return
	}
	if o.lines = append(o.lines, s); len(o.lines) > 60 {
		o.lines = o.lines[1:]
	}
}

// errRe matches an error line: "[E] what happened --- file.cpp:12".
var errRe = regexp.MustCompile(`\[(?:E|ERROR)\s*\]\s*(.+?)(?:\s+---\s+\S+:\d+)?$`)

// reason is the first error of the last lines: the ones after it follow from it.
func (o *output) reason(err error) string {
	for _, l := range o.lines {
		if m := errRe.FindStringSubmatch(l); m != nil {
			return m[1]
		}
	}
	if n := len(o.lines); n > 0 {
		return o.lines[n-1]
	}
	if err != nil {
		return err.Error()
	}
	return "no picture came out"
}
