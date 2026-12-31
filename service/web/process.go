package web

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Process-supervisor limits. Slots 10 to 99 map to loopback ports 9410 to 9499, apart from the
// old browser pool's 9310 to 9399.
const (
	slotMin      = 10
	slotMax      = 99
	cdpPortBase  = 9400
	cdpStartWait = 30 * time.Second
	processKill  = 5 * time.Second
	// processClose is how long Browser.close may take to end the browser before signals do.
	processClose    = 5 * time.Second
	browsersSlice   = "dadi-browsers.slice"
	scopeUnitPrefix = "dadi-browser-"
	defaultWidth    = 1920
	defaultHeight   = 1080
)

// Log codes of the process supervisor, stable for queries.
const (
	LogProfileStarted   = "web_profile_started"
	LogProfileCrashed   = "web_profile_crashed"
	LogProfileRestarted = "web_profile_restarted"
	LogProfileStopped   = "web_profile_stopped"
	LogCloseFailed      = "web_close_failed"
	LogLeftoverKilled   = "web_leftover_killed"
)

// Process is a running workspace Chromium: its loopback DevTools websocket and slot.
type Process struct {
	Workspace string
	Slot      int
	Port      int
	CDPURL    string
}

// Processes starts and stops the Chromium of a workspace. Start returns the running process
// when one already runs; Stop of a workspace that is not running is not an error.
type Processes interface {
	Start(ctx context.Context, workspaceID, profileDir string) (Process, error)
	Stop(workspaceID string) error
	// Alive reports whether the workspace's Chromium process still exists.
	Alive(workspaceID string) bool
	// Running lists the workspaces with a process.
	Running() []string
}

// RunAs is the account Chromium runs as on the appliance.
type RunAs struct {
	User     string
	UID, GID int
}

// ProcessConfig configures the Supervisor. Bin and WebDir are required.
type ProcessConfig struct {
	// Bin is the Chromium binary.
	Bin string
	// WebDir is the state directory holding profiles/; it is made traversable for RunAs.
	WebDir string
	// Appliance runs each Chromium in its own systemd scope inside dadi-browsers.slice, named
	// dadi-browser-<slot> so that the scope's memory.current is readable.
	Appliance bool
	// NoSandbox adds the flags Compose containers need when user namespaces are unavailable.
	NoSandbox bool
	// ExtraArgs are appended to every Chromium command line; tests use it for flags that keep a
	// throwaway profile from touching the user's keychain. The product sets none.
	ExtraArgs []string
	// RunAs, when set, runs Chromium as that account through runuser.
	RunAs *RunAs
}

// Supervisor runs one headless Chromium per workspace.
type Supervisor struct {
	cfg   ProcessConfig
	mu    sync.Mutex
	procs map[string]*proc
	slots map[int]string
	// portFree reports whether a debugging port can be bound; tests replace it.
	portFree func(port int) bool
	// launches counts starts, so every scope unit has a name no earlier one had.
	launches int
}

type proc struct {
	Process
	pattern string
}

// NewSupervisor returns a Supervisor; it starts nothing.
func NewSupervisor(cfg ProcessConfig) (*Supervisor, error) {
	if cfg.Bin == "" || cfg.WebDir == "" {
		return nil, errors.New("web supervisor needs a Chromium binary and a web directory")
	}
	return &Supervisor{cfg: cfg, procs: map[string]*proc{}, slots: map[int]string{}, portFree: portFree}, nil
}

// lowerBaseFlags trim Chromium's background work without changing what pages do: no component
// updater, background networking, sync, default apps or crash reporting, and no first-run
// pages.
var lowerBaseFlags = []string{
	"--disable-component-update",
	"--disable-background-networking",
	"--disable-sync",
	"--disable-default-apps",
	"--disable-breakpad",
	"--metrics-recording-only",
	"--no-first-run",
	"--no-default-browser-check",
	"--disable-client-side-phishing-detection",
	"--disable-domain-reliability",
}

