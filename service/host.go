package main

import (
	"errors"
	"fmt"
	"github.com/dadi-os/nas/service/helpers"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
)

const (
	defaultRunDir  = "/run/dadi"
	dadiUsername   = "dadi"
	tmuxSocketName = "tmux.sock"
)

// errOwnerMissing is user-attributed work on a box whose DADI_OWNER account does not exist yet.
var errOwnerMissing = errors.New("owner account missing")

// account is a box login Nas acts as: its ids, its supplementary groups and its home. The zero
// account, off the appliance, is the process's own user.
type account struct {
	name   string
	uid    int
	gid    int
	groups []int
	home   string
}

type hostRuntime struct {
	stateDir string
	// ownerHome is the tree Nas serves: the owner's home ($DADI_OWNER_HOME).
	ownerHome string
	// owner is the account user-attributed work runs as on the appliance (DADI_OWNER, ankur).
	owner string
	// agent is the dadi account: helpers, agents, Chromium and unattributed work run as it.
	agent account
	// helperCache is the helpers' own folder (helpers.Workspace.Cache): .cache/dadi-helpers in dadi's
	// home on the appliance, under the state dir elsewhere. It is never in the owner's home.
	helperCache string
	// browsersDir holds the old per-agent Chromium folders; BRIDGE: dropped with browser.MigrateLegacyProfiles.
	browsersDir string
	runDir      string
	// tmuxSocket is the helpers' tmux server (as dadi), userTmuxSocket the user's terminal tabs'
	// (as the owner); each sits in a folder of its own account under the root-owned runDir.
	tmuxSocket     string
	userTmuxSocket string
	runtime        string // "podman" | "compose"
	switchUser     bool
	dadiUID        int
	dadiGID        int
}

// newHostRuntime builds the host agent surface over the state dir and ownerHome, the owner's home
// ($DADI_OWNER_HOME), which must exist.
func newHostRuntime(state stateConfig, ownerHome string) (*hostRuntime, error) {
	stateDir := state.dir
	if resolved, err := filepath.EvalSymlinks(stateDir); err == nil {
		stateDir = resolved
	}
	ownerHome, err := filepath.EvalSymlinks(ownerHome)
	if err != nil {
		return nil, fmt.Errorf("DADI_OWNER_HOME: %w", err)
	}
	fi, err := os.Stat(ownerHome)
	if err != nil {
		return nil, fmt.Errorf("DADI_OWNER_HOME: %w", err)
	}
	if !fi.IsDir() {
		return nil, fmt.Errorf("DADI_OWNER_HOME %s is not a directory", ownerHome)
	}
	h := &hostRuntime{
		stateDir:    stateDir,
		ownerHome:   ownerHome,
		owner:       state.owner,
		browsersDir: filepath.Join(stateDir, "browsers"),
		runtime:     state.runtime,
		switchUser:  state.runtime == "podman",
		dadiUID:     -1,
		dadiGID:     -1,
	}
	if h.switchUser {
		if h.agent, err = lookupAccount(dadiUsername); err != nil {
			return nil, err
		}
		h.dadiUID, h.dadiGID = h.agent.uid, h.agent.gid
		h.helperCache = filepath.Join(h.agent.home, ".cache", "dadi-helpers")
	} else {
		h.helperCache = filepath.Join(stateDir, "helper-cache")
	}
	if err := h.ensureDirs(); err != nil {
		return nil, err
	}
	return h, nil
}

// lookupAccount reads name's ids, groups and home from the account database.
func lookupAccount(name string) (account, error) {
	u, err := user.Lookup(name)
	if err != nil {
		return account{}, fmt.Errorf("lookup %s: %w", name, err)
	}
	a := account{name: name, home: u.HomeDir}
	if a.uid, err = strconv.Atoi(u.Uid); err != nil {
		return account{}, fmt.Errorf("parse uid of %s: %w", name, err)
	}
	if a.gid, err = strconv.Atoi(u.Gid); err != nil {
		return account{}, fmt.Errorf("parse gid of %s: %w", name, err)
	}
	ids, err := u.GroupIds()
	if err != nil {
		return account{}, fmt.Errorf("groups of %s: %w", name, err)
	}
	for _, id := range ids {
		gid, err := strconv.Atoi(id)
		if err != nil {
			return account{}, fmt.Errorf("parse group %s of %s: %w", id, name, err)
		}
		a.groups = append(a.groups, gid)
	}
	return a, nil
}

