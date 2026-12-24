package main

import (
	"errors"
	"net/http"
	"os"
	"os/user"
	"path/filepath"
	"testing"
)

func TestTheBoxTreeIsServedWhenItExists(t *testing.T) {
	box, legacy := t.TempDir(), t.TempDir()
	host, err := newHostRuntime(stateConfig{dir: t.TempDir(), runtime: "compose", legacyHome: legacy}, box)
	if err != nil {
		t.Fatal(err)
	}
	want, _ := filepath.EvalSymlinks(box)
	if host.boxDir != want || !host.shared {
		t.Fatalf("served %s shared=%v, want the box tree %s shared", host.boxDir, host.shared, want)
	}
	for _, dir := range []string{"Inbox/Downloads", ".cache/dadi-helpers"} {
		if _, err := os.Stat(filepath.Join(want, dir)); err != nil {
			t.Fatalf("%s not made in the box tree: %v", dir, err)
		}
	}
}

func TestBridgeServesTheLegacyHomeAsDadiUntilTheBoxTreeExists(t *testing.T) {
	legacy := t.TempDir()
	missing := filepath.Join(t.TempDir(), "box")
	host, err := newHostRuntime(stateConfig{dir: t.TempDir(), runtime: "compose", legacyHome: legacy}, missing)
	if err != nil {
		t.Fatal(err)
	}
	want, _ := filepath.EvalSymlinks(legacy)
	if host.boxDir != want || host.shared {
		t.Fatalf("served %s shared=%v, want the legacy home %s, not shared", host.boxDir, host.shared, want)
	}
	if _, err := os.Stat(missing); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the bridge must not create the box tree: %v", err)
	}
	if host.defaultCwd() != want {
		t.Fatalf("default cwd %s, want %s", host.defaultCwd(), want)
	}

	host.switchUser, host.owner, host.agent = true, "someone", account{name: dadiUsername}
	if a, err := host.accountFor("user"); err != nil || a.name != dadiUsername {
		t.Fatalf("user work under the bridge runs as %q (%v), want dadi as before", a.name, err)
	}
}

func TestAMissingBoxTreeWithoutALegacyHomeStopsNas(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "box")
	if _, err := newHostRuntime(stateConfig{dir: t.TempDir(), runtime: "compose"}, missing); err == nil {
		t.Fatal("started without a box tree")
	}
}

func TestUserWorkRunsAsTheOwnerAndEverythingElseAsDadi(t *testing.T) {
	me, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	host := &hostRuntime{switchUser: true, shared: true, owner: me.Username, agent: account{name: dadiUsername}}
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
	host := &hostRuntime{switchUser: true, shared: true, owner: "no-such-account-dadi-test", agent: account{name: dadiUsername}, boxDir: t.TempDir()}
	if _, err := host.accountFor("user"); !errors.Is(err, errOwnerMissing) {
		t.Fatalf("got %v, want errOwnerMissing", err)
	}
	mux := http.NewServeMux()
	newFSHost(host).register(mux)
	code, body := fsCall(mux, http.MethodPost, "/fs/write", map[string]any{"path": filepath.Join(host.boxDir, "a.txt"), "content": "x"}, "user")
	if code != http.StatusServiceUnavailable || errorType(t, body) != CodeOwnerMissing {
		t.Fatalf("got %d %s, want 503 owner_missing", code, body)
	}
	if _, err := os.Stat(filepath.Join(host.boxDir, "a.txt")); !errors.Is(err, os.ErrNotExist) {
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
