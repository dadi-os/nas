//go:build linux

package main

import (
	"errors"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// ripgrep is a child process, and a child of Nas is root unless it is started as the caller's
// account: a caller on the box must not read through /fs/grep what the agent account cannot.
func TestGrepReadsAsTheCallerNotAsNas(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("switching accounts needs root")
	}
	if _, err := exec.LookPath("rg"); err != nil {
		t.Skip("rg is not installed")
	}
	const nobody = 65534
	dir, err := os.MkdirTemp("", "grepas-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	secret, open := filepath.Join(dir, "secret"), filepath.Join(dir, "open")
	if err := os.WriteFile(secret, []byte("rootonly-needle\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(open, []byte("public-needle\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	host := &hostRuntime{switchUser: true, ownerHome: dir, owner: "no-such-account-dadi-test", agent: account{name: dadiUsername, uid: nobody, gid: nobody}}
	mux := http.NewServeMux()
	newFSHost(host).register(mux)
	for cwd, want := range map[string]string{secret: `"matches":[]`, dir: "public-needle", open: "public-needle"} {
		code, body := fsCall(mux, http.MethodPost, "/fs/grep", map[string]any{"pattern": "needle", "cwd": cwd}, "")
		if strings.Contains(string(body), "rootonly-needle") {
			t.Fatalf("grep of %s as the agent account read a root-only file: %s", cwd, body)
		}
		if code != http.StatusOK || !strings.Contains(string(body), want) {
			t.Fatalf("grep of %s: got %d %s, want 200 with %s", cwd, code, body, want)
		}
	}
	if code, body := fsCall(mux, http.MethodPost, "/fs/grep", map[string]any{"pattern": "needle(", "cwd": open}, ""); code != http.StatusInternalServerError {
		t.Fatalf("a pattern ripgrep rejects: got %d %s, want 500", code, body)
	}
}

func TestAsFSUserChecksAndOwnsAsTheUser(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("switching filesystem ids needs root")
	}
	const nobody = 65534
	dir, err := os.MkdirTemp("", "fsuser-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	open := filepath.Join(dir, "open")
	closed := filepath.Join(dir, "closed")
	if err := os.Mkdir(open, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(open, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(closed, 0o700); err != nil {
		t.Fatal(err)
	}

	var made, denied error
	err = asFSUser(nobody, nobody, nil, func() {
		made = os.MkdirAll(filepath.Join(open, "a", "b"), 0o755)
		denied = os.WriteFile(filepath.Join(closed, "x"), []byte("x"), 0o644)
	})
	if err != nil {
		t.Fatal(err)
	}
	if made != nil {
		t.Fatalf("create in open dir: %v", made)
	}
	for _, p := range []string{filepath.Join(open, "a"), filepath.Join(open, "a", "b")} {
		fi, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if uid := fi.Sys().(*syscall.Stat_t).Uid; uid != nobody {
			t.Fatalf("%s owned by %d, want %d", p, uid, nobody)
		}
	}
	if !errors.Is(denied, fs.ErrPermission) {
		t.Fatalf("write into root-only dir: got %v, want permission denied", denied)
	}
	if err := os.WriteFile(filepath.Join(closed, "root"), []byte("x"), 0o644); err != nil {
		t.Fatalf("caller lost root after asFSUser: %v", err)
	}
}

func TestAsFSUserWritesThroughItsSupplementaryGroup(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("switching filesystem ids needs root")
	}
	const nobody, shared = 65534, 4242
	dir, err := os.MkdirTemp("", "fsgroup-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	tree := filepath.Join(dir, "box")
	if err := os.Mkdir(tree, 0o770); err != nil {
		t.Fatal(err)
	}
	if err := os.Chown(tree, 0, shared); err != nil {
		t.Fatal(err)
	}
	// Go's FileMode carries setgid as os.ModeSetgid; a raw 0o2000 bit is dropped by os.Chmod.
	if err := os.Chmod(tree, 0o770|os.ModeSetgid); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(tree); err != nil || fi.Mode()&os.ModeSetgid == 0 {
		t.Fatalf("tree is not setgid: %v %v", fi.Mode(), err)
	}

	var member, outsider error
	if err := asFSUser(nobody, nobody, []int{shared}, func() {
		member = os.WriteFile(filepath.Join(tree, "in"), []byte("x"), 0o664)
	}); err != nil {
		t.Fatal(err)
	}
	if err := asFSUser(nobody, nobody, nil, func() {
		outsider = os.WriteFile(filepath.Join(tree, "out"), []byte("x"), 0o664)
	}); err != nil {
		t.Fatal(err)
	}
	if member != nil {
		t.Fatalf("member of the tree's group could not write: %v", member)
	}
	if !errors.Is(outsider, fs.ErrPermission) {
		t.Fatalf("account outside the group: got %v, want permission denied", outsider)
	}
	fi, err := os.Stat(filepath.Join(tree, "in"))
	if err != nil {
		t.Fatal(err)
	}
	if st := fi.Sys().(*syscall.Stat_t); st.Uid != nobody || st.Gid != shared {
		t.Fatalf("file owned %d:%d, want %d:%d (setgid folder)", st.Uid, st.Gid, nobody, shared)
	}
	if err := os.WriteFile(filepath.Join(dir, "root-after"), []byte("x"), 0o600); err != nil {
		t.Fatalf("caller lost root after asFSUser: %v", err)
	}
}
