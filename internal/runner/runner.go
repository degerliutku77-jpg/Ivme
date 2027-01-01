// Package runner starts, watches and stops the inference server for one
// model at a time.
package runner

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"ivme/internal/tiers"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"ivme/internal/engine"
	"ivme/internal/library"
	"ivme/internal/platform"
)

// State of the server.
type State string

const (
	Stopped State = "stopped"
	Loading State = "loading"
	Ready   State = "ready"
	Failed  State = "failed"
)

// Options are the global settings that affect how a model starts.
type Options struct {
	ContextSize int
	SaveMemory  bool
	// Machine is the memory the model can use, for splitting it between
	// the graphics card, RAM and the SSD.
	Machine tiers.Machine
	Cores   int    // logical processors
	DataDir string // where the measured thread count is kept
}

// Context is the context size a model starts with: its own setting, the
// global one, or (for the tiered plan, which must reserve the cache) a
// size that suits most chats and agents.
func Context(m library.Model, o Options) int {
	if m.Settings.Context > 0 {
		return m.Settings.Context
	}
	if o.ContextSize > 0 {
		return fitContext(m, o, o.ContextSize)
	}
	n := 32768
	if c := m.Info.ContextLength; c > 0 && c < n {
		n = c
	}
	return fitContext(m, o, n)
}

// Tiers says where the model's weights go on this machine.
func Tiers(m library.Model, o Options) tiers.Split {
	kv := m.Info.KVBytesPerToken() * uint64(Context(m, o))
	if o.SaveMemory {
		kv /= 2
	}
	t := tiers.Model{Size: uint64(m.Size), ExpertShare: m.Info.ExpertShare, ExpertLayers: m.Info.ExpertLayers}
	if w := m.Weights; w.Total > w.Table {
		t.Table, t.ExpertShare, t.ExpertLayers = w.Table, float64(w.Experts)/float64(w.Total-w.Table), w.ExpertLayers
		if m.Info.Layers > 0 && w.KVLayers < m.Info.Layers {
			kv = kv / uint64(m.Info.Layers) * uint64(w.KVLayers)
		}
	}
	t.KV = kv
	if p := m.MMProjPath(); p != "" {
		if fi, err := os.Stat(p); err == nil {
			t.Extra = uint64(fi.Size()) + 300<<20
		}
	}
	return tiers.Plan(t, o.Machine)
}

// Status is reported to the UI.
type Status struct {
	State    State     `json:"state"`
	ModelID  string    `json:"modelId,omitempty"`
	Name     string    `json:"name,omitempty"`
	Since    time.Time `json:"since"`
	Error    string    `json:"error,omitempty"`
	Attempt  int       `json:"attempt,omitempty"`
	Profile  string    `json:"profile,omitempty"`
	LastLine string    `json:"lastLine,omitempty"`
	Args     []string  `json:"args,omitempty"`
	Active   int32     `json:"active"`
	LastUse  time.Time `json:"lastUse"`
	Engine   string    `json:"engine,omitempty"` // engine version in use
	// NoGPU: the graphics driver failed and the model runs on the processor.
	NoGPU bool `json:"noGpu,omitempty"`
	// Tuning: the thread count is being measured, once per computer.
	Tuning bool `json:"tuning,omitempty"`
}

// Runner owns the server process.
type Runner struct {
	eng  *engine.Engine
	opts func() Options

	mu      sync.Mutex
	cmd     *exec.Cmd
	exited  chan struct{}
	model   library.Model
	port    int
	state   State
	err     string
	since   time.Time
	attempt int
	profile string
	tuning  bool
	engine  string // version that runs or loads the model
	args    []string
	ready   chan struct{} // closed when the current load finishes (ok or not)
	gen     int

	switchMu sync.Mutex
	held     map[string]int     // requests waiting for a model, by model ID
	drop     context.CancelFunc // gives up the last Switch
	gpu      GPUUse             // lowered when the graphics driver fails
	active   atomic.Int32
	lastUse  atomic.Int64
	logs     ring
}

// New creates a runner.
func New(eng *engine.Engine, opts func() Options) *Runner {
	r := &Runner{eng: eng, opts: opts, state: Stopped, since: time.Now()}
	r.lastUse.Store(time.Now().UnixNano())
	return r
}

