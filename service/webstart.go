package main

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"path/filepath"
	"time"

	"github.com/dadi-os/nas/service/helpers"
	"github.com/dadi-os/nas/service/helpers/browser"
	"github.com/dadi-os/nas/service/helpers/sites"
	"github.com/dadi-os/nas/service/web"
)

// shellReconcileEvery is how often terminal and session tabs are reconciled with the box.
const shellReconcileEvery = 2 * time.Second

// webSubsystem is the running browser tree. Every failure to build one is returned, never fatal:
// Nas keeps serving everything else and /web answers 503 web_unavailable with the cause.
type webSubsystem struct {
	store   *web.Store
	manager *web.Manager
	agents  *browser.Agents
}

// startWeb opens the browser tree, starts its background loops and mounts its routes on gate. A
// damaged tree.json is reported with its path and left untouched for its owner.
func startWeb(webDir, browserCgroup string, host *hostRuntime, changes *changeBus, retireAgent func(agent string), gate *web.Gate, rtcPort int, rtcInterfaces []string, stop <-chan struct{}) (*webSubsystem, error) {
	profiles := filepath.Join(webDir, "profiles")
	store, err := web.Open(web.Options{Dir: webDir, Profiles: web.NewDirProfiles(profiles), Sink: changes, Now: time.Now})
	if err != nil {
		return nil, fmt.Errorf("open the browser tree: %w (the file is left as it is for its owner to repair; Nas does not rename, truncate or overwrite it)", err)
	}
	procs := web.ProcessConfig{Bin: chromiumBin(), WebDir: webDir, Appliance: host.runtime == "podman", NoSandbox: host.runtime == "compose"}
	if host.switchUser {
		procs.RunAs = &web.RunAs{User: dadiUsername, UID: host.dadiUID, GID: host.dadiGID}
	}
	supervisor, err := web.NewSupervisor(procs)
	if err != nil {
		_ = store.Close()
		return nil, fmt.Errorf("browser processes: %w", err)
	}
	supervisor.KillLeftovers(profiles)
	if _, err := store.RemoveOrphanProfiles(); err != nil {
		slog.Error("orphan browser profile folders remain", "code", web.LogProfileOrphaned, "err", err)
	}
	if err := browser.AdoptLegacyOwners(store, filepath.Join(webDir, "agents.json")); err != nil {
		_ = store.Close()
		return nil, fmt.Errorf("legacy agent workspaces were not given their owner, so no agent may browse until the next start succeeds (the tree and agents.json are untouched): %w", err)
	}
	encoder, err := web.SelectEncoder(context.Background(), web.Encoders, web.FFmpegProbe("ffmpeg"))
	if err != nil {
		slog.Error("web streams unavailable", "code", web.CodeEncoderUnavailable, "err", err)
	}
	manager, err := web.NewManager(web.ManagerConfig{Store: store, Processes: supervisor, Memory: web.CgroupMemory(browserCgroup), Sink: changes,
		DownloadsDir: filepath.Join(host.ownerHome, helpers.DownloadsDir), SnapshotDir: filepath.Join(webDir, "snapshots"), FaviconDir: filepath.Join(webDir, "favicons"), Now: time.Now,
		FFmpeg: "ffmpeg", Encoder: encoder, RetireAgent: retireAgent, ResolveFile: host.resolveUploadFile})
	if err != nil {
		_ = store.Close()
		return nil, fmt.Errorf("browser manager: %w", err)
	}
	manager.StartRTC(web.RTCConfig{UDPPort: rtcPort, Interfaces: rtcInterfaces}, stop)
	agents := browser.NewAgents(manager)
	if err := browser.MigrateLegacyProfiles(agents, web.NewDirProfiles(profiles), host.browsersDir, webDir); err != nil {
		slog.Error("some legacy browser folders were not moved; each is logged above", "code", browser.LogLegacyFailed, "err", err)
	}
	go manager.RunSweeper(stop, time.Minute)
	go manager.RunGovernor(stop)
	mux := http.NewServeMux()
	web.Register(mux, manager, writeError, writeJSON)
	gate.Ready(mux)
	return &webSubsystem{store: store, manager: manager, agents: agents}, nil
}

func (w *webSubsystem) kit(host *hostRuntime, chaaviURL string, sp *sites.Store) helpers.Kit {
	return browser.New(w.manager, w.agents, host.asDadi, chaaviURL, host.ownerHome, host.helperCache, sp)
}

// shutdown persists the tree first, then freezes tabs and stops Chromium within ctx.
func (w *webSubsystem) shutdown(ctx context.Context) {
	if w == nil {
		return
	}
	w.manager.Shutdown(ctx)
	w.manager.CloseTransport()
	_ = w.store.Close()
}