// accountFor is the account work attributed to by (the X-Dadi-By value) runs as: the owner for
// "user", the agent account (in the owner's group) for helpers and anything unattributed.
// Off the appliance it is the zero account. A missing owner is errOwnerMissing.
func (h *hostRuntime) accountFor(by string) (account, error) {
	if !h.switchUser {
		return account{}, nil
	}
	if by != "user" {
		return h.agent, nil
	}
	a, err := lookupAccount(h.owner)
	var unknown user.UnknownUserError
	if errors.As(err, &unknown) {
		return account{}, fmt.Errorf("%w: %s", errOwnerMissing, h.owner)
	}
	return a, err
}

// ensureDirs creates the run dir that holds the tmux socket folders, which the terminal hosts
// make and give to their accounts, and Nas's folders in the owner's home. The run dir stays the
// process user's, so neither account can replace the other's socket folder. On macOS a too-long
// tmux socket path moves the run dir under the temp dir.
func (h *hostRuntime) ensureDirs() error {
	if h.runtime == "podman" {
		h.runDir = defaultRunDir
	} else {
		h.runDir = filepath.Join(h.stateDir, "run")
	}
	if err := os.MkdirAll(h.runDir, 0o755); err != nil {
		return fmt.Errorf("mkdir run dir %s: %w", h.runDir, err)
	}
	if runtime.GOOS == "darwin" && len(filepath.Join(h.runDir, "helpers", tmuxSocketName)) > 100 {
		h.runDir = filepath.Join(os.TempDir(), fmt.Sprintf("dadi-tmux-%d", os.Getpid()))
		if err := os.MkdirAll(h.runDir, 0o755); err != nil {
			return fmt.Errorf("mkdir short run dir: %w", err)
		}
	}
	h.tmuxSocket = filepath.Join(h.runDir, "helpers", tmuxSocketName)
	h.userTmuxSocket = filepath.Join(h.runDir, "user", tmuxSocketName)
	return h.ensureBoxDirs()
}

// ensureBoxDirs makes, as dadi, the folders Nas and its helpers write to: downloads in the
// owner's home and the helpers' cache in dadi's. On the appliance what earlier builds made there as
// root then goes to dadi (handToDadi), in the background: the folders are on the home disk, a
// spinning one, where reading every entry cold takes seconds, and Nas did not listen until it was
// done.
func (h *hostRuntime) ensureBoxDirs() error {
	dirs := []string{filepath.Join(h.ownerHome, helpers.DownloadsDir), h.helperCache}
	for _, dir := range dirs {
		if err := h.asDadi(func() error { return os.MkdirAll(dir, 0o775) }); err != nil {
			return fmt.Errorf("mkdir %s: %w", dir, err)
		}
	}
	if h.switchUser {
		go func() {
			for _, dir := range dirs {
				if err := h.handToDadi(dir); err != nil {
					slog.Error("what root made in a folder of dadi's was not all given to dadi", "code", CodeInternal, "dir", dir, "err", err)
				}
			}
		}()
	}
	return nil
}

// handToDadi gives everything under dir that root owns to dadi, since the terminal helper's shell
// runs as dadi and could not use it; other owners are kept. An entry removed meanwhile is skipped.
func (h *hostRuntime) handToDadi(dir string) error {
	return filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		info, err := d.Info()
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if st, ok := info.Sys().(*syscall.Stat_t); !ok || st.Uid != 0 {
			return nil
		}
		if err := h.chownDadi(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return nil
	})
}