// Hold says a request is about to use the model, so that a switch does not
// take the model away between loading and the request. The returned function
// ends it.
func (r *Runner) Hold(id string) func() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.held == nil {
		r.held = map[string]int{}
	}
	r.held[id]++
	return sync.OnceFunc(func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		if r.held[id]--; r.held[id] == 0 {
			delete(r.held, id)
		}
	})
}

// Switch loads the model the user picked. The newest pick wins: earlier ones
// that still wait are given up, and a load nobody waits for is cut short
// instead of being finished first.
func (r *Runner) Switch(m library.Model) error {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r.mu.Lock()
	if r.drop != nil {
		r.drop()
	}
	r.drop = cancel
	cut := r.state == Loading && r.model.ID != m.ID && r.held[r.model.ID] == 0
	r.mu.Unlock()
	if cut {
		r.Stop()
	}
	err := r.Ensure(ctx, m)
	if ctx.Err() != nil {
		return ErrReplaced
	}
	return err
}

// ErrReplaced is returned by Switch when the user picked something else.
var ErrReplaced = errors.New("another model was picked")

// Halt stops the model and forgets a pick that has not started loading.
func (r *Runner) Halt() {
	r.mu.Lock()
	if r.drop != nil {
		r.drop()
	}
	r.mu.Unlock()
	r.Stop()
}

// Busy reports whether loading m now would disturb something: another model
// that is loading, answering or about to answer.
func (r *Runner) Busy(id string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.model.ID == id {
		return false
	}
	return r.state == Loading || r.state == Ready && (r.active.Load() > 0 || r.held[r.model.ID] > 0)
}

// wanted reports whether requests use the loaded model or are about to.
func (r *Runner) wanted() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.active.Load() > 0 || r.state == Ready && r.held[r.model.ID] > 0
}

// Status returns the current state.
func (r *Runner) Status() Status {
	r.mu.Lock()
	defer r.mu.Unlock()
	s := Status{State: r.state, Since: r.since, Error: r.err, Attempt: r.attempt, Profile: r.profile,
		Active: r.active.Load(), LastUse: time.Unix(0, r.lastUse.Load())}
	if r.state != Stopped {
		s.ModelID, s.Name, s.Args, s.Engine = r.model.ID, r.model.Name, r.args, r.engine
		s.LastLine = r.logs.last()
		s.Tuning = r.state == Loading && r.tuning
		s.NoGPU = r.state == Ready && r.gpu >= GPUNone
	}
	return s
}

// Target is the base URL of the running server.
func (r *Runner) Target() (*url.URL, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.state != Ready {
		return nil, false
	}
	return &url.URL{Scheme: "http", Host: "127.0.0.1:" + strconv.Itoa(r.port)}, true
}

// Current returns the loaded (or loading) model.
func (r *Runner) Current() (library.Model, State) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.model, r.state
}

// Acquire marks a request in flight; Release ends it.
func (r *Runner) Acquire() { r.active.Add(1); r.touch() }

// Release ends a request.
func (r *Runner) Release() { r.active.Add(-1); r.touch() }

func (r *Runner) touch() { r.lastUse.Store(time.Now().UnixNano()) }

// SetLogFile keeps a copy of the engine output in a file, which helps when
// something only fails on one computer.
func (r *Runner) SetLogFile(path string) {
	r.logs.mu.Lock()
	r.logs.path = path
	r.logs.mu.Unlock()
}

// Logs returns the last n lines of server output.
func (r *Runner) Logs(n int) []string { return r.logs.tail(n) }

// Ensure makes m the running model and waits until it can answer.
//
// ctx only limits how long this caller waits. The load itself runs on its
// own, so a client that gives up does not fail the load for everyone else
// waiting for the same model (and a slow load can finish for the next try).
func (r *Runner) Ensure(ctx context.Context, m library.Model) error {
	for {
		if done, err := r.waitIfSame(ctx, m); done {
			return err
		}
		r.switchMu.Lock()
		if r.isLoaded(m) {
			r.switchMu.Unlock()
			continue
		}
		// Let requests for the previous model finish before switching.
		deadline := time.Now().Add(2 * time.Minute)
		for r.wanted() && time.Now().Before(deadline) && ctx.Err() == nil {
			time.Sleep(50 * time.Millisecond)
		}
		if err := ctx.Err(); err != nil {
			r.switchMu.Unlock()
			return err
		}
		r.Stop()
		gen, ready := r.begin(m)
		go func() {
			defer r.switchMu.Unlock()
			r.load(m, gen, ready)
		}()
		return r.wait(ctx, m, gen, ready)
	}
}

