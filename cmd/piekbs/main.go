//go:build fts5

package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"html"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/pieteams/piekbs/internal/config"
	"github.com/pieteams/piekbs/internal/convert"
	"github.com/pieteams/piekbs/internal/distill"
	"github.com/pieteams/piekbs/internal/kb"
	"github.com/pieteams/piekbs/internal/kbinit"
	"github.com/pieteams/piekbs/internal/larkimport"
	"github.com/pieteams/piekbs/internal/mcp"
	"github.com/pieteams/piekbs/internal/service"
	"github.com/pieteams/piekbs/internal/synthesize"
	"github.com/pieteams/piekbs/internal/tray"
	"github.com/pieteams/piekbs/internal/version"
	"github.com/pieteams/piekbs/internal/watcher"
	"github.com/pieteams/piekbs/internal/webui"
)

func main() {
	// Mirror startup logs to a file so GUI double-click launches (where stderr
	// is invisible) can be diagnosed; terminal launches still see stderr.
	if f, err := os.OpenFile(startupLogPath(), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644); err == nil {
		log.SetOutput(io.MultiWriter(os.Stderr, f))
		log.SetFlags(log.Ldate | log.Ltime | log.Lmicroseconds)
		log.Printf("=== PieKBS starting (pid %d) ===", os.Getpid())
	}
	if err := run(); err != nil {
		log.Printf("fatal: %v", err)
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}

// startupLogPath returns the standard macOS app log location
// (~/Library/Logs/PieKBS.log), falling back to /tmp if home is unavailable.
func startupLogPath() string {
	if home, err := os.UserHomeDir(); err == nil {
		dir := filepath.Join(home, "Library", "Logs")
		if err := os.MkdirAll(dir, 0o755); err == nil {
			return filepath.Join(dir, "PieKBS.log")
		}
	}
	return filepath.Join(os.TempDir(), "piekbs-startup.log")
}

func run() error {
	// For the serve subcommand (including the default when no args given),
	// load PIEKBS_* from shell rc files before flag defaults are evaluated.
	// This makes macOS GUI double-click behave identically to CLI invocation.
	// Must happen before flag.String() so envOr("PIEKBS_KB",...) sees the value.
	if isServeInvocation() {
		loadShellEnv()
	}

	// Global flags — must be parsed before subcommand.
	kbRoot := flag.String("kb", envOr("PIEKBS_KB", defaultKBRoot()), "knowledge-base root directory")
	flag.Parse()

	args := flag.Args()
	sub := "serve"
	if len(args) > 0 {
		sub = args[0]
	}

	switch sub {
	case "serve":
		return runServe(*kbRoot)
	case "status":
		return runStatus(*kbRoot)
	case "search":
		return runSearch(*kbRoot, args[1:])
	case "context":
		return runContext(*kbRoot, args[1:])
	case "index":
		return runIndex(*kbRoot)
	case "lint":
		return runLint(*kbRoot, args[1:])
	case "service":
		return runService(*kbRoot, args[1:])
	case "init":
		return runInit(*kbRoot, args[1:])
	case "synthesize":
		return runSynthesize(*kbRoot, args[1:])
	case "import-lark":
		return runImportLark(*kbRoot, args[1:])
	case "schema":
		if isSchemaUpgrade(args) {
			return runSchemaUpgrade(*kbRoot)
		}
		return fmt.Errorf("usage: piekbs schema upgrade")
	case "stdio":
		return runStdio(*kbRoot)
	default:
		return fmt.Errorf("unknown subcommand: %s", sub)
	}
}

// isSchemaUpgrade reports whether args selects `schema upgrade`.
// args is the full subcommand list from flag.Args(), so args[0] is the
// subcommand name itself ("schema") and the action lives at args[1].
func isSchemaUpgrade(args []string) bool {
	return len(args) > 1 && args[1] == "upgrade"
}

func runImportLark(kbRoot string, args []string) error {
	fs := flag.NewFlagSet("import-lark", flag.ContinueOnError)
	name := fs.String("name", "", "optional stable directory name for the imported document")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return fmt.Errorf("usage: piekbs import-lark [--name slug] <Lark Wiki URL>")
	}

	result, err := larkimport.Import(context.Background(), kbRoot, fs.Arg(0), *name, nil)
	if err != nil {
		return fmt.Errorf("import Lark document: %w", err)
	}
	fmt.Printf("imported document: %s\n", result.DocumentPath)
	for i, path := range result.TablePaths {
		fmt.Printf("saved snapshot:   %s (%d rows)\n", path, result.TableRows[i])
	}
	if result.DatasetPath != "" {
		fmt.Printf("indexed dataset:  %s (%d unique, %d duplicates removed)\n",
			result.DatasetPath, result.UniqueRows, result.DuplicatesRemoved)
	}
	return nil
}

