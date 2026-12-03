package browser

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// browserReserve is the memory one more browser is expected to need: Chromium with its
// renderers and an Xvfb on a heavy page.
const browserReserve = 800 << 20

// cgroupMemory is a cgroup's memory limit and use, in bytes. Max is the lower of memory.high,
// above which the kernel throttles the cgroup's processes, and memory.max, above which they are
// killed: a browser admitted past the throttle point stalls every browser in the pool. Unlimited
// means neither is set.
type cgroupMemory struct {
	Max       int64
	Current   int64
	Unlimited bool
}

// readCgroup reads memory.max, memory.high and memory.current of the cgroup at dir.
func readCgroup(dir string) (cgroupMemory, error) {
	var out cgroupMemory
	maxRaw, err := os.ReadFile(filepath.Join(dir, "memory.max"))
	if err != nil {
		return out, fmt.Errorf("read cgroup memory limit: %w", err)
	}
	highRaw, err := os.ReadFile(filepath.Join(dir, "memory.high"))
	if err != nil {
		return out, fmt.Errorf("read cgroup memory throttle limit: %w", err)
	}
	curRaw, err := os.ReadFile(filepath.Join(dir, "memory.current"))
	if err != nil {
		return out, fmt.Errorf("read cgroup memory use: %w", err)
	}
	out.Unlimited = true
	for _, f := range []struct{ name, raw string }{{"memory.max", string(maxRaw)}, {"memory.high", string(highRaw)}} {
		v := strings.TrimSpace(f.raw)
		if v == "max" {
			continue
		}
		n, perr := strconv.ParseInt(v, 10, 64)
		if perr != nil {
			return out, fmt.Errorf("parse %s/%s: %w", dir, f.name, perr)
		}
		if out.Unlimited || n < out.Max {
			out.Max, out.Unlimited = n, false
		}
	}
	if out.Current, err = strconv.ParseInt(strings.TrimSpace(string(curRaw)), 10, 64); err != nil {
		return out, fmt.Errorf("parse %s/memory.current: %w", dir, err)
	}
	return out, nil
}

// hasRoom reports whether the cgroup can take need more bytes under its limit.
func (m cgroupMemory) hasRoom(need int64) bool {
	return m.Unlimited || m.Current+need <= m.Max
}