// waitIfSame returns done=true when m is ready (or finished loading with an error).
func (r *Runner) waitIfSame(ctx context.Context, m library.Model) (bool, error) {
	for {
		r.mu.Lock()
		same := r.model.ID == m.ID
		state, ch := r.state, r.ready
		r.mu.Unlock()
		switch {
		case same && state == Ready:
			r.touch()
			return true, nil
		case same && state == Loading:
			select {
			case <-ch:
				r.mu.Lock()
				same, state, msg := r.model.ID == m.ID, r.state, r.err
				r.mu.Unlock()
				if same && state == Failed {
					return true, errors.New(msg)
				}
				continue
			case <-ctx.Done():
				return true, ctx.Err()
			}
		}
		return false, nil
	}
}

// wait blocks until the load started as gen finishes or ctx ends.
func (r *Runner) wait(ctx context.Context, m library.Model, gen int, ready chan struct{}) error {
	select {
	case <-ready:
	case <-ctx.Done():
		return ctx.Err()
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	switch {
	case r.gen != gen || r.model.ID != m.ID:
		return errors.New("the model was stopped while loading")
	case r.state == Ready:
		r.touch()
		return nil
	case r.state == Failed:
		return errors.New(r.err)
	}
	return errors.New("the model was stopped while loading")
}

func (r *Runner) isLoaded(m library.Model) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.model.ID == m.ID && (r.state == Ready || r.state == Loading)
}

// begin marks m as loading and returns the load's generation and the
// channel that is closed when it finishes.
func (r *Runner) begin(m library.Model) (int, chan struct{}) {
	r.mu.Lock()
	r.gen++
	gen := r.gen
	r.model, r.state, r.err, r.since = m, Loading, "", time.Now()
	r.attempt, r.profile = 0, ""
	r.ready = make(chan struct{})
	ready := r.ready
	r.mu.Unlock()
	r.logs.reset()
	r.logs.add(fmt.Sprintf("[ivme] %s starting %s", time.Now().Format("2006-01-02 15:04:05"), m.ID))
	return gen, ready
}

func (r *Runner) current(gen int) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.gen == gen
}

// load tries the start plans for m one after another.
func (r *Runner) load(m library.Model, gen int, ready chan struct{}) {
	finish := func(st State, msg string) {
		r.mu.Lock()
		if r.gen == gen {
			r.state, r.err = st, msg
			r.since = time.Now()
			close(ready)
		}
		r.mu.Unlock()
	}
	engines := r.eng.For(m.ID)
	if len(engines) == 0 {
		finish(Failed, "the inference engine is not installed yet")
		return
	}
	if missing := m.Missing(); len(missing) > 0 {
		finish(Failed, fmt.Sprintf("model file not found: %s (is the drive connected?)", missing[0]))
		return
	}

	// The newest engine is not always the one that runs a model.
	var firstErr error
	for i, in := range engines {
		if i > 0 {
			r.logs.add(fmt.Sprintf("[ivme] trying the other engine: %s (%s)", in.Tag, in.Backend))
		}
		err := r.try(m, gen, in)
		if err == nil {
			r.logs.add(fmt.Sprintf("[ivme] %s is ready", m.ID))
			r.eng.Remember(m.ID, in)
			finish(Ready, "")
			r.touch()
			return
		}
		if errors.Is(err, errStopped) {
			return
		}
		if firstErr == nil {
			firstErr = err
		}
		if !engine.Unfit(err.Error()) {
			break
		}
	}
	finish(Failed, firstErr.Error())
}