func runSchemaUpgrade(kbRoot string) error {
	updated, oldVersion, err := kbinit.UpgradeSchema(kbRoot)
	if err != nil {
		return fmt.Errorf("upgrade schema: %w", err)
	}

	fmt.Printf("正在升级 schema %d → %s...\n", oldVersion, version.Version)
	for _, f := range updated {
		fmt.Printf("  已更新: schema/%s\n", f)
	}
	fmt.Printf("完成。%d 个文件已更新。\n", len(updated))
	return nil
}

const (
	runningFile        = "index/.running"
	lastShutdownFile   = "index/.last_shutdown"
	catchUpPrefix      = ".catch_up_"
	maxCatchUpAttempts = 5
	heartbeatInterval  = time.Hour
)

// writeTimestamp writes the current Unix timestamp (seconds) to path.
func writeTimestamp(path string) {
	_ = os.WriteFile(path, []byte(fmt.Sprintf("%d", time.Now().Unix())), 0o644)
}

// readTimestamp reads a Unix timestamp from path. Returns zero time on error.
func readTimestamp(path string) time.Time {
	b, err := os.ReadFile(path)
	if err != nil {
		return time.Time{}
	}
	var ts int64
	if _, err := fmt.Sscanf(strings.TrimSpace(string(b)), "%d", &ts); err != nil {
		return time.Time{}
	}
	return time.Unix(ts, 0)
}

// lastKnownTime returns the best timestamp to use for incremental scan:
// prefers .last_shutdown (normal exit), falls back to .running (crash recovery).
func lastKnownTime(kbRoot string) time.Time {
	if t := readTimestamp(filepath.Join(kbRoot, lastShutdownFile)); !t.IsZero() {
		return t
	}
	return readTimestamp(filepath.Join(kbRoot, runningFile))
}

// catchUpCheckpoint is one pending startup scan range.
type catchUpCheckpoint struct {
	path     string
	since    time.Time
	attempts int
	pid      int
}

// catchUpPlan describes the work reserved by beginCatchUp.
type catchUpPlan struct {
	since     time.Time
	marker    string   // checkpoint owned by this attempt
	retire    []string // checkpoints this attempt supersedes
	attempts  int      // failures inherited from superseded checkpoints
	exhausted int      // checkpoints abandoned at the retry limit
}

// readCatchUpCheckpoint parses a checkpoint file. Missing fields read as zero.
func readCatchUpCheckpoint(path string) catchUpCheckpoint {
	cp := catchUpCheckpoint{path: path, pid: checkpointOwnerPID(path)}
	b, err := os.ReadFile(path)
	if err != nil {
		return cp
	}
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	var ts int64
	if _, err := fmt.Sscanf(strings.TrimSpace(lines[0]), "%d", &ts); err == nil {
		cp.since = time.Unix(ts, 0)
	}
	if len(lines) > 1 {
		var attempts int
		if _, err := fmt.Sscanf(strings.TrimSpace(lines[1]), "%d", &attempts); err == nil && attempts > 0 {
			cp.attempts = attempts
		}
	}
	return cp
}

// checkpointOwnerPID extracts the owning process from a checkpoint filename.
// Checkpoints written before ownership was recorded return zero.
func checkpointOwnerPID(path string) int {
	rest := strings.TrimPrefix(filepath.Base(path), catchUpPrefix)
	if i := strings.IndexByte(rest, '_'); i > 0 {
		if pid, err := strconv.Atoi(rest[:i]); err == nil && pid > 0 {
			return pid
		}
	}
	return 0
}

// writeCatchUpCheckpoint persists the scan start and failure count.
func writeCatchUpCheckpoint(path string, since time.Time, attempts int) error {
	return os.WriteFile(path, []byte(fmt.Sprintf("%d\n%d\n", since.Unix(), attempts)), 0o600)
}

// removeCatchUpCheckpoints deletes checkpoint files, ignoring missing ones.
func removeCatchUpCheckpoints(paths ...string) {
	for _, path := range paths {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			log.Printf("catch-up: remove checkpoint: %v", err)
		}
	}
}

