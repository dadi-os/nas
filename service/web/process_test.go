package web

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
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
	argv := strings.Join(s.command(12, "dadi-browser-12-x-1", []string{"--x"}), " ")
	want := "systemd-run --scope --quiet --collect --slice=dadi-browsers.slice --unit=dadi-browser-12-x-1 -- runuser -u dadi -- setsid chromium-browser --x"
	if argv != want {
		t.Fatalf("%s", argv)
	}
	s, _ = NewSupervisor(ProcessConfig{Bin: "chromium", WebDir: "/w"})
	if got := strings.Join(s.command(12, "u", nil), " "); got != "chromium" {
		t.Fatalf("dev runs Chromium directly: %s", got)
	}
}

func TestScopeUnitNamesAreNeverReusedOnASlot(t *testing.T) {
	at := time.Date(2026, 12, 17, 3, 0, 0, 0, time.UTC)
	a, b := scopeUnit(12, 1, at), scopeUnit(12, 2, at)
	if a == b || !strings.HasPrefix(a, "dadi-browser-12-") {
		t.Fatalf("%q %q", a, b)
	}
	if scopeUnit(12, 1, at.Add(time.Second)) == a {
		t.Fatal("a restarted Nas starts its launch count again and must still differ")
	}
}

func TestSlotsAreLowestFree(t *testing.T) {
	s, _ := NewSupervisor(ProcessConfig{Bin: "c", WebDir: "/w"})
	s.portFree = func(int) bool { return true }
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
	write("memory.stat", "anon 40\ninactive_file 0\n")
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
	write("memory.current", "800")
	write("memory.stat", "anon 100\nfile 700\ninactive_file 650\n")
	if u, err := CgroupMemory(dir).Read(); err != nil || u.Current != 150 || u.underPressure() {
		t.Fatalf("page cache the kernel can drop is not pressure: %+v %v", u, err)
	}
	write("memory.stat", "anon 100\n")
	if _, err := CgroupMemory(dir).Read(); err == nil {
		t.Fatal("a memory.stat without inactive_file must be an error")
	}
	write("memory.stat", "inactive_file 0\n")
	write("memory.high", "junk")
	if _, err := CgroupMemory(dir).Read(); err == nil {
		t.Fatal("garbage must be an error")
	}
}

// A browser that is gone when it is asked to close (it crashed, or was stopped with its scope) is a
// close that is done: only one that still runs and does not answer is reported.
func TestClosingABrowserThatIsAlreadyGoneReportsNothing(t *testing.T) {
	logs := captureLogs(t)
	gone := "--user-data-dir=" + filepath.Join(t.TempDir(), "gone")
	closeBrowser("w-gone", "http://127.0.0.1:1", gone)
	if strings.Contains(logs.String(), LogCloseFailed) {
		t.Fatalf("a browser that had exited was reported: %s", logs)
	}

	deaf := "--user-data-dir=" + filepath.Join(t.TempDir(), "deaf")
	cmd := exec.Command("sh", "-c", "sleep 30; : "+deaf)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	deadline := time.Now().Add(5 * time.Second)
	for len(findPIDs(deaf)) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the stand-in process is not listed")
		}
		time.Sleep(20 * time.Millisecond)
	}
	closeBrowser("w-deaf", "http://127.0.0.1:1", deaf)
	if !strings.Contains(logs.String(), LogCloseFailed) || !strings.Contains(logs.String(), "w-deaf") {
		t.Fatalf("a running browser that did not answer was not reported: %s", logs)
	}
}