// try starts m with one engine, plan after plan.
func (r *Runner) try(m library.Model, gen int, in engine.Installed) error {
	exe := r.eng.Exe(in)
	opts := r.opts()
	lastErr := errors.New("could not start the model")
	r.mu.Lock()
	r.engine = in.Tag
	use := r.gpu // what the driver could do last time
	r.mu.Unlock()
	plans := Plans(m, opts)
	if use > GPUFull {
		plans = driverPlans(m, opts)
	}
	plans = append(plans, textPlan(m, opts)...)
	for i := 0; len(plans) > 0; i++ {
		p := plans[0]
		plans = plans[1:]
		if p.GPU < use {
			continue
		}
		if !r.current(gen) {
			return errStopped // or replaced while loading
		}
		r.mu.Lock()
		r.attempt, r.profile = i+1, p.Name
		r.mu.Unlock()
		r.logs.add(fmt.Sprintf("[ivme] attempt %d (%s): %s", i+1, p.Name, strings.Join(p.Args, " ")))
		wait := loadTimeout(m.Size)
		if p.GPU == GPUBasic {
			wait = min(wait, basicTimeout)
		}
		began := time.Now()
		run := p
		if t, ok := r.loadTuned(opts.Cores); ok && t.Threads > 0 && m.Settings.Threads == 0 && onProcessor(m, opts) {
			run.Args = append(append([]string{}, p.Args...), "-t", strconv.Itoa(t.Threads))
		}
		err := r.launch(gen, exe, in.Prefix, filepath.Dir(exe), run, wait)
		if err == nil {
			err = r.tune(m, gen, exe, in.Prefix, p, time.Since(began), opts)
		}
		if err == nil || errors.Is(err, errStopped) {
			return err
		}
		lastErr = err
		r.logs.add(fmt.Sprintf("[ivme] start %d (%s) failed: %v", i+1, p.Name, err))
		if p.GPU == GPUBasic || p.GPU == GPUFull && engine.DriverFailed(err.Error()) {
			if use == GPUFull {
				plans = append(driverPlans(m, opts), textPlan(m, opts)...)
			}
			use = p.GPU + 1
			r.mu.Lock()
			r.gpu = use
			r.mu.Unlock()
			r.logs.add("[ivme] the graphics driver failed, using less of the graphics card")
		}
		if strings.Contains(err.Error(), "unknown model architecture") {
			break // no other setting changes that
		}
	}
	return lastErr
}

// basicTimeout is short: this start is only tried with a driver that already
// failed once, and such a driver can also hang.
var basicTimeout = 40 * time.Second

var errStopped = errors.New("stopped")

// exitCode describes how the engine ended, for crashes that print nothing.
// Windows crash codes read best in hex (0xC0000005 is an access violation).
func exitCode(cmd *exec.Cmd) string {
	if cmd.ProcessState == nil {
		return ""
	}
	c := cmd.ProcessState.ExitCode()
	switch {
	case c == -1:
		return " (killed)"
	case c > 255:
		return fmt.Sprintf(" (exit code 0x%X)", uint32(c))
	}
	return fmt.Sprintf(" (exit code %d)", c)
}

// loadTimeout is how long one start attempt may take before it counts as
// stuck (a graphics driver that hangs) and the next, safer plan is tried.
// Reading the model is the slow part: allow for a slow USB disk.
func loadTimeout(size int64) time.Duration {
	d := 4*time.Minute + time.Duration(size/(4<<20))*time.Second
	return min(d, 20*time.Minute)
}