// beginCatchUp records the scan range before the startup timestamps change.
// Checkpoints owned by a live process keep their owner but their range is
// still covered here. Checkpoints at the retry limit are abandoned so a
// permanently failing document cannot pin every startup.
func beginCatchUp(kbRoot string) (catchUpPlan, error) {
	plan := catchUpPlan{since: lastKnownTime(kbRoot)}
	dir := filepath.Join(kbRoot, "index")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return catchUpPlan{}, err
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasPrefix(entry.Name(), catchUpPrefix) {
			continue
		}
		cp := readCatchUpCheckpoint(filepath.Join(dir, entry.Name()))
		if cp.pid != 0 && cp.pid != os.Getpid() && processAlive(cp.pid) {
			if cp.since.Before(plan.since) {
				plan.since = cp.since
			}
			continue
		}
		if cp.attempts >= maxCatchUpAttempts {
			plan.exhausted++
			plan.retire = append(plan.retire, cp.path)
			continue
		}
		// An incomplete checkpoint reads as zero and triggers a full scan.
		if cp.since.Before(plan.since) {
			plan.since = cp.since
		}
		if cp.attempts > plan.attempts {
			plan.attempts = cp.attempts
		}
		plan.retire = append(plan.retire, cp.path)
	}

	marker, err := os.CreateTemp(dir, fmt.Sprintf("%s%d_", catchUpPrefix, os.Getpid()))
	if err != nil {
		return catchUpPlan{}, err
	}
	plan.marker = marker.Name()
	_, writeErr := fmt.Fprintf(marker, "%d\n%d\n", plan.since.Unix(), plan.attempts)
	closeErr := marker.Close()
	if writeErr != nil {
		_ = os.Remove(plan.marker)
		return catchUpPlan{}, writeErr
	}
	if closeErr != nil {
		_ = os.Remove(plan.marker)
		return catchUpPlan{}, closeErr
	}
	return plan, nil
}

// shutdown performs the graceful shutdown sequence: close DB, write
// .last_shutdown timestamp, remove .running marker, then exit.
// Called from signal handlers and tray quit action.
func shutdown(kbRoot string) {
	kb.CloseGlobalDB()
	writeTimestamp(filepath.Join(kbRoot, lastShutdownFile))
	_ = os.Remove(filepath.Join(kbRoot, runningFile))
	os.Exit(0)
}

// startHeartbeat launches a goroutine that updates the .running timestamp
// every hour so crash detection can distinguish "running" from "stale".
func startHeartbeat(kbRoot string) {
	go func() {
		t := time.NewTicker(heartbeatInterval)
		defer t.Stop()
		for range t.C {
			writeTimestamp(filepath.Join(kbRoot, runningFile))
		}
	}()
}

// startSignalHandler launches a goroutine that calls shutdown on SIGINT/SIGTERM.
func startSignalHandler(kbRoot string) {
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-sigCh
		shutdown(kbRoot)
	}()
}

// startServices initializes all background services: GlobalDB, catch-up scan,
// file watcher, stale-task recovery, and distill worker pool.
// Returns cancelWorkers — call it before exit to stop the distill pool.
func startServices(kbRoot string, cfg *config.Config) (context.CancelFunc, error) {
	// GlobalDB singleton
	db, err := kb.GlobalDB(kbRoot)
	if err != nil {
		return nil, fmt.Errorf("initialize database: %w", err)
	}

	// Remove staging directories left by conversions interrupted by a crash.
	if n, err := convert.CleanStaleStaging(kbRoot, time.Hour); err != nil {
		log.Printf("convert: clean stale staging: %v", err)
	} else if n > 0 {
		log.Printf("convert: removed %d stale staging dir(s)", n)
	}

	plan, err := beginCatchUp(kbRoot)
	if err != nil {
		return nil, fmt.Errorf("record catch-up checkpoint: %w", err)
	}
	if plan.exhausted > 0 {
		log.Printf("catch-up: abandoned %d exhausted checkpoint(s)", plan.exhausted)
	}
	writeTimestamp(filepath.Join(kbRoot, runningFile))
	_ = os.Remove(filepath.Join(kbRoot, lastShutdownFile))
	startHeartbeat(kbRoot)
	startSignalHandler(kbRoot)

	go func() {
		if err := catchUpFn(kbRoot, plan.since, cfg); err != nil {
			attempts := plan.attempts + 1
			if attempts >= maxCatchUpAttempts {
				removeCatchUpCheckpoints(plan.retire...)
				removeCatchUpCheckpoints(plan.marker)
				log.Printf("catch-up: giving up after %d attempts: %v", attempts, err)
				return
			}
			if writeErr := writeCatchUpCheckpoint(plan.marker, plan.since, attempts); writeErr != nil {
				log.Printf("catch-up: save retry attempt: %v", writeErr)
			}
			removeCatchUpCheckpoints(plan.retire...)
			log.Printf("catch-up: %v (attempt %d/%d)", err, attempts, maxCatchUpAttempts)
			return
		}
		removeCatchUpCheckpoints(plan.retire...)
		removeCatchUpCheckpoints(plan.marker)
	}()

	// File watcher in background.
	go func() {
		if err := watcher.Watch(kbRoot, reindexFn); err != nil {
			log.Printf("watcher: %v", err)
		}
	}()

	// Recover stale processing tasks from previous crash.
	_ = distill.RecoverStale(db)

	// Start distill worker pool.
	workerCtx, cancel := context.WithCancel(context.Background())
	if cfg.Distill.IsConfigured() {
		distillCfg := cfg.Distill.LLMConfig
		n := cfg.Distill.Workers
		if n <= 0 {
			n = 3
		}
		go distill.RunWorkers(workerCtx, distillCfg, kbRoot, n)
		log.Printf("distill: started %d worker(s)", n)
	}

	return cancel, nil
}

