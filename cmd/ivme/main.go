// Command ivme runs local language models on any computer.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"ivme/internal/config"
	"ivme/internal/download"
	"ivme/internal/platform"
	"ivme/internal/server"
	"ivme/web"
)

var version = "dev" // set by the release build (-X main.version=...)

const usage = `Ivme %s - local AI that runs on any PC

Usage:
  ivme                 open the app (default)
  ivme serve           run the API without a window
  ivme pull <model>    download a model, e.g. "gemma-4-e4b" or "unsloth/Qwen4-35B-A3B-GGUF:UD-IQ2_XXS"
  ivme list            show installed models
  ivme profile         show what Ivme detected about this computer
  ivme version         print the version

Flags:
  --data DIR           where models and settings are stored (default: ivme-data next to the program)
  --port N             port for the app and the API (default 11500)
  --no-window          do not open the app window
`

func main() {
	cmd := ""
	args := os.Args[1:]
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		cmd, args = args[0], args[1:]
	}
	if cmd != "" || hasHelp(args) {
		console = platform.AttachConsole()
	}
	fs := flag.NewFlagSet("ivme", flag.ContinueOnError)
	fs.Usage = func() { fmt.Fprintf(os.Stderr, usage, version) }
	dataFlag := fs.String("data", "", "")
	portFlag := fs.Int("port", 0, "")
	noWindow := fs.Bool("no-window", false, "")
	after := fs.Bool("after", false, "") // started by an Ivme that is about to end
	if err := fs.Parse(args); err != nil {
		os.Exit(2)
	}

	switch cmd {
	case "version":
		fmt.Println("ivme", version)
		return
	case "help":
		fs.Usage()
		return
	case "", "serve", "pull", "list", "profile":
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n\n", cmd)
		fs.Usage()
		os.Exit(2)
	}

	if *after {
		time.Sleep(time.Second)
		server.RemoveOld()
	}
	dataDir, portable, err := config.DataDir(*dataFlag)
	if err != nil {
		fatal(err)
	}
	cfg, err := config.Open(dataDir)
	if err != nil {
		fatal(err)
	}
	if *portFlag > 0 {
		cfg.SetSessionPort(*portFlag)
	}
	logger := openLog(dataDir, cmd != "")
	app, err := server.New(version, dataDir, portable, cfg, web.Files(), logger)
	if err != nil {
		fatal(err)
	}

	switch cmd {
	case "profile":
		p := app.Profile(true)
		b, _ := json.MarshalIndent(p, "", "  ")
		fmt.Println(string(b))
		return
	case "list":
		list(app)
		return
	case "pull":
		if fs.NArg() != 1 {
			fatal(errors.New("usage: ivme pull <model>"))
		}
		pull(app, fs.Arg(0))
		return
	}
	if *after { // the window of the old one connects again by itself
		for i := 0; i < 60 && running(fmt.Sprintf("http://127.0.0.1:%d/", cfg.Get().Port)); i++ {
			time.Sleep(250 * time.Millisecond)
		}
		server.RemoveOld()
	}
	run(app, cmd == "serve", *noWindow || cmd == "serve" || *after)
	if next := app.Next(); next != "" {
		rest := []string{"--after"}
		if cmd == "serve" {
			rest = []string{"serve", "--after"}
		}
		if *portFlag > 0 {
			rest = append(rest, "--port", strconv.Itoa(*portFlag))
		}
		if *dataFlag != "" && !app.Moved() {
			rest = append(rest, "--data", *dataFlag)
		}
		if err := platform.Launch(next, rest...); err != nil {
			fatal(err)
		}
	}
}

func hasHelp(args []string) bool {
	for _, a := range args {
		if a == "-h" || a == "--help" || a == "-help" {
			return true
		}
	}
	return false
}