// launch starts one attempt and waits for /health.
func (r *Runner) launch(gen int, exe string, prefix []string, dir string, plan Plan, wait time.Duration) error {
	port, err := freePort()
	if err != nil {
		return err
	}
	args := append(append([]string{}, prefix...), plan.Args...)
	args = append(args, "--host", "127.0.0.1", "--port", strconv.Itoa(port))
	cmd := exec.Command(exe, args...)
	cmd.Dir = dir
	cmd.Env = append(engine.LibraryEnv(dir), plan.Env...)
	platform.PrepareChild(cmd)
	pr, pw := io.Pipe()
	cmd.Stdout, cmd.Stderr = pw, pw
	if err := cmd.Start(); err != nil {
		pw.Close()
		return err
	}
	platform.TieToParent(cmd.Process)
	exited := make(chan struct{})
	go func() {
		sc := bufio.NewScanner(pr)
		sc.Buffer(make([]byte, 64*1024), 1024*1024)
		for sc.Scan() {
			r.logs.add(sc.Text())
		}
		io.Copy(io.Discard, pr)
	}()
	go func() {
		cmd.Wait()
		pw.Close()
		close(exited)
	}()

	r.mu.Lock()
	if r.gen != gen {
		// Stop ran between the checks above and now: it could not see this
		// process, so end it here instead of leaving it running unnoticed.
		r.mu.Unlock()
		cmd.Process.Kill()
		<-exited
		return errStopped
	}
	r.cmd, r.exited, r.port, r.args = cmd, exited, port, args
	r.mu.Unlock()

	client := &http.Client{Timeout: 3 * time.Second}
	health := "http://127.0.0.1:" + strconv.Itoa(port) + "/health"
	timeout := time.NewTimer(wait)
	defer timeout.Stop()
	tick := time.NewTicker(60 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-exited:
			r.mu.Lock()
			stopped := r.cmd != cmd
			r.mu.Unlock()
			if stopped {
				return errStopped
			}
			return fmt.Errorf("the engine exited while loading%s: %s", exitCode(cmd), r.logs.reason())
		case <-timeout.C:
			r.kill()
			return fmt.Errorf("the engine did not finish loading in %v", wait.Round(time.Second))
		case <-tick.C:
			resp, err := client.Get(health)
			if err != nil {
				continue
			}
			resp.Body.Close()
			if resp.StatusCode == 200 {
				r.mu.Lock()
				stopped := r.cmd != cmd
				r.mu.Unlock()
				if stopped {
					return errStopped
				}
				return nil
			}
		}
	}
}

// Stop shuts the server down.
func (r *Runner) Stop() {
	r.mu.Lock()
	if r.state == Loading && r.ready != nil {
		r.gen++ // the pending start will see it was superseded
		select {
		case <-r.ready:
		default:
			close(r.ready)
		}
	}
	r.state, r.err, r.since = Stopped, "", time.Now()
	r.mu.Unlock()
	r.kill()
}

func (r *Runner) kill() {
	r.mu.Lock()
	cmd, exited := r.cmd, r.exited
	r.cmd, r.exited = nil, nil
	r.mu.Unlock()
	if cmd == nil || cmd.Process == nil {
		return
	}
	if runtime.GOOS != "windows" {
		cmd.Process.Signal(os.Interrupt)
		select {
		case <-exited:
			return
		case <-time.After(4 * time.Second):
		}
	}
	cmd.Process.Kill()
	if exited != nil {
		select {
		case <-exited:
		case <-time.After(5 * time.Second):
		}
	}
}

// IdleLoop unloads the model after the configured idle time.
func (r *Runner) IdleLoop(ctx context.Context, idle func() time.Duration) {
	t := time.NewTicker(20 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			d := idle()
			if d <= 0 {
				continue
			}
			st := r.Status()
			if st.State == Ready && st.Active == 0 && time.Since(st.LastUse) > d {
				r.logs.add("[ivme] unloading after " + d.String() + " without use")
				r.Stop()
			}
		}
	}
}

// Plan is one way to start the engine; later plans trade speed for safety.
type Plan struct {
	Name string
	Args []string
	Env  []string
	// GPU is what the plan asks of the graphics driver.
	GPU GPUUse
}

// GPUUse orders the plans by how little they need from the graphics driver.
type GPUUse int

const (
	GPUFull  GPUUse = iota
	GPUBasic        // without the driver's newer features
	GPUNone         // the engine does not see the card
	GPULast         // last try, for any failure
)

// driverPlans are tried when the graphics driver itself failed: the usual
// settings with less of the card.
func driverPlans(m library.Model, o Options) []Plan {
	plans := Plans(m, o)
	std, last := plans[len(plans)-3], plans[len(plans)-1]
	cpu := append(append([]string{}, std.Args...), "-ngl", "0")
	return []Plan{
		{Name: "basic", Args: std.Args, Env: engine.BasicGPU, GPU: GPUBasic},
		{Name: "nogpu", Args: cpu, Env: engine.NoGPU, GPU: GPUNone},
		last,
	}
}