// ── serve ──────────────────────────────────────────────────────────────────────

// preflightCheck inspects the runtime environment for common misconfigurations
// (KB path writability, ONNX/sqlite-vec presence, port availability) and logs
// actionable warnings. Non-fatal issues (missing ONNX/sqlite-vec → FTS-only)
// let the app continue; a fatal issue (port already in use) returns an error
// so the caller aborts startup. On GUI launch, all messages are also shown as
// an HTML page in the browser since stderr/log is invisible there.
func preflightCheck(kbRoot string, cfg *config.Config) error {
	var warns []string
	var fatal string

	// 1. PIEKBS_KB / KB path: must be an absolute, writable directory.
	if v, ok := os.LookupEnv("PIEKBS_KB"); ok && strings.HasPrefix(v, "~") {
		warns = append(warns, fmt.Sprintf(
			"PIEKBS_KB=%q contains an unexpanded '~'. Use an absolute path or $HOME.", v))
	}
	if !filepath.IsAbs(kbRoot) {
		warns = append(warns, fmt.Sprintf(
			"KB path %q is relative; resolved against the launch directory, which differs between CLI and GUI. Prefer an absolute path.", kbRoot))
	}
	if probe := filepath.Join(kbRoot, ".piekbs-write-test"); true {
		if err := os.MkdirAll(kbRoot, 0o755); err != nil {
			warns = append(warns, fmt.Sprintf("KB path %q is not writable: %v", kbRoot, err))
		} else if f, err := os.Create(probe); err != nil {
			warns = append(warns, fmt.Sprintf("KB path %q is not writable: %v", kbRoot, err))
		} else {
			f.Close()
			_ = os.Remove(probe)
		}
	}

	// 2. Port availability — probe by dialing; a successful connection means
	// something is already listening. Read-only, does not claim the port.
	// This is fatal: HTTP MCP + Web UI cannot start on a taken port, so the
	// app would be useless. Abort instead of leaving a half-dead menubar.
	probeAddr := fmt.Sprintf("127.0.0.1:%d", cfg.Server.Port)
	if conn, err := net.DialTimeout("tcp", probeAddr, 300*time.Millisecond); err == nil {
		_ = conn.Close()
		fatal = fmt.Sprintf(
			"Port %d is already in use — another PieKBS instance may be running, or set server.port in config.yaml.\n"+
				"      Find the process: lsof -i :%d", cfg.Server.Port, cfg.Server.Port)
	}

	for _, w := range warns {
		log.Printf("preflight: %s", w)
	}
	if fatal != "" {
		log.Printf("preflight FATAL: %s", fatal)
	}

	// GUI launches can't see stderr/log; render messages to an HTML page and
	// open it in the default browser. Skip only in an interactive terminal
	// (TERM set), where the user can already see the log/stderr.
	if isGUI := runtime.GOOS == "darwin" && os.Getenv("TERM") == ""; isGUI {
		all := warns
		if fatal != "" {
			all = append([]string{fatal}, warns...)
		}
		if len(all) > 0 {
			showWarningPage(all)
		}
	}

	if fatal != "" {
		return fmt.Errorf("%s", strings.SplitN(fatal, "\n", 2)[0])
	}
	return nil
}

// showWarningPage writes warns to an HTML file and opens it in the default
// browser. Best-effort: failures are ignored (the log has the full detail).
func showWarningPage(warns []string) {
	var items strings.Builder
	for _, w := range warns {
		items.WriteString("<li>" + html.EscapeString(w) + "</li>\n")
	}
	html := `<!DOCTYPE html>
<html lang="en"><head><meta charset="utf-8">
<title>PieKBS Startup Check</title>
<style>
body{font-family:-apple-system,sans-serif;max-width:680px;margin:60px auto;padding:0 24px;color:#1d1d1f;line-height:1.6}
h1{font-size:22px}
.warn{background:#fff8e1;border-left:4px solid #f5a623;border-radius:6px;padding:16px 20px;margin:20px 0}
ul{padding-left:20px}
li{margin:12px 0;white-space:pre-wrap}
code{background:#f0f0f2;padding:2px 6px;border-radius:4px;font-size:13px}
.foot{color:#86868b;font-size:13px;margin-top:32px}
</style></head><body>
<h1>⚠️ PieKBS Startup Check</h1>
<p>The following issues were detected (port conflict prevents startup; missing ONNX or model files disables vector search, FTS still works):</p>
<div class="warn"><ul>
` + items.String() + `</ul></div>
<p class="foot">Full log: <code>~/Library/Logs/PieKBS.log</code></p>
</body></html>`

	tmp := filepath.Join(os.TempDir(), "piekbs-preflight.html")
	if err := os.WriteFile(tmp, []byte(html), 0o644); err != nil {
		return
	}
	// Run synchronously: the `open` command hands the file to the browser and
	// returns immediately. A goroutine would be killed if the caller exits
	// right after (the fatal path does os.Exit before the goroutine runs).
	_ = exec.Command("open", tmp).Run()
}

