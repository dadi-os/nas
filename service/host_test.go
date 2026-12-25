package main

import (
	"errors"
	"net/http"
	"os"
	"os/user"
	"path/filepath"
	"testing"
)

func TestTheOwnersHomeIsServed(t *testing.T) {
	home, legacy := t.TempDir(), t.TempDir()
	host, err := newHostRuntime(stateConfig{dir: t.TempDir(), runtime: "compose", legacyTree: legacy}, home)
	if err != nil {
		t.Fatal(err)
	}
	want, _ := filepath.EvalSymlinks(home)
	if host.ownerHome != want || host.defaultCwd() != want {
		t.Fatalf("served %s (cwd %s), want the owner's home %s", host.ownerHome, host.defaultCwd(), want)
	}
	for _, dir := range []string{"Inbox/Downloads", ".cache/dadi-helpers"} {
		if _, err := os.Stat(filepath.Join(want, dir)); err != nil {
			t.Fatalf("%s not made in the owner's home: %v", dir, err)
		}
	}
}

func TestBridgeServesTheLegacyTreeWhileItHoldsTheFolders(t *testing.T) {
	home, legacy := t.TempDir(), t.TempDir()
	if err := os.Mkdir(filepath.Join(legacy, "Inbox"), 0o775); err != nil {
		t.Fatal(err)
	}
	host, err := newHostRuntime(stateConfig{dir: t.TempDir(), runtime: "compose", legacyTree: legacy}, home)
	if err != nil {
		t.Fatal(err)
	}
	want, _ := filepath.EvalSymlinks(legacy)
	if host.ownerHome != want || host.defaultCwd() != want {
		t.Fatalf("served %s, want the legacy tree %s while it holds Inbox", host.ownerHome, want)
	}
	if entries, _ := os.ReadDir(home); len(entries) != 0 {
		t.Fatalf("the bridge made folders in the owner's home, where the live move puts the six: %v", entries)
	}
	host.switchUser, host.owner, host.agent = true, "someone", account{name: dadiUsername}
	if _, err := host.accountFor("user"); !errors.Is(err, errOwnerMissing) {
		t.Fatalf("user work under the bridge must still run as the owner: %v", err)
	}
}

func TestAnEmptiedLegacyTreeIsNoLongerServed(t *testing.T) {
	home, legacy := t.TempDir(), t.TempDir()
	if err := os.Symlink(home, filepath.Join(legacy, "Inbox")); err != nil {
		t.Fatal(err)
	}
	host, err := newHostRuntime(stateConfig{dir: t.TempDir(), runtime: "compose", legacyTree: legacy}, home)
	if err != nil {
		t.Fatal(err)
	}
	if want, _ := filepath.EvalSymlinks(home); host.ownerHome != want {
		t.Fatalf("served %s, want the owner's home %s once the legacy tree holds no real Inbox", host.ownerHome, want)
	}
}

func TestAMissingOwnersHomeStopsNas(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "ankur")
	if _, err := newHostRuntime(stateConfig{dir: t.TempDir(), runtime: "compose", legacyTree: t.TempDir()}, missing); err == nil {
		t.Fatal("started without the owner's home")
	}
}

func TestUserWorkRunsAsTheOwnerAndEverythingElseAsDadi(t *testing.T) {
	me, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	host := &hostRuntime{switchUser: true, owner: me.Username, agent: account{name: dadiUsername}}
	for by, want := range map[string]string{"user": me.Username, "helper:t1": dadiUsername, "": dadiUsername, "unknown": dadiUsername} {
		a, err := host.accountFor(by)
		if err != nil {
			t.Fatalf("%q: %v", by, err)
		}
		if a.name != want {
			t.Fatalf("%q runs as %q, want %q", by, a.name, want)
		}
	}
	owner, _ := host.accountFor("user")
	if owner.home == "" || owner.uid < 0 {
		t.Fatalf("owner account incomplete: %+v", owner)
	}
}

func TestUserWorkWithoutTheOwnerAccountIsOwnerMissing(t *testing.T) {
	host := &hostRuntime{switchUser: true, owner: "no-such-account-dadi-test", agent: account{name: dadiUsername}, ownerHome: t.TempDir()}
	if _, err := host.accountFor("user"); !errors.Is(err, errOwnerMissing) {
		t.Fatalf("got %v, want errOwnerMissing", err)
	}
	mux := http.NewServeMux()
	newFSHost(host).register(mux)
	code, body := fsCall(mux, http.MethodPost, "/fs/write", map[string]any{"path": filepath.Join(host.ownerHome, "a.txt"), "content": "x"}, "user")
	if code != http.StatusServiceUnavailable || errorType(t, body) != CodeOwnerMissing {
		t.Fatalf("got %d %s, want 503 owner_missing", code, body)
	}
	if _, err := os.Stat(filepath.Join(host.ownerHome, "a.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the write happened anyway")
	}
}

func TestANewFileIsGroupWritable(t *testing.T) {
	_, mux, root := testFSEnv(t)
	path := filepath.Join(root, "Documents", "new.txt")
	if code, body := fsCall(mux, http.MethodPost, "/fs/write", map[string]any{"path": path, "content": "x"}, "user"); code != http.StatusOK {
		t.Fatalf("write: %d %s", code, body)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o664 {
		t.Fatalf("new file mode %o, want 664", info.Mode().Perm())
	}
}