// textPlan starts a model that can see pictures without its picture part and
// with little memory, for when nothing else worked.
func textPlan(m library.Model, o Options) []Plan {
	if m.MMProj == "" {
		return nil
	}
	m.MMProj = ""
	p := Plans(m, o)
	last := p[len(p)-1]
	last.Name, last.Args = "text", append(last.Args, "-c", "2048")
	return []Plan{last}
}

var fileExists = func(p string) bool { _, err := os.Stat(p); return err == nil }

// ResetGPU tries the graphics card in full again, after the engine or the
// settings changed.
func (r *Runner) ResetGPU() {
	r.mu.Lock()
	r.gpu = GPUFull
	r.mu.Unlock()
}

// Plans lists the start attempts for a model, from fastest to safest.
func Plans(m library.Model, o Options) []Plan {
	base := []string{"-m", m.Main(), "--alias", m.ID, "--no-webui"}
	if p := m.MMProjPath(); p != "" && fileExists(p) {
		base = append(base, "--mmproj", p)
	}
	ctxSize := o.ContextSize
	if ctxSize > 0 || m.Settings.Context > 0 || tight(m, o) {
		ctxSize = Context(m, o)
	}
	lean := leanArgs(m, o)
	if m.Settings.Threads > 0 {
		base = append(base, "-t", strconv.Itoa(m.Settings.Threads))
	}
	manual := []string{}
	if v := strings.TrimSpace(m.Settings.GPULayers); v != "" && v != "auto" {
		manual = append(manual, "-ngl", v)
	}
	if m.Settings.CPUMoE > 0 {
		manual = append(manual, "--n-cpu-moe", strconv.Itoa(m.Settings.CPUMoE))
	}
	extra := strings.Fields(m.Settings.Extra)
	rec := m.Args // recommended for this model, kept in every plan
	withCtx := func(args []string, n int) []string {
		if n > 0 {
			return append(args, "-c", strconv.Itoa(n))
		}
		return args
	}
	join := func(parts ...[]string) []string {
		var out []string
		for _, p := range parts {
			out = append(out, p...)
		}
		return out
	}
	var plans []Plan
	// Mixture of experts that does not fit the graphics card: shared layers,
	// cache and as many experts as fit go on the card, the other experts
	// stay memory-mapped in RAM and on the SSD. This is the fastest layout
	// llama.cpp has for these models, so it is tried first.
	if len(manual) == 0 {
		if sp := Tiers(m, o); sp.CPUMoE > 0 {
			tier := []string{"-ngl", "999", "--n-cpu-moe", strconv.Itoa(sp.CPUMoE), "-fa", "on", "-b", "2048", "-ub", "1024"}
			var kv []string
			if lean != nil {
				kv = lean
			} else if o.SaveMemory {
				kv = []string{"-ctk", "q8_0", "-ctv", "q8_0"}
			}
			plans = append(plans, Plan{Name: "tiered", Args: withCtx(join(base, tier, kv, rec, m.Spec, extra), Context(m, o))})
		}
	}
	if o.SaveMemory || len(m.Spec) > 0 || lean != nil {
		var kv []string
		if lean != nil {
			kv = lean
		} else if o.SaveMemory {
			kv = []string{"-ctk", "q8_0", "-ctv", "q8_0"}
		}
		plans = append(plans, Plan{Name: "fast", Args: withCtx(join(base, manual, kv, rec, m.Spec, extra), ctxSize)})
	}
	plans = append(plans, Plan{Name: "standard", Args: withCtx(join(base, manual, rec, extra), ctxSize)})
	small := 4096
	if ctxSize > 0 && ctxSize < small {
		small = ctxSize
	}
	plans = append(plans, Plan{Name: "safe", Args: withCtx(join(base, rec, []string{"-fa", "off"}), small)})
	plans = append(plans, Plan{Name: "cpu", Args: withCtx(join(base, rec, []string{"-ngl", "0", "-fa", "off"}), small), Env: engine.NoGPU, GPU: GPULast})
	return plans
}

func freePort() (int, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port, nil
}

// BenchResult is a measured speed.
type BenchResult struct {
	Generate float64 `json:"generate"`
	Prompt   float64 `json:"prompt"`
	Tokens   int     `json:"tokens"`
}