// runStdio starts PieKBS in stdio MCP mode for hosted agent environments
// (Hermes, OpenClaw, etc.). It starts the watcher and catch-up scan in
// background goroutines, then serves MCP over stdin/stdout. No HTTP server
// or system tray is started, so multiple instances can coexist without port
// conflicts.
func runStdio(kbRoot string) error {
	if err := ensureKBDirs(kbRoot); err != nil {
		return fmt.Errorf("ensure KB dirs: %w", err)
	}

	cfg, err := config.Load(kbRoot)
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}

	cancelWorkers, err := startServices(kbRoot, cfg)
	if err != nil {
		return err
	}
	defer cancelWorkers()

	log.Printf("PieKBS stdio MCP starting (kb: %s)", kbRoot)
	return mcp.ServeStdio(kbRoot, cfg.Server.APIKey)
}

func runServe(kbRoot string) error {
	if err := ensureKBDirs(kbRoot); err != nil {
		return fmt.Errorf("ensure KB dirs: %w", err)
	}

	cfg, err := config.Load(kbRoot)
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}

	// Pre-flight environment check: logs warnings (and on GUI launch opens an
	// HTML report). A fatal issue (e.g. port in use) aborts startup.
	if err := preflightCheck(kbRoot, cfg); err != nil {
		return err
	}

	cancelWorkers, err := startServices(kbRoot, cfg)
	if err != nil {
		return err
	}
	defer cancelWorkers()

	// Combine MCP and Web UI on the same mux.
	mux := http.NewServeMux()
	mcp.RegisterRoutes(mux, kbRoot, cfg.Server.APIKey)

	embeddedVer, err := kbinit.ReadSchemaVersion()
	if err != nil {
		log.Printf("warning: read embedded schema version: %v", err)
	}
	webSrv := webui.NewServer(kbRoot, embeddedVer)
	mux.Handle("/", webSrv.Handler())

	addr := fmt.Sprintf("%s:%d", cfg.Server.Host, cfg.Server.Port)

	// HTTP server in background goroutine.
	go func() {
		log.Printf("PieKBS listening on %s (kb: %s)", addr, kbRoot)
		if err := http.ListenAndServe(addr, mux); err != nil {
			log.Printf("http: %v", err)
		}
	}()

	// System tray on main goroutine (required by macOS).
	// Fall back to headless mode when no display is available (e.g. Linux server).
	if hasDisplay() {
		actionCh := make(chan tray.Action, 1)
		go func() {
			for action := range actionCh {
				if action == tray.ActionQuit {
					shutdown(kbRoot)
				}
			}
		}()
		tray.Run(kbRoot, cfg.Server.Port, cfg.UI.Language, actionCh)
	} else {
		log.Printf("no display detected — running headless (Ctrl-C to stop)")
		select {} // block forever; SIGTERM handler above handles shutdown
	}
	return nil
}

// hasDisplay reports whether a graphical display environment is available.
func hasDisplay() bool {
	if os.Getenv("DISPLAY") != "" || os.Getenv("WAYLAND_DISPLAY") != "" {
		return true
	}
	// On macOS the OS always provides a window server.
	return runtime.GOOS == "darwin"
}

// catchUpFn indexes and queues files in raw/ that changed after since.
func catchUpFn(kbRoot string, since time.Time, cfg *config.Config) error {
	rawDir := filepath.Join(kbRoot, "raw")
	var newFiles []string
	if err := filepath.Walk(rawDir, func(path string, info os.FileInfo, err error) error {
		if convert.IsStagingPath(kbRoot, path) {
			if info != nil && info.IsDir() {
				return filepath.SkipDir
			}
			if os.IsNotExist(err) {
				return nil
			}
		}
		if err != nil {
			return err
		}
		if info.IsDir() {
			return nil
		}
		// Include files modified in the same second as the checkpoint: the
		// checkpoint timestamps have second resolution.
		if !info.ModTime().Before(since) {
			newFiles = append(newFiles, path)
		}
		return nil
	}); err != nil {
		return fmt.Errorf("scan raw files: %w", err)
	}

	if len(newFiles) == 0 {
		return nil
	}
	log.Printf("catch-up: %d new file(s) since %s", len(newFiles), since.Format(time.RFC3339))

	// Keep indexing available files even if some conversions fail.
	converted, convertErr := convert.Run(kbRoot)
	if converted > 0 {
		log.Printf("catch-up convert: %d file(s) converted", converted)
	}
	if convertErr != nil {
		convertErr = fmt.Errorf("convert files: %w", convertErr)
	}

	db, err := kb.GlobalDB(kbRoot)
	if err != nil {
		return errors.Join(convertErr, fmt.Errorf("open db: %w", err))
	}

	n, err := kb.IndexFiles(db, kbRoot)
	if err != nil {
		return errors.Join(convertErr, fmt.Errorf("reindex: %w", err))
	}
	log.Printf("catch-up: %d files indexed", n)

	if cfg.Distill.IsConfigured() {
		queued, queueErr := distill.Enqueue(db, kbRoot)
		if queued > 0 {
			log.Printf("catch-up enqueue: %d file(s) queued for distillation", queued)
		}
		if queueErr != nil {
			return errors.Join(convertErr, fmt.Errorf("enqueue: %w", queueErr))
		}
	}
	return convertErr
}

