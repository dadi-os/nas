package main

import (
	"fmt"
	"net/http"
	"syscall"
	"time"
)

type statusResponse struct {
	UptimeSeconds int64              `json:"uptime_seconds"`
	Services      []serviceStatus    `json:"services"`
	Disk          diskStatus         `json:"disk"`
	Disks         []diskVolumeStatus `json:"disks"`
	CPU           *cpuStatus         `json:"cpu,omitempty"`
	Memory        *memoryStatus      `json:"memory,omitempty"`
	GPU           []gpuStatus        `json:"gpu,omitempty"`
	Errors        []string           `json:"errors"`
}

type serviceStatus struct {
	Name    string `json:"name"`
	Healthy bool   `json:"healthy"`
}

type diskStatus struct {
	FreeBytes   uint64  `json:"free_bytes"`
	TotalBytes  uint64  `json:"total_bytes"`
	UsedPercent float64 `json:"used_percent"`
}

// diskStatusFromStatfs builds a disk meter from block counts. free may exceed
// total on some filesystems; used is then 0.
func diskStatusFromStatfs(total, free uint64) diskStatus {
	used := uint64(0)
	if total > free {
		used = total - free
	}
	pct := 0.0
	if total > 0 {
		pct = float64(used) / float64(total) * 100
	}
	return diskStatus{FreeBytes: free, TotalBytes: total, UsedPercent: pct}
}

// readDisk reports usage of the filesystem that holds path. Ostree's `/` is a
// packed composefs with no free space; DADI_STATE_DIR lives on the writable volume.
func readDisk(path string) (diskStatus, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return diskStatus{}, fmt.Errorf("statfs %s: %w", path, err)
	}
	return diskStatusFromStatfs(st.Blocks*uint64(st.Bsize), st.Bavail*uint64(st.Bsize)), nil
}

// healthTargets lists the module health URLs nas checks for runtime: loopback ports on the
// appliance, compose service names in dev.
func healthTargets(runtime string) []struct {
	name string
	url  string
} {
	if runtime == "podman" {
		return []struct {
			name string
			url  string
		}{
			{name: "yaad", url: "http://127.0.0.1:8082/health"},
			{name: "hath", url: "http://127.0.0.1:8083/health"},
			{name: "dwar", url: "http://127.0.0.1:8081/health"},
			{name: "ghar", url: "http://127.0.0.1:8084/health"},
			{name: "chaavi", url: "http://127.0.0.1:8085/health"},
		}
	}
	return []struct {
		name string
		url  string
	}{
		{name: "yaad", url: "http://yaad:8080/health"},
		{name: "hath", url: "http://hath:8080/health"},
		{name: "dwar", url: "http://dwar:8080/health"},
		{name: "ghar", url: "http://ghar:8080/health"},
		{name: "chaavi", url: "http://chaavi:8080/health"},
	}
}

// handleStatus is GET /status: uptime, module health, state and physical disks, and the
// cached CPU, memory and GPU metrics. Disk read failures are reported in errors.
func handleStatus(w http.ResponseWriter, _ *http.Request, started time.Time, runtime, stateDir string) {
	targets := healthTargets(runtime)
	services := make([]serviceStatus, 0, len(targets))
	client := &http.Client{Timeout: 2 * time.Second}
	for _, t := range targets {
		resp, err := client.Get(t.url)
		healthy := false
		if err == nil {
			healthy = resp.StatusCode == http.StatusOK
			resp.Body.Close()
		}
		services = append(services, serviceStatus{Name: t.name, Healthy: healthy})
	}
	services = append(services, serviceStatus{Name: "nas", Healthy: true})

	disk, diskErr := readDisk(stateDir)
	errs := []string{}
	if diskErr != nil {
		errs = append(errs, diskErr.Error())
	}
	disks, disksErr := readDisks()
	if disksErr != nil {
		errs = append(errs, disksErr.Error())
		disks = []diskVolumeStatus{}
	}
	if disks == nil {
		disks = []diskVolumeStatus{}
	}
	if len(disks) == 0 && disk.TotalBytes > 0 {
		disks = []diskVolumeStatus{{
			Name:        "state",
			Mount:       stateDir,
			FreeBytes:   disk.FreeBytes,
			TotalBytes:  disk.TotalBytes,
			UsedPercent: disk.UsedPercent,
		}}
	}

	m := currentMetrics()
	writeJSON(w, http.StatusOK, statusResponse{
		UptimeSeconds: int64(time.Since(started).Seconds()),
		Services:      services,
		Disk:          disk,
		Disks:         disks,
		CPU:           m.CPU,
		Memory:        m.Memory,
		GPU:           m.GPU,
		Errors:        errs,
	})
}
