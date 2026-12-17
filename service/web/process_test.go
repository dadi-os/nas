package web

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestChromiumArgsAreHeadlessAndLoopbackOnly(t *testing.T) {
	s, _ := NewSupervisor(ProcessConfig{Bin: "chromium", WebDir: "/w"})
	args := strings.Join(s.chromiumArgs("/w/profiles/w-1", 9411), " ")
	for _, want := range []string{"--headless=new", "--remote-debugging-port=9411 ", "--remote-debugging-address=127.0.0.1",
		"--user-data-dir=/w/profiles/w-1", "--js-flags=--max-old-space-size=1024", "--disable-component-update", "--disable-sync"} {
		if !strings.Contains(args+" ", want) {
			t.Errorf("missing %s in %s", want, args)
		}
	}
	if strings.Contains(args, "--no-sandbox") {
		t.Error("no-sandbox only when configured")
	}
	s.cfg.NoSandbox = true
	if !strings.Contains(strings.Join(s.chromiumArgs("/p", 9411), " "), "--no-sandbox") {
		t.Error("compose needs --no-sandbox")
	}
}

func TestCommandWrapsRunuserAndNamedScope(t *testing.T) {
	s, _ := NewSupervisor(ProcessConfig{Bin: "chromium-browser", WebDir: "/w", Appliance: true, RunAs: &RunAs{User: "dadi"}})
	argv := strings.Join(s.command(12, []string{"--x"}), " ")
	want := "systemd-run --scope --quiet --collect --slice=dadi-browsers.slice --unit=dadi-browser-12 -- runuser -u dadi -- setsid chromium-browser --x"
	if argv != want {
		t.Fatalf("%s", argv)
	}
	s, _ = NewSupervisor(ProcessConfig{Bin: "chromium", WebDir: "/w"})
	if got := strings.Join(s.command(12, nil), " "); got != "chromium" {
		t.Fatalf("dev runs Chromium directly: %s", got)
	}
	if ProcessCgroup("/sys/fs/cgroup/dadi.slice/dadi-browsers.slice", 12) != "/sys/fs/cgroup/dadi.slice/dadi-browsers.slice/dadi-browser-12.scope" {
		t.Fatal("scope cgroup path")
	}
}

func TestSlotsAreLowestFree(t *testing.T) {
	s, _ := NewSupervisor(ProcessConfig{Bin: "c", WebDir: "/w"})
	a, _ := s.allocate("w-1")
	b, _ := s.allocate("w-2")
	delete(s.slots, a)
	c, _ := s.allocate("w-3")
	if a != slotMin || b != slotMin+1 || c != a {
		t.Fatalf("%d %d %d", a, b, c)
	}
}

func TestCgroupMemoryUsesTheLowerLimit(t *testing.T) {
	dir := t.TempDir()
	write := func(name, v string) { os.WriteFile(filepath.Join(dir, name), []byte(v+"\n"), 0o644) }
	write("memory.current", "100")
	write("memory.high", "max")
	write("memory.max", "max")
	u, err := CgroupMemory(dir).Read()
	if err != nil || !u.Unlimited || !u.hasRoom(1<<60) {
		t.Fatalf("%+v %v", u, err)
	}
	write("memory.high", "800")
	write("memory.max", "1000")
	u, _ = CgroupMemory(dir).Read()
	if u.Limit != 800 || u.hasRoom(701) || !u.hasRoom(700) || !u.underPressure() == (100 > 720) {
		t.Fatalf("%+v", u)
	}
	write("memory.high", "junk")
	if _, err := CgroupMemory(dir).Read(); err == nil {
		t.Fatal("garbage must be an error")
	}
}