// reindexFn is the callback used by the file watcher.
// Order: convert → index → distill → post-distill reindex.
func reindexFn(kbRoot string) {
	// 1. Convert non-md files (docx, pdf, etc.) to markdown.
	converted, convertErr := convert.Run(kbRoot)
	if converted > 0 {
		log.Printf("watcher convert: %d file(s) converted", converted)
	}
	if convertErr != nil {
		log.Printf("watcher convert: %v", convertErr)
	}

	// 2. Index all text files into FTS.
	db, err := kb.GlobalDB(kbRoot)
	if err != nil {
		log.Printf("watcher reindex: open db: %v", err)
		return
	}

	n, err := kb.IndexFiles(db, kbRoot)
	if err != nil {
		log.Printf("watcher reindex: %v", err)
	} else {
		log.Printf("watcher reindex: %d files updated", n)
	}

	// Load config; use a zero-value config on failure.
	cfg, err := config.Load(kbRoot)
	if err != nil {
		log.Printf("watcher: load config: %v", err)
		cfg = &config.Config{}
	}
	// 3. Enqueue new raw files for distillation (workers process asynchronously).
	if cfg.Distill.IsConfigured() {
		if eq, eqErr := distill.Enqueue(db, kbRoot); eqErr != nil {
			log.Printf("watcher enqueue: %v", eqErr)
		} else if eq > 0 {
			log.Printf("watcher enqueue: %d file(s) queued", eq)
		}
	}
}

// ── status ─────────────────────────────────────────────────────────────────────

func runStatus(kbRoot string) error {
	db, err := kb.GlobalDB(kbRoot)
	if err != nil {
		return fmt.Errorf("open db: %w", err)
	}

	rows, err := db.Query("SELECT layer, COUNT(*) FROM documents GROUP BY layer")
	if err != nil {
		return fmt.Errorf("query layers: %w", err)
	}
	defer rows.Close()

	total := 0
	for rows.Next() {
		var layer string
		var count int
		if err := rows.Scan(&layer, &count); err != nil {
			return fmt.Errorf("scan row: %w", err)
		}
		fmt.Printf("  %-8s %d\n", layer, count)
		total += count
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("rows: %w", err)
	}
	fmt.Printf("  %-8s %d\n", "total", total)
	return nil
}

// ── search ─────────────────────────────────────────────────────────────────────

func runSearch(kbRoot string, args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: piekbs search <query>")
	}
	query := strings.Join(args, " ")

	db, err := kb.GlobalDB(kbRoot)
	if err != nil {
		return fmt.Errorf("open db: %w", err)
	}

	results, err := kb.FTSSearch(db, query, nil, 10)
	if err != nil {
		return fmt.Errorf("search: %w", err)
	}

	if len(results) == 0 {
		fmt.Println("no results")
		return nil
	}

	for i, r := range results {
		fmt.Printf("[%d] [%s] %s\n", i+1, r.Layer, r.Title)
		fmt.Printf("    path: %s\n", r.Path)
		if r.Snippet != "" {
			fmt.Printf("    %s\n", r.Snippet)
		}
		fmt.Println()
	}
	return nil
}

// ── context ────────────────────────────────────────────────────────────────────

func runContext(kbRoot string, args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: piekbs context <question>")
	}
	question := strings.Join(args, " ")

	db, err := kb.GlobalDB(kbRoot)
	if err != nil {
		return fmt.Errorf("open db: %w", err)
	}

	wikiLayer := "wiki"
	results, _, err := kb.SearchLayered(db, kbRoot, question, &wikiLayer, nil, 5, 0)
	if err != nil {
		return fmt.Errorf("search: %w", err)
	}

	fmt.Printf("Question: %s\n\n", question)

	if len(results) == 0 {
		fmt.Println("No wiki pages found.")
		return nil
	}

	fmt.Printf("Wiki pages (%d):\n", len(results))
	for _, r := range results {
		fmt.Printf("  - [%s] %s\n", r.Layer, r.Title)
		if r.Description != "" {
			fmt.Printf("    %s\n", r.Description)
		}
	}

	return nil
}