// pointerFlags restore hover and fine-pointer media queries that headless Chromium reports as
// absent (hover type 2 is "hover", pointer type 4 is "fine").
const pointerFlags = "--blink-settings=primaryHoverType=2,availableHoverTypes=2,primaryPointerType=4,availablePointerTypes=4"

// chromiumArgs is the Chromium command line for a workspace profile on port.
func (s *Supervisor) chromiumArgs(profile string, port int) []string {
	args := []string{
		"--headless=new",
		fmt.Sprintf("--remote-debugging-port=%d", port),
		"--remote-debugging-address=127.0.0.1",
		"--user-data-dir=" + profile,
		fmt.Sprintf("--window-size=%d,%d", defaultWidth, defaultHeight),
		"--disable-gpu",
		"--disable-software-rasterizer",
		"--js-flags=--max-old-space-size=1024",
		pointerFlags,
	}
	args = append(args, lowerBaseFlags...)
	if s.cfg.NoSandbox {
		args = append(args, "--no-sandbox", "--disable-dev-shm-usage")
	}
	return append(args, s.cfg.ExtraArgs...)
}

// command wraps the Chromium command line with runuser, setsid and the systemd scope, in the
// order the old browser pool used.
func (s *Supervisor) command(slot int, unit string, args []string) []string {
	argv := append([]string{s.cfg.Bin}, args...)
	if s.cfg.RunAs != nil {
		argv = append([]string{"runuser", "-u", s.cfg.RunAs.User, "--", "setsid"}, argv...)
	}
	if s.cfg.Appliance {
		argv = append([]string{"systemd-run", "--scope", "--quiet", "--collect", "--slice=" + browsersSlice,
			"--unit=" + unit, "--"}, argv...)
	}
	return argv
}

func portPattern(port int) string { return fmt.Sprintf("--remote-debugging-port=%d ", port) }

// scopeUnit names the systemd scope of one launch. The name is never reused, so a Chromium
// started on a slot right after the previous one's scope was stopped cannot collide with a scope
// systemd has not collected yet.
func scopeUnit(slot, launch int, at time.Time) string {
	return scopeUnitPrefix + strconv.Itoa(slot) + "-" + strconv.FormatInt(at.UnixMilli(), 36) + "-" + strconv.Itoa(launch)
}

var singletonLocks = []string{"SingletonLock", "SingletonCookie", "SingletonSocket"}

// prepare makes the profile folder usable by the account Chromium runs as and clears the lock
// files a killed Chromium leaves behind.
func (s *Supervisor) prepare(profile string) error {
	if err := os.MkdirAll(profile, 0o700); err != nil {
		return err
	}
	for _, name := range singletonLocks {
		_ = os.Remove(filepath.Join(profile, name))
	}
	if s.cfg.RunAs == nil {
		return nil
	}
	if err := os.Chmod(s.cfg.WebDir, 0o711); err != nil {
		return fmt.Errorf("make %s traversable: %w", s.cfg.WebDir, err)
	}
	for _, dir := range []string{filepath.Dir(profile), profile} {
		if err := os.Chown(dir, s.cfg.RunAs.UID, s.cfg.RunAs.GID); err != nil {
			return fmt.Errorf("chown %s: %w", dir, err)
		}
	}
	return nil
}

func portFree(port int) bool {
	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		return false
	}
	_ = ln.Close()
	return true
}

// allocate claims the lowest free slot whose port can be bound. The caller holds s.mu.
func (s *Supervisor) allocate(ws string) (int, error) {
	for slot := slotMin; slot <= slotMax; slot++ {
		if _, taken := s.slots[slot]; !taken && s.portFree(cdpPortBase+slot) {
			s.slots[slot] = ws
			return slot, nil
		}
	}
	return 0, errors.New("every browser slot is in use")
}

// tail keeps the last bytes written to it, for error messages.
type tail struct {
	mu  sync.Mutex
	buf []byte
}

const tailBytes = 4096

func (t *tail) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, p...)
	if len(t.buf) > tailBytes {
		t.buf = t.buf[len(t.buf)-tailBytes:]
	}
	return len(p), nil
}

