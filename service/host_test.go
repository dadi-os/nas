package main

import (
	"errors"
	"io/fs"
	"net/http"
	"os"
	"os/user"
	"path/filepath"
	"syscall"
	"testing"
)

func TestTheOwnersHomeIsServed(t *testing.T) {
	home := t.TempDir()
	host, err := newHostRuntime(stateConfig{dir: t.TempDir(), runtime: "compose"}, home)
	if err != nil {
		t.Fatal(err)
	}
	want, _ := filepath.EvalSymlinks(home)
	if host.ownerHome != want || host.defaultCwd() != want {
		t.Fatalf("served %s (cwd %s), want the owner's home %s", host.ownerHome, host.defaultCwd(), want)
	}
	if _, err := os.Stat(filepath.Join(want, "Inbox", "Downloads")); err != nil {
		t.Fatalf("downloads folder not made in the owner's home: %v", err)
	}
	if pathUnderPrefix(host.helperCache, want) {
		t.Fatalf("the helpers' cache %s is in the owner's home", host.helperCache)
	}
	if _, err := os.Stat(host.helperCache); err != nil {
		t.Fatalf("helpers' cache not made: %v", err)
	}
}

func TestAMissingOwnersHomeStopsNas(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "ankur")
	if _, err := newHostRuntime(stateConfig{dir: t.TempDir(), runtime: "compose"}, missing); err == nil {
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

func TestANewFileIsGroupWritableOnlyInAGroupWritableFolder(t *testing.T) {
	_, mux, root := testFSEnv(t)
	shared, top := filepath.Join(root, "Documents"), root
	if err := os.MkdirAll(shared, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(shared, 0o775); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(top, 0o750); err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]fs.FileMode{filepath.Join(shared, "new.txt"): 0o664, filepath.Join(top, ".npmrc"): 0o644} {
		if code, body := fsCall(mux, http.MethodPost, "/fs/write", map[string]any{"path": path, "content": "x"}, "user"); code != http.StatusOK {
			t.Fatalf("write %s: %d %s", path, code, body)
		}
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != want {
			t.Fatalf("new file %s mode %o, want %o", path, info.Mode().Perm(), want)
		}
	}
}

// What root made in the helpers' cache goes to dadi, with dadi's group outside the owner's home and
// the group left alone inside it; what another account made is kept. Giving files away needs root,
// which the tests have in CI's container.
func TestWhatRootMadeInAFolderOfDadisGoesToDadi(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root to give files away")
	}
	const dadiUID, dadiGID, other = 23456, 23457, 34567
	home, cache := t.TempDir(), t.TempDir()
	host := &hostRuntime{switchUser: true, ownerHome: home, dadiUID: dadiUID, dadiGID: dadiGID}
	owned := func(p string) (uint32, uint32) {
		t.Helper()
		info, err := os.Lstat(p)
		if err != nil {
			t.Fatal(err)
		}
		st := info.Sys().(*syscall.Stat_t)
		return st.Uid, st.Gid
	}
	for _, dir := range []string{home, cache} {
		if err := os.MkdirAll(filepath.Join(dir, "sub"), 0o755); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"sub/root-made", "theirs"} {
			if err := os.WriteFile(filepath.Join(dir, name), nil, 0o644); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Lchown(filepath.Join(dir, "theirs"), other, other); err != nil {
			t.Fatal(err)
		}
		if err := host.handToDadi(dir); err != nil {
			t.Fatal(err)
		}
		if uid, gid := owned(filepath.Join(dir, "theirs")); uid != other || gid != other {
			t.Errorf("%s: another account's file went to %d:%d", dir, uid, gid)
		}
	}
	if uid, gid := owned(filepath.Join(cache, "sub", "root-made")); uid != dadiUID || gid != dadiGID {
		t.Errorf("in the cache a root-made file is %d:%d, want dadi %d:%d", uid, gid, dadiUID, dadiGID)
	}
	if uid, gid := owned(filepath.Join(home, "sub", "root-made")); uid != dadiUID || gid != 0 {
		t.Errorf("in the owner's home a root-made file is %d:%d, want dadi %d and its group kept", uid, gid, dadiUID)
	}
}