// ── index ──────────────────────────────────────────────────────────────────────

func runSynthesize(kbRoot string, args []string) error {
	var topic string
	var full bool
	var gaps bool
	var incrementalAll bool
	for i, a := range args {
		switch {
		case a == "--topic" && i+1 < len(args):
			topic = args[i+1]
		case strings.HasPrefix(a, "--topic="):
			topic = strings.TrimPrefix(a, "--topic=")
		case a == "--full":
			full = true
		case a == "--gaps":
			gaps = true
		case a == "--incremental-all":
			incrementalAll = true
		}
	}

	cfg, err := config.Load(kbRoot)
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}
	synCfg := cfg.Distill.LLMConfig

	if gaps {
		return runSynthesizeGaps(kbRoot, synCfg, topic)
	}

	// --incremental-all: process each source-note individually via RunIncremental.
	// This avoids the context-window limit of bulk Plan() and ensures every
	// note triggers its own tag-based search + AppendOrCreate cycle.
	if incrementalAll {
		// Pre-load all notes once to avoid repeated disk scans (O(N²) → O(N)).
		allNotes, err := synthesize.LoadSourceNotes(kbRoot)
		if err != nil {
			return fmt.Errorf("load source notes: %w", err)
		}
		total := len(allNotes)
		fmt.Printf("synthesize --incremental-all: processing %d source-notes\n", total)
		for i, note := range allNotes {
			fmt.Printf("[%d/%d] %s\n", i+1, total, note.Title)
			if err := synthesize.RunIncrementalWithNotes(synCfg, kbRoot, note.Path, allNotes); err != nil {
				if strings.Contains(err.Error(), "429") {
					fmt.Printf("  rate limited, waiting 30s...\n")
					time.Sleep(30 * time.Second)
					if err2 := synthesize.RunIncrementalWithNotes(synCfg, kbRoot, note.Path, allNotes); err2 != nil {
						fmt.Printf("  warning: %v\n", err2)
					}
				} else {
					fmt.Printf("  warning: %v\n", err)
				}
			}
			time.Sleep(500 * time.Millisecond)
		}
		fmt.Println("synthesize --incremental-all: done")
		return nil
	}

	if topic != "" {
		fmt.Printf("synthesize: topic=%q full=%v\n", topic, full)
	}
	n, err := synthesize.Run(kbRoot, synCfg, topic, full)
	if err != nil {
		return err
	}
	if n == 0 {
		fmt.Println("synthesize: nothing new to generate")
	} else {
		fmt.Printf("synthesize: %d page(s) generated\n", n)
	}
	return nil
}

func runSynthesizeGaps(kbRoot string, cfg synthesize.Config, topic string) error {
	if topic == "" {
		return fmt.Errorf("--gaps requires --topic, e.g.: piekbs synthesize --gaps --topic \"chip industry\"")
	}
	fmt.Printf("synthesize --gaps: analyzing topic %q\n", topic)
	if err := synthesize.RunGaps(kbRoot, cfg, topic); err != nil {
		return err
	}
	slug := synthesize.TopicSlug(topic)
	fmt.Printf("synthesize --gaps: report written to index/gaps/%s.md\n", slug)
	return nil
}

func runInit(kbRoot string, args []string) error {
	force := len(args) > 0 && args[0] == "--force"
	if err := kbinit.Init(kbRoot, force); err != nil {
		return fmt.Errorf("init: %w", err)
	}
	fmt.Printf("Initialized KB at %s\n", kbRoot)
	fmt.Println("  raw/        — place source documents here")
	fmt.Println("  wiki/       — LLM-maintained knowledge layer")
	fmt.Println("  schema/     — authoring rules and templates")
	return nil
}

func runIndex(kbRoot string) error {
	db, err := kb.GlobalDB(kbRoot)
	if err != nil {
		return fmt.Errorf("open db: %w", err)
	}

	n, err := kb.IndexFiles(db, kbRoot)
	if err != nil {
		return fmt.Errorf("index: %w", err)
	}
	fmt.Printf("indexed %d files\n", n)
	return nil
}

// ── lint ───────────────────────────────────────────────────────────────────────

func runLint(kbRoot string, args []string) error {
	fs := flag.NewFlagSet("lint", flag.ContinueOnError)
	strict := fs.Bool("strict", false, "exit with code 1 if any warnings are found")
	if err := fs.Parse(args); err != nil {
		return err
	}

	warnings, err := kb.Lint(kbRoot)
	if err != nil {
		return fmt.Errorf("lint: %w", err)
	}

	if len(warnings) == 0 {
		fmt.Println("lint: ok")
		return nil
	}

	fmt.Printf("lint: %d warning(s)\n", len(warnings))
	for _, w := range warnings {
		switch w.Kind {
		case "missing_field":
			fmt.Printf("  missing '%s': %s\n", w.Detail, w.Path)
		case "broken_source":
			fmt.Printf("  broken source link '%s': %s\n", w.Detail, w.Path)
		default:
			fmt.Printf("  %s (%s): %s\n", w.Kind, w.Detail, w.Path)
		}
	}

	if *strict {
		return fmt.Errorf("lint found %d warning(s)", len(warnings))
	}
	return nil
}