func (t *tail) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return strings.TrimSpace(string(t.buf))
}

func profileUnavailable(format string, args ...any) error {
	return Error{502, CodeProfileUnavailable, fmt.Sprintf(format, args...)}
}

// Start starts the workspace's Chromium on a free slot and waits for its DevTools endpoint.
// A failed start kills what it started and reports profile_unavailable with Chromium's stderr.
func (s *Supervisor) Start(ctx context.Context, ws, profile string) (Process, error) {
	s.mu.Lock()
	if p := s.procs[ws]; p != nil {
		s.mu.Unlock()
		return p.Process, nil
	}
	slot, err := s.allocate(ws)
	s.launches++
	unit := scopeUnit(slot, s.launches, time.Now())
	s.mu.Unlock()
	if err != nil {
		return Process{}, profileUnavailable("%v", err)
	}
	fail := func(err error) (Process, error) {
		s.mu.Lock()
		delete(s.slots, slot)
		s.mu.Unlock()
		return Process{}, err
	}
	if err := s.prepare(profile); err != nil {
		return fail(profileUnavailable("prepare profile: %v", err))
	}
	port := cdpPortBase + slot
	pattern := portPattern(port)
	argv := s.command(slot, unit, s.chromiumArgs(profile, port))
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.Env = append(os.Environ(), "HOME="+profile)
	stderr := &tail{}
	cmd.Stderr = stderr
	if err := cmd.Start(); err != nil {
		return fail(profileUnavailable("start chromium: %v", err))
	}
	go func() { _ = cmd.Wait() }()
	url, err := waitForCDP(ctx, port, cdpStartWait, func() bool { return len(findPIDs(pattern)) > 0 })
	if err != nil {
		killPattern(pattern)
		return fail(profileUnavailable("%v: %s", err, stderr.String()))
	}
	p := &proc{Process: Process{Workspace: ws, Slot: slot, Port: port, CDPURL: url}, pattern: pattern}
	s.mu.Lock()
	s.procs[ws] = p
	s.mu.Unlock()
	slog.Info("web profile started", "code", LogProfileStarted, "workspace", ws, "slot", slot, "port", port)
	return p.Process, nil
}

// Stop ends the workspace's Chromium and everything it spawned, and frees its slot.
func (s *Supervisor) Stop(ws string) error {
	s.mu.Lock()
	p := s.procs[ws]
	s.mu.Unlock()
	if p == nil {
		return nil
	}
	closeBrowser(ws, p.CDPURL, p.pattern)
	killPattern(p.pattern)
	if len(findPIDs(p.pattern)) > 0 {
		return fmt.Errorf("chromium of workspace %s did not exit", ws)
	}
	s.mu.Lock()
	delete(s.procs, ws)
	delete(s.slots, p.Slot)
	s.mu.Unlock()
	slog.Info("web profile stopped", "code", LogProfileStopped, "workspace", ws, "slot", p.Slot)
	return nil
}

// Alive reports whether the workspace's Chromium still exists.
func (s *Supervisor) Alive(ws string) bool {
	s.mu.Lock()
	p := s.procs[ws]
	s.mu.Unlock()
	return p != nil && len(findPIDs(p.pattern)) > 0
}

// Running lists the workspaces that have a process.
func (s *Supervisor) Running() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, 0, len(s.procs))
	for ws := range s.procs {
		out = append(out, ws)
	}
	return out
}

// KillLeftovers ends every Chromium that runs on a workspace profile under profilesRoot, left by
// a Nas that stopped without stopping them.
func (s *Supervisor) KillLeftovers(profilesRoot string) {
	pattern := "--user-data-dir=" + profilesRoot + "/"
	pids := findPIDs(pattern)
	if len(pids) == 0 {
		return
	}
	slog.Info("closing web browsers left from before this start", "code", LogLeftoverKilled, "processes", len(pids))
	killPattern(pattern)
}