// Bench asks the running server for a short answer and reads its timings.
func (r *Runner) Bench(ctx context.Context) (BenchResult, error) {
	if _, ok := r.Target(); !ok {
		return BenchResult{}, errors.New("no model is running")
	}
	r.Acquire()
	defer r.Release()
	return r.ask(ctx, 192)
}

// ask has the running engine write a short answer and reads its timings.
func (r *Runner) ask(ctx context.Context, tokens int) (BenchResult, error) {
	r.mu.Lock()
	target := "http://127.0.0.1:" + strconv.Itoa(r.port)
	r.mu.Unlock()
	body, _ := json.Marshal(map[string]any{
		"messages":     []map[string]string{{"role": "user", "content": "Write a short paragraph about the history of the bicycle."}},
		"max_tokens":   tokens,
		"temperature":  0,
		"stream":       false,
		"cache_prompt": false,
	})
	req, _ := http.NewRequestWithContext(ctx, "POST", target+"/v1/chat/completions", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	start := time.Now()
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return BenchResult{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		return BenchResult{}, fmt.Errorf("engine: %s %s", resp.Status, strings.TrimSpace(string(b)))
	}
	var out struct {
		Usage struct {
			CompletionTokens int `json:"completion_tokens"`
		} `json:"usage"`
		Timings struct {
			PromptPerSecond    float64 `json:"prompt_per_second"`
			PredictedPerSecond float64 `json:"predicted_per_second"`
			PredictedN         int     `json:"predicted_n"`
		} `json:"timings"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return BenchResult{}, err
	}
	res := BenchResult{Generate: out.Timings.PredictedPerSecond, Prompt: out.Timings.PromptPerSecond, Tokens: out.Timings.PredictedN}
	if res.Tokens == 0 {
		res.Tokens = out.Usage.CompletionTokens
	}
	if res.Generate == 0 && res.Tokens > 0 {
		res.Generate = float64(res.Tokens) / time.Since(start).Seconds()
	}
	return res, nil
}

// ring keeps the last lines of output.
type ring struct {
	mu    sync.Mutex
	lines []string
	path  string // optional copy on disk
}

func (b *ring) add(s string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.path != "" {
		// Opened per line so the file is never held open (Windows locks open files).
		if f, err := os.OpenFile(b.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644); err == nil {
			f.WriteString(s + "\n")
			f.Close()
		}
	}
	b.lines = append(b.lines, s)
	if len(b.lines) > 600 {
		b.lines = append([]string(nil), b.lines[len(b.lines)-500:]...)
	}
}

func (b *ring) reset() {
	b.mu.Lock()
	b.lines = nil
	if b.path != "" {
		os.MkdirAll(filepath.Dir(b.path), 0o755)
		if fi, err := os.Stat(b.path); err == nil && fi.Size() > 5<<20 {
			os.Truncate(b.path, 0)
		}
	}
	b.mu.Unlock()
}

func (b *ring) tail(n int) []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	if n <= 0 || n > len(b.lines) {
		n = len(b.lines)
	}
	return append([]string(nil), b.lines[len(b.lines)-n:]...)
}

func (b *ring) last() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	for i := len(b.lines) - 1; i >= 0; i-- {
		if s := strings.TrimSpace(b.lines[i]); s != "" {
			if len(s) > 200 {
				s = s[:200]
			}
			return s
		}
	}
	return ""
}

// reason picks the most useful error line from the output.
func (b *ring) reason() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	keys := []string{"unknown model architecture", "out of memory", "unable to allocate", "failed to allocate", "error loading model:", "error", "invalid argument", "unknown argument", "not supported", "failed"}
	for _, k := range keys {
		for i := len(b.lines) - 1; i >= 0 && i >= len(b.lines)-80; i-- {
			if strings.HasPrefix(b.lines[i], "[ivme]") {
				break // what follows are older attempts
			}
			if strings.Contains(strings.ToLower(b.lines[i]), k) {
				return strings.TrimSpace(b.lines[i])
			}
		}
	}
	for i := len(b.lines) - 1; i >= 0; i-- {
		if s := strings.TrimSpace(b.lines[i]); s != "" {
			return s
		}
	}
	return "no output"
}