// ── service ────────────────────────────────────────────────────────────────────

func runService(kbRoot string, args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: piekbs service <install|uninstall|start|stop|status|logs>")
	}
	action := service.Action(args[0])
	return service.Run(action, kbRoot)
}

// ── helpers ────────────────────────────────────────────────────────────────────

// ensureKBDirs creates the standard KB directory structure and initializes
// schema/ with bundled authoring rules if it is empty (first run).
func ensureKBDirs(kbRoot string) error {
	schemaDir := filepath.Join(kbRoot, "schema")
	isNew := false
	if _, err := os.Stat(schemaDir); os.IsNotExist(err) {
		isNew = true
	} else {
		// schema/ exists but may be empty
		entries, _ := os.ReadDir(schemaDir)
		isNew = len(entries) == 0
	}

	if err := kbinit.Init(kbRoot, false); err != nil {
		return fmt.Errorf("init KB: %w", err)
	}

	if isNew {
		log.Printf("KB initialized at %s", kbRoot)
	}
	return nil
}

// envOr returns the environment variable value or the fallback.
func envOr(key, fallback string) string {
	if v, ok := os.LookupEnv(key); ok {
		return v
	}
	return fallback
}

// isServeInvocation returns true when the process was invoked as "serve"
// (explicitly or implicitly — serve is the default subcommand).
func isServeInvocation() bool {
	for _, arg := range os.Args[1:] {
		if !strings.HasPrefix(arg, "-") {
			return arg == "serve"
		}
	}
	return true // no non-flag args → default subcommand is serve
}

func defaultKBRoot() string {
	if home, err := os.UserHomeDir(); err == nil {
		return filepath.Join(home, "piekbs-kb")
	}
	return "./piekbs-kb"
}

// expandHome expands a leading ~ or $HOME in a path read from a shell rc file.
// Shell rc files store these unexpanded; we read the literal string with no
// shell, so without this a value like ~/.hermes/piekbs-kb stays verbatim.
func expandHome(p string) string {
	home, err := os.UserHomeDir()
	if err != nil {
		return p
	}
	switch {
	case p == "~":
		return home
	case strings.HasPrefix(p, "~/"):
		return filepath.Join(home, p[2:])
	case strings.HasPrefix(p, "$HOME/"):
		return filepath.Join(home, p[len("$HOME/"):])
	case p == "$HOME":
		return home
	}
	return p
}

// loadShellEnv reads PIEKBS_* variables from shell rc files and sets them
// in the process environment if not already set. This allows macOS GUI apps
// (which don't inherit shell env) to behave identically to CLI invocations.
// Sources tried in order: ~/.zshenv, ~/.zshrc, ~/.bash_profile, ~/.bashrc, ~/.profile.
// NOTE: must be called before flag.String() reads PIEKBS_KB via envOr.
func loadShellEnv() {
	home, err := os.UserHomeDir()
	if err != nil {
		return
	}
	for _, name := range []string{".zshenv", ".zshrc", ".bash_profile", ".bashrc", ".profile"} {
		parseEnvFile(filepath.Join(home, name))
	}
}

// parseEnvFile scans a shell rc file for lines of the form:
//
//	export PIEKBS_FOO=bar
//	export PIEKBS_FOO="bar"
//	PIEKBS_FOO=bar
//
// and sets them in the process environment if not already present.
// Inline comments (# ...) and surrounding quotes are stripped.
func parseEnvFile(path string) {
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		// Accept both "export KEY=val" and bare "KEY=val".
		line = strings.TrimPrefix(line, "export ")
		k, v, ok := strings.Cut(line, "=")
		k = strings.TrimSpace(k)
		if !ok || !strings.HasPrefix(k, "PIEKBS_") {
			continue
		}
		// Strip inline comments (unquoted only).
		if len(v) == 0 || (v[0] != '"' && v[0] != '\'') {
			if idx := strings.Index(v, " #"); idx >= 0 {
				v = strings.TrimSpace(v[:idx])
			}
		}
		// Strip surrounding quotes.
		if len(v) >= 2 && v[0] == v[len(v)-1] && (v[0] == '"' || v[0] == '\'') {
			v = v[1 : len(v)-1]
		}
		// Expand leading ~ and $HOME — shell rc files use these unexpanded,
		// but we read the literal string (no shell). Without this, a value
		// like ~/.hermes/piekbs-kb would be used verbatim and mkdir fails.
		v = expandHome(v)
		if _, set := os.LookupEnv(k); !set {
			_ = os.Setenv(k, v)
		}
	}
}