// closeBrowser asks the Chromium behind cdpURL to quit through DevTools and waits up to
// processClose for it to exit. Browser.close is Chromium's own orderly shutdown, which writes the
// profile's cookies and storage to disk; a signal can end it before that write, which loses a
// sign-in made moments earlier. What is still running afterwards is ended by killPattern.
func closeBrowser(ws, cdpURL, pattern string) {
	ctx, cancel := context.WithTimeout(context.Background(), processClose)
	defer cancel()
	c, err := dialCDP(cdpURL, nil)
	if err == nil {
		defer c.close()
		err = c.send(ctx, "", "Browser.close", nil, nil)
	}
	if err != nil {
		// A browser that has already exited (it crashed, or its scope was stopped) answers nothing and
		// leaves nothing to signal: that is a finished close, not a failed one.
		if len(findPIDs(pattern)) > 0 {
			slog.Warn("web browser did not take the close request; ending it by signal", "code", LogCloseFailed, "workspace", ws, "err", err)
		}
		return
	}
	for ctx.Err() == nil {
		if len(findPIDs(pattern)) == 0 {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// killPattern sends SIGTERM to the processes matching pattern, waits, then SIGKILL.
func killPattern(pattern string) {
	signalPIDs(findPIDs(pattern), syscall.SIGTERM)
	deadline := time.Now().Add(processKill)
	for time.Now().Before(deadline) && len(findPIDs(pattern)) > 0 {
		time.Sleep(100 * time.Millisecond)
	}
	signalPIDs(findPIDs(pattern), syscall.SIGKILL)
	for i := 0; i < 20 && len(findPIDs(pattern)) > 0; i++ {
		time.Sleep(100 * time.Millisecond)
	}
}

// findPIDs returns the pids whose command line matches pattern. pgrep exits 1 for no match.
func findPIDs(pattern string) []int {
	out, err := exec.Command("pgrep", "-f", "--", pattern).Output()
	if err != nil {
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 {
			slog.Error("pgrep failed", "code", CodeInternal, "pattern", pattern, "err", err)
		}
		return nil
	}
	var pids []int
	sc := bufio.NewScanner(bytes.NewReader(out))
	for sc.Scan() {
		if pid, err := strconv.Atoi(strings.TrimSpace(sc.Text())); err == nil {
			pids = append(pids, pid)
		}
	}
	return pids
}

// signalPIDs signals each pid and once each of their process groups, so the runuser, setsid and
// systemd-run wrappers and Chromium's children are reached; Nas's own group is never signalled.
func signalPIDs(pids []int, sig syscall.Signal) {
	own := syscall.Getpgrp()
	seen := map[int]bool{}
	for _, pid := range pids {
		if pgid, err := syscall.Getpgid(pid); err == nil && pgid != own && !seen[pgid] {
			seen[pgid] = true
			_ = syscall.Kill(-pgid, sig)
		}
		_ = syscall.Kill(pid, sig)
	}
}

// waitForCDP polls Chromium's /json/version until it answers and returns the browser websocket
// URL. It stops early when the process was seen and has since gone.
func waitForCDP(ctx context.Context, port int, timeout time.Duration, alive func() bool) (string, error) {
	client := &http.Client{Timeout: 500 * time.Millisecond}
	versionURL := fmt.Sprintf("http://127.0.0.1:%d/json/version", port)
	deadline := time.Now().Add(timeout)
	seenAlive := false
	for time.Now().Before(deadline) {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		if alive() {
			seenAlive = true
		} else if seenAlive {
			return "", errors.New("chromium exited before its DevTools endpoint answered")
		}
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, versionURL, nil)
		if resp, err := client.Do(req); err == nil {
			var v struct {
				WebSocketDebuggerURL string `json:"webSocketDebuggerUrl"`
			}
			err = json.NewDecoder(resp.Body).Decode(&v)
			resp.Body.Close()
			if err == nil && resp.StatusCode == http.StatusOK && v.WebSocketDebuggerURL != "" {
				return v.WebSocketDebuggerURL, nil
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	return "", errors.New("chromium's DevTools endpoint did not answer in time")
}