func run(app *server.App, headless, noWindow bool) {
	app.Headless = headless
	if u := os.Getenv("IVME_GITHUB_API"); u != "" {
		app.GitHubAPI = u // a mirror of the llama.cpp releases API
	}
	app.Home = os.Getenv("IVME_RELEASES") // a mirror of the releases of Ivme
	port := app.Cfg.Get().Port
	local := "http://127.0.0.1:" + strconv.Itoa(port) + "/"

	// A second launch just brings up the window of the running instance.
	if running(local) {
		if headless {
			fatal(fmt.Errorf("Ivme is already running on port %d", port))
		}
		if err := platform.OpenApp(local); err != nil {
			fmt.Println("Ivme is running at", local)
		}
		return
	}

	ln, err := net.Listen("tcp", app.Addr())
	if err != nil && !headless {
		// Another program took the port. The window does not care which
		// port it uses, so take the next free one for this session.
		for p := port + 1; p <= port+20 && err != nil; p++ {
			if running("http://127.0.0.1:" + strconv.Itoa(p) + "/") {
				continue
			}
			app.Cfg.SetSessionPort(p)
			if ln, err = net.Listen("tcp", app.Addr()); err == nil {
				app.Log.Printf("port %d is in use; using %d for now", port, p)
				local = app.LocalURL()
			}
		}
	}
	if err != nil {
		fatal(fmt.Errorf("port %d is in use by another program; choose another one with --port: %w", port, err))
	}
	srv := &http.Server{Handler: app.Handler(), ReadHeaderTimeout: 15 * time.Second}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	app.Background(ctx)

	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			app.Log.Printf("server: %v", err)
			app.Quit()
		}
	}()
	app.Log.Printf("Ivme %s listening on %s (data: %s)", version, app.Addr(), app.DataDir)
	if !noWindow {
		if err := platform.OpenApp(local); err != nil {
			fmt.Println("Open", local, "in your browser")
		}
	} else {
		fmt.Println("Ivme is running at", local)
		fmt.Println("OpenAI compatible API:", local+"v1")
	}

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	select {
	case <-sig:
	case <-app.Done():
	}
	app.Log.Print("shutting down")
	app.Run.Stop()
	sctx, scancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer scancel()
	srv.Shutdown(sctx)
}

func running(base string) bool {
	c := &http.Client{Timeout: 800 * time.Millisecond}
	resp, err := c.Get(base + "ivme/ping")
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	var v struct{ App string }
	return json.NewDecoder(resp.Body).Decode(&v) == nil && v.App == "ivme"
}

func list(app *server.App) {
	models := app.Lib.List()
	if len(models) == 0 {
		fmt.Println("No models installed. Try: ivme pull gemma-4-e4b")
		return
	}
	tw := tabwriter.NewWriter(os.Stdout, 0, 0, 3, ' ', 0)
	fmt.Fprintln(tw, "ID\tSIZE\tSOURCE\tSPEED")
	for _, m := range models {
		speed := "-"
		if m.Bench != nil {
			speed = fmt.Sprintf("%.1f tok/s", m.Bench.Generate)
		}
		fmt.Fprintf(tw, "%s\t%.1f GB\t%s\t%s\n", m.ID, float64(m.Size)/1e9, m.Source, speed)
	}
	tw.Flush()
}

func pull(app *server.App, name string) {
	ctx := context.Background()
	req := server.PullRequest{Repo: name}
	if !strings.Contains(name, "/") {
		id, quant, _ := strings.Cut(name, ":")
		req = server.PullRequest{CatalogID: id, Quant: quant}
	}
	jobID, modelID, err := app.Pull(ctx, req)
	if err != nil {
		fatal(err)
	}
	fmt.Println("Downloading", modelID)
	// The engine may have been queued first; wait for everything.
	for {
		busy := false
		for _, s := range app.DL.List() {
			if s.State == download.Running {
				pct := 0.0
				if s.Total > 0 {
					pct = float64(s.Done) * 100 / float64(s.Total)
				}
				fmt.Printf("\r  %-48s %5.1f%%  %6.1f MB/s   ", trim(s.Title, 48), pct, s.Speed/1e6)
			}
			if s.State == download.Running || s.State == download.Queued {
				busy = true
			}
		}
		if !busy {
			break
		}
		time.Sleep(500 * time.Millisecond)
	}
	fmt.Println()
	s, _ := app.DL.Get(jobID)
	if s.State != download.Done {
		fatal(fmt.Errorf("download %s: %s", s.State, s.Error))
	}
	fmt.Println("Installed", modelID)
}

func trim(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n-1] + "…"
}

func openLog(dataDir string, console bool) *log.Logger {
	dir := filepath.Join(dataDir, "logs")
	os.MkdirAll(dir, 0o755)
	p := filepath.Join(dir, "ivme.log")
	if st, err := os.Stat(p); err == nil && st.Size() > 5<<20 {
		os.Rename(p, p+".old")
	}
	var w io.Writer = io.Discard
	if f, err := os.OpenFile(p, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644); err == nil {
		w = f
	}
	if console {
		w = io.MultiWriter(w, os.Stderr)
	}
	return log.New(w, "", log.LstdFlags)
}

// console is true when the Windows GUI build is attached to a terminal.
var console bool

func fatal(err error) {
	fmt.Fprintln(os.Stderr, "ivme:", err)
	if !console {
		// Double-clicked Ivme.exe has no terminal: without this the error
		// would vanish and the program would just not open.
		platform.ShowError("Ivme", err.Error())
	}
	os.Exit(1)
}