// chownDadi gives path to dadi on the appliance and does nothing elsewhere. In the owner's home
// the group stays as it is (the owner's, from the home's setgid folders).
func (h *hostRuntime) chownDadi(path string) error {
	if !h.switchUser {
		return nil
	}
	gid := h.dadiGID
	if pathUnderPrefix(path, h.ownerHome) {
		gid = -1
	}
	return os.Lchown(path, h.dadiUID, gid)
}

// asDadi runs fn with dadi's filesystem identity on the appliance, so what it creates is
// dadi's, and runs it as the process user elsewhere.
func (h *hostRuntime) asDadi(fn func() error) error {
	return h.asAccount(h.agent, fn)
}

// asAccount runs fn with a's filesystem uid, gid and supplementary groups on the appliance,
// so the kernel checks and owns what fn touches as a, and runs it as the process user elsewhere.
func (h *hostRuntime) asAccount(a account, fn func() error) error {
	if !h.switchUser {
		return fn()
	}
	var fnErr error
	if err := asFSUser(a.uid, a.gid, a.groups, func() { fnErr = fn() }); err != nil {
		return err
	}
	return fnErr
}

// runAs makes cmd start as a on the appliance, with a's ids and groups and nothing else of a
// login, and leaves it the process user's elsewhere. A child started inside asAccount is not a's
// without it: exec gives a process the filesystem identity of its effective user, which is Nas's.
func (h *hostRuntime) runAs(cmd *exec.Cmd, a account) {
	if !h.switchUser {
		return
	}
	groups := make([]uint32, len(a.groups))
	for i, g := range a.groups {
		groups[i] = uint32(g)
	}
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Credential = &syscall.Credential{Uid: uint32(a.uid), Gid: uint32(a.gid), Groups: groups}
}

// defaultCwd is used when terminal / glob / grep omit cwd (the owner's home).
func (h *hostRuntime) defaultCwd() string {
	return h.ownerHome
}

// writeProtectedPrefixes are OS trees and the whole dadiOS state dir, which agents
// must not modify via the filesystem API. Reads remain allowed.
func (h *hostRuntime) writeProtectedPrefixes() []string {
	prefixes := []string{
		"/usr",
		"/boot",
		"/etc",
		"/lib",
		"/lib64",
		"/bin",
		"/sbin",
		"/root",
		"/var/lib/containers",
	}
	if runtime.GOOS == "darwin" {
		prefixes = append(prefixes, "/System", "/Library")
	}
	return append(prefixes, h.stateDir)
}

// pathUnderPrefix reports whether path is prefix or inside it.
func pathUnderPrefix(path, prefix string) bool {
	path = filepath.Clean(path)
	prefix = filepath.Clean(prefix)
	if path == prefix {
		return true
	}
	sep := string(os.PathSeparator)
	return strings.HasPrefix(path, prefix+sep)
}

// isWriteProtected reports whether path is under a write-protected prefix, either as
// written or as the prefix resolves through symlinks.
func (h *hostRuntime) isWriteProtected(path string) bool {
	path = filepath.Clean(path)
	for _, prefix := range h.writeProtectedPrefixes() {
		if pathUnderPrefix(path, prefix) {
			return true
		}
		if resolved, err := filepath.EvalSymlinks(prefix); err == nil && pathUnderPrefix(path, resolved) {
			return true
		}
	}
	return false
}

// command returns an *exec.Cmd that runs as dadi on the appliance.
func (h *hostRuntime) command(name string, args ...string) *exec.Cmd {
	return h.commandAs(h.agent, name, args...)
}

// commandAs returns an *exec.Cmd that runs as a on the appliance (runuser, which also sets a's
// groups) and as the process user elsewhere.
func (h *hostRuntime) commandAs(a account, name string, args ...string) *exec.Cmd {
	if h.switchUser {
		full := append([]string{"-u", a.name, "--", name}, args...)
		return exec.Command("runuser", full...)
	}
	return exec.Command(name, args...)
}
