package main

import (
	"context"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/dadi-os/nas/service/helpers"
	"github.com/dadi-os/nas/service/helpers/sites"
	"github.com/dadi-os/nas/service/helpers/terminal"
	"github.com/dadi-os/nas/service/web"
)

// main loads required config, registers every route and serves the nas API.
func main() {
	slog.SetDefault(newLogger())

	userName, err := requireEnv("HEADSCALE_USER")
	if err != nil {
		slog.Error(err.Error(), "code", CodeConfigMissing)
		os.Exit(1)
	}
	lokiURL, err := requireEnv("LOKI_URL")
	if err != nil {
		slog.Error(err.Error(), "code", CodeConfigMissing)
		os.Exit(1)
	}
	dwarURL, err := requireEnv("DWAR_URL")
	if err != nil {
		slog.Error(err.Error(), "code", CodeConfigMissing)
		os.Exit(1)
	}
	chaaviURL, err := requireEnv("CHAAVI_URL")
	if err != nil {
		slog.Error(err.Error(), "code", CodeConfigMissing)
		os.Exit(1)
	}
	browserCgroup, err := requireEnv("BROWSER_CGROUP")
	if err != nil {
		slog.Error(err.Error(), "code", CodeConfigMissing)
		os.Exit(1)
	}
	rtcPort, err := requirePort("WEB_RTC_UDP_PORT")
	if err != nil {
		slog.Error(err.Error(), "code", CodeConfigMissing)
		os.Exit(1)
	}
	rtcInterfaces, err := requireList("WEB_RTC_INTERFACES")
	if err != nil {
		slog.Error(err.Error(), "code", CodeConfigMissing)
		os.Exit(1)
	}
	listen, err := requireEnv("LISTEN_ADDR")
	if err != nil {
		slog.Error(err.Error(), "code", CodeConfigMissing)
		os.Exit(1)
	}
	ownerHome, err := requireEnv("DADI_OWNER_HOME")
	if err != nil {
		slog.Error(err.Error(), "code", CodeConfigMissing)
		os.Exit(1)
	}
	killGrace, err := requireSeconds("TERMINAL_KILL_GRACE_SECONDS")
	if err != nil {
		slog.Error(err.Error(), "code", CodeConfigMissing)
		os.Exit(1)
	}
	state, err := loadStateConfig()
	if err != nil {
		slog.Error(err.Error(), "code", CodeConfigMissing)
		os.Exit(1)
	}
	host, err := newHostRuntime(state, ownerHome)
	if err != nil {
		slog.Error(err.Error(), "code", CodeConfigMissing)
		os.Exit(1)
	}
	if err := state.ensureChaaviTLS(); err != nil {
		slog.Error(err.Error(), "code", CodeInternal)
		os.Exit(1)
	}
	terminals := newTerminalHost(host, killGrace)
	userTerminals := newUserTerminalHost(host, killGrace)
	files := newFSHost(host)

	started := time.Now()
	startMetricsSampler()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /ca", func(w http.ResponseWriter, r *http.Request) {
		handleMeshCA(w, r, state)
	})
	mux.HandleFunc("POST /provision", func(w http.ResponseWriter, r *http.Request) {
		controlURL, err := state.mintControlURL()
		if err != nil {
			writeError(w, r, http.StatusInternalServerError, CodeConfigMissing, err.Error())
			return
		}
		handleProvision(w, r, controlURL, userName, state)
	})
	mux.HandleFunc("GET /clients", func(w http.ResponseWriter, r *http.Request) {
		handleListClients(w, r, state.dir)
	})
	mux.HandleFunc("GET /status", func(w http.ResponseWriter, r *http.Request) {
		handleStatus(w, r, started, state.runtime, state.dir)
	})
	mux.HandleFunc("GET /logs", func(w http.ResponseWriter, r *http.Request) {
		handleLogs(w, r, lokiURL)
	})
	mux.HandleFunc("GET /logs/services", func(w http.ResponseWriter, r *http.Request) {
		handleLogServices(w, r, lokiURL, state.runtime)
	})
	changes := newChangeBus()
	files.bus = changes
	siteProfiles, err := sites.New(filepath.Join(state.dir, "sites"), time.Now)
	if err != nil {
		slog.Error(err.Error(), "code", CodeInternal)
		os.Exit(1)
	}
	var runnerRef atomic.Pointer[helpers.Runner]
	retireAgent := func(agent string) {
		if r := runnerRef.Load(); r != nil {
			r.RetireAgent(agent)
		}
	}
	stopWeb := make(chan struct{})
	watch, err := newFindWatch()
	if err != nil {
		slog.Warn("the file name index is checked on a timer", "code", LogFindWatchPartial, "err", err)
	}
	files.index.start(watch, stopWeb)
	webDir := filepath.Join(state.dir, "web")
	webGate := web.NewGate(writeError)
	webUp, webErr := startWeb(webDir, browserCgroup, host, changes, retireAgent, webGate, rtcPort, rtcInterfaces, stopWeb)
	var terminalTabs terminal.Tabs
	var kits []helpers.Kit
	if webErr != nil {
		slog.Error("browser unavailable; every other Nas function keeps running", "code", web.CodeWebUnavailable, "err", webErr)
		webGate.Fail(webErr)
	} else {
		kits = append(kits, webUp.kit(host, chaaviURL, siteProfiles))
		terminalTabs = webUp.manager
	}
	terminalKit, err := terminal.New(selfURL(listen), chaaviURL, host.ownerHome, host.helperCache, terminalTabs)
	if err != nil {
		slog.Error(err.Error(), "code", CodeInternal)
		os.Exit(1)
	}
	kits = append(kits, terminalKit)
	helperRunner, err := helpers.NewRunner(filepath.Join(state.dir, "helpers"), dwarURL, helpers.Workspace{Cache: host.helperCache, AsDadi: host.asDadi}, kits, changes.publishReport)
	if err != nil {
		slog.Error(err.Error(), "code", CodeInternal)
		os.Exit(1)
	}
	runnerRef.Store(helperRunner)
	if webErr == nil {
		if err := webUp.manager.StartShell(web.ShellConfig{Terminals: shellTerminals{user: userTerminals, helpers: terminals, runner: helperRunner}, Every: shellReconcileEvery}, stopWeb); err != nil {
			slog.Error(err.Error(), "code", CodeInternal)
			os.Exit(1)
		}
	}
	go helperRunner.RunSweeper(make(chan struct{}))
	go func() {
		sig := make(chan os.Signal, 1)
		signal.Notify(sig, syscall.SIGTERM, syscall.SIGINT)
		<-sig
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		close(stopWeb)
		webUp.shutdown(ctx)
		os.Exit(0)
	}()
	mux.Handle("/web/", webGate)
	mux.HandleFunc("GET /events", changes.handleEvents)
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	mux.HandleFunc("GET /caller", handleCaller)
	registerConfigRoutes(mux, state)
	registerDwarSettingsRoutes(mux, state)
	registerChaaviSettingsRoutes(mux, state)
	registerAccessRoutes(mux, state)
	terminals.register(mux)
	files.register(mux)
	code := newCodeHost(files)
	code.register(mux)
	changes.onFS = code.fileChanged
	git := newGitHost(files)
	git.onSwitch = code.treeChanged
	git.register(mux)
	helperRunner.Register(mux, writeError, writeJSON)

	// On the appliance the owner's devices come in through Caddy on the edge socket and root's
	// tools on the admin socket; the TCP address is for callers on the box (callerGate).
	enforce := state.runtime == "podman"
	socketDir := ""
	if enforce {
		socketDir = filepath.Join(host.runDir, socketDirName)
	}
	listeners, err := listenCallers(listen, socketDir)
	if err != nil {
		slog.Error("listen failed", "code", CodeInternal, "err", err)
		os.Exit(1)
	}
	gate := newCallerGate(mux, enforce)
	slog.Info("nas listening", "addr", listen, "socket_dir", socketDir, "state_dir", state.dir, "owner_home", host.ownerHome, "runtime", state.runtime)
	if err := serveCallers(listeners, withRequestLog(gate.wrap(withChangePublish(changes, mux)))); err != nil {
		slog.Error("listen failed", "code", CodeInternal, "err", err)
		os.Exit(1)
	}
}

// selfURL is the base URL Nas's helpers reach Nas's own API at, from its listen address
// (":8080" is reached on loopback).
func selfURL(listen string) string {
	if strings.HasPrefix(listen, ":") {
		return "http://127.0.0.1" + listen
	}
	return "http://" + listen
}
