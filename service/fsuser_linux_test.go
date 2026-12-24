//go:build linux

package main

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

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
