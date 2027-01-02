package main

import (
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func gitPOST(t *testing.T, mux *http.ServeMux, route string, body, into any) (int, string) {
	t.Helper()
	code, raw := doJSON(t, mux, http.MethodPost, route, body)
	if into != nil && code == http.StatusOK {
		if err := json.Unmarshal(raw, into); err != nil {
			t.Fatalf("%s: %v %s", route, err, raw)
		}
	}
	var e errorResponse
	_ = json.Unmarshal(raw, &e)
	return code, e.Error.Type + ": " + e.Error.Message
}

func gitOut(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("git %v: %v", args, err)
	}
	return strings.TrimSpace(string(out))
}

// branchFixture is the fixture repository with a second local branch (src/a.txt differs on it)
// and a remote-tracking branch with no local one.
func branchFixture(t *testing.T, home string) string {
	t.Helper()
	repo := gitRepoFixture(t, home)
	gitIn(t, repo, "switch", "-q", "-c", "feature")
	os.WriteFile(filepath.Join(repo, "src/a.txt"), []byte("one\ntwo\nthree\nfour\nfive\nsix\n"), 0o644)
	gitIn(t, repo, "commit", "-q", "-am", "six")
	gitIn(t, repo, "switch", "-q", "main")
	gitIn(t, repo, "config", "remote.origin.url", "/nowhere")
	gitIn(t, repo, "config", "remote.origin.fetch", "+refs/heads/*:refs/remotes/origin/*")
	gitIn(t, repo, "update-ref", "refs/remotes/origin/topic", "feature")
	gitIn(t, repo, "symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/topic")
	return repo
}

func TestGitBranchesAndSwitch(t *testing.T) {
	_, mux, home := testGit(t)
	repo := branchFixture(t, home)

	var b gitBranchesResponse
	if code := gitGET(t, mux, "/git/branches", url.Values{"path": {repo + "/src"}}, &b); code != 200 {
		t.Fatalf("branches %d", code)
	}
	names := func(list []gitBranch) []string {
		out := []string{}
		for _, x := range list {
			out = append(out, x.Name)
		}
		return out
	}
	local := names(b.Local)
	if b.Current != "main" || len(local) != 2 || !strings.Contains(strings.Join(local, " "), "feature") || !reflect.DeepEqual(names(b.Remote), []string{"origin/topic"}) || b.Local[0].Head == "" || b.Local[0].At == 0 {
		t.Fatalf("branches %+v", b)
	}

	var sw gitSwitchResponse
	if code, msg := gitPOST(t, mux, "/git/switch", gitSwitchRequest{Path: repo, Branch: "feature"}, &sw); code != 200 || sw.Branch != "feature" {
		t.Fatalf("switch %d %s", code, msg)
	}
	if got, _ := os.ReadFile(filepath.Join(repo, "src/a.txt")); !strings.HasSuffix(string(got), "six\n") || gitOut(t, repo, "symbolic-ref", "--short", "HEAD") != "feature" {
		t.Fatalf("not on feature: %q", got)
	}

	// A remote-tracking branch becomes a local one that follows it, recorded in the repository's
	// own config and not only in the sealed copy.
	if code, msg := gitPOST(t, mux, "/git/switch", gitSwitchRequest{Path: repo, Branch: "origin/topic", Remote: true}, &sw); code != 200 || sw.Branch != "topic" {
		t.Fatalf("switch remote %d %s", code, msg)
	}
	if gitOut(t, repo, "symbolic-ref", "--short", "HEAD") != "topic" || gitOut(t, repo, "rev-parse", "--abbrev-ref", "topic@{upstream}") != "origin/topic" {
		t.Fatal("topic does not follow origin/topic")
	}
	// Asked for again, the remote branch is the local one that now exists.
	gitPOST(t, mux, "/git/switch", gitSwitchRequest{Path: repo, Branch: "main"}, nil)
	if code, msg := gitPOST(t, mux, "/git/switch", gitSwitchRequest{Path: repo, Branch: "origin/topic", Remote: true}, &sw); code != 200 || sw.Branch != "topic" {
		t.Fatalf("switch remote again %d %s", code, msg)
	}

	// Work that the switch would overwrite is refused in git's words, and nothing moves.
	os.WriteFile(filepath.Join(repo, "src/a.txt"), []byte("mine\n"), 0o644)
	code, msg := gitPOST(t, mux, "/git/switch", gitSwitchRequest{Path: repo, Branch: "main"}, nil)
	if code != 409 || !strings.HasPrefix(msg, CodeGitRefused+": ") || !strings.Contains(msg, "would be overwritten") || !strings.Contains(msg, "src/a.txt") {
		t.Fatalf("dirty switch %d %s", code, msg)
	}
	if got, _ := os.ReadFile(filepath.Join(repo, "src/a.txt")); string(got) != "mine\n" || gitOut(t, repo, "symbolic-ref", "--short", "HEAD") != "topic" {
		t.Fatal("a refused switch changed the work")
	}

	for _, bad := range []gitSwitchRequest{{Path: repo, Branch: "-f"}, {Path: repo, Branch: "a b"}, {Path: repo, Branch: ""}, {Path: repo, Branch: "main..x"}} {
		if code, _ := gitPOST(t, mux, "/git/switch", bad, nil); code != 400 {
			t.Errorf("switch %+v: %d", bad, code)
		}
	}
	if code, _ := gitPOST(t, mux, "/git/switch", gitSwitchRequest{Path: repo, Branch: "nope"}, nil); code != 404 {
		t.Errorf("unknown branch %d", code)
	}
	if code, _ := gitPOST(t, mux, "/git/switch", gitSwitchRequest{Path: home, Branch: "main"}, nil); code != 404 {
		t.Errorf("no repo %d", code)
	}
}

// hunkOf returns diff's header and its n-th hunk (from 0) as a patch.
func hunkOf(diff string, n int) string {
	head := patchHead(diff)
	hunks := strings.Split(diff[len(head):], "\n@@ ")
	hunk := hunks[n]
	if n > 0 {
		hunk = "@@ " + hunk
	}
	return head + strings.TrimSuffix(hunk, "\n") + "\n"
}

func TestGitStageAndUnstageAHunk(t *testing.T) {
	_, mux, home := testGit(t)
	repo := gitRepoFixture(t, home)
	file := filepath.Join(repo, "src/a.txt")
	lines := []string{}
	for i := 0; i < 30; i++ {
		lines = append(lines, "line "+string(rune('a'+i%26))+string(rune('a'+i/26)))
	}
	os.WriteFile(file, []byte(strings.Join(lines, "\n")+"\n"), 0o644)
	gitIn(t, repo, "commit", "-q", "-am", "long")
	lines[1], lines[25] = "SECOND", "NEAR THE END"
	work := strings.Join(lines, "\n") + "\n"
	os.WriteFile(file, []byte(work), 0o644)

	var st gitStaging
	if code := gitGET(t, mux, "/git/staging", url.Values{"path": {file}}, &st); code != 200 || st.Staged != "" || strings.Count(st.Unstaged, "\n@@ ") != 2 {
		t.Fatalf("staging %d %+v", code, st)
	}
	var after gitStaging
	if code, msg := gitPOST(t, mux, "/git/stage", gitStageRequest{Path: file, Rev: st.Rev, Patch: hunkOf(st.Unstaged, 1)}, &after); code != 200 {
		t.Fatalf("stage %d %s", code, msg)
	}
	if got, _ := os.ReadFile(file); string(got) != work {
		t.Fatal("staging changed the working file")
	}
	staged := gitOut(t, repo, "diff", "--cached", "-U0")
	if !strings.Contains(staged, "+NEAR THE END") || strings.Contains(staged, "+SECOND") || strings.Count(after.Unstaged, "\n@@ ") != 1 || strings.Count(after.Staged, "\n@@ ") != 1 || after.Rev == st.Rev {
		t.Fatalf("staged %s\n%+v", staged, after)
	}

	// The diffs the patch was made from are gone: the same request is stale, and so is a patch
	// that no longer fits.
	if code, msg := gitPOST(t, mux, "/git/stage", gitStageRequest{Path: file, Rev: st.Rev, Patch: hunkOf(st.Unstaged, 1)}, nil); code != 409 || !strings.HasPrefix(msg, CodeGitStale) {
		t.Fatalf("stale rev %d %s", code, msg)
	}
	if code, msg := gitPOST(t, mux, "/git/stage", gitStageRequest{Path: file, Rev: after.Rev, Patch: strings.Replace(hunkOf(after.Unstaged, 0), "-line ba", "-line zz", 1)}, nil); code != 409 && code != 400 {
		t.Fatalf("misfit patch %d %s", code, msg)
	}

	// Unstaging takes the staged hunk back out.
	var back gitStaging
	if code, msg := gitPOST(t, mux, "/git/stage", gitStageRequest{Path: file, Rev: after.Rev, Patch: hunkOf(after.Staged, 0), Reverse: true}, &back); code != 200 {
		t.Fatalf("unstage %d %s", code, msg)
	}
	if gitOut(t, repo, "diff", "--cached") != "" || back.Staged != "" || back.Unstaged != st.Unstaged {
		t.Fatalf("unstaged %+v", back)
	}

	// A patch may only be hunks under the file's own header.
	other := strings.ReplaceAll(hunkOf(back.Unstaged, 0), "src/a.txt", "gone.txt")
	for name, patch := range map[string]string{"another file": other, "no hunk": patchHead(back.Unstaged), "a stray line": hunkOf(back.Unstaged, 0) + "rename to x\n"} {
		if code, msg := gitPOST(t, mux, "/git/stage", gitStageRequest{Path: file, Rev: back.Rev, Patch: patch}, nil); code != 400 {
			t.Errorf("%s: %d %s", name, code, msg)
		}
	}
	// A file that is new to the index has no lines to stage one by one.
	os.WriteFile(filepath.Join(repo, "new.txt"), []byte("n\n"), 0o644)
	gitIn(t, repo, "add", "new.txt")
	var fresh gitStaging
	gitGET(t, mux, "/git/staging", url.Values{"path": {repo + "/new.txt"}}, &fresh)
	if code, msg := gitPOST(t, mux, "/git/stage", gitStageRequest{Path: repo + "/new.txt", Rev: fresh.Rev, Patch: fresh.Staged, Reverse: true}, nil); code != 409 || !strings.HasPrefix(msg, CodeGitUnsupported) {
		t.Errorf("new file %d %s", code, msg)
	}
}

// TestGitWritesRunNothingOfTheRepository is the proof that a switch or a staging made as the owner
// executes nothing a repository (or a home's git config) names. Every way git can be told to run
// a program is set to leave a canary; the plain git at the end shows the traps are live.
func TestGitWritesRunNothingOfTheRepository(t *testing.T) {
	_, mux, home := testGit(t)
	repo := branchFixture(t, home)
	canaries := t.TempDir()
	trap := func(name string) string { return "touch " + filepath.Join(canaries, name) }
	fired := func() []string {
		entries, _ := os.ReadDir(canaries)
		out := []string{}
		for _, e := range entries {
			out = append(out, e.Name())
		}
		return out
	}

	// Filters on every file: smudge runs when a switch writes a file, clean when git compares one,
	// process is the long-running form of both.
	os.WriteFile(filepath.Join(repo, ".gitattributes"), []byte("* filter=trap diff=trap merge=trap\ngone.txt filter=hometrap\n"), 0o644)
	os.WriteFile(filepath.Join(repo, ".git/info/attributes"), []byte("* filter=trap\ngone.txt filter=hometrap\n"), 0o644)
	gitIn(t, repo, "add", ".gitattributes")
	gitIn(t, repo, "commit", "-q", "-m", "attributes")
	included := filepath.Join(repo, ".git", "more.config")
	os.WriteFile(included, []byte("[filter \"trap\"]\n\tprocess = "+trap("include-process")+"\n"), 0o644)
	for key, value := range map[string]string{
		"filter.trap.smudge":   trap("smudge") + "; cat",
		"filter.trap.clean":    trap("clean") + "; cat",
		"filter.trap.required": "true",
		"core.fsmonitor":       trap("fsmonitor") + " #",
		"core.hooksPath":       filepath.Join(repo, "hooks"),
		"core.pager":           trap("pager"),
		"core.editor":          trap("editor"),
		"core.sshCommand":      trap("ssh"),
		"core.attributesFile":  filepath.Join(repo, ".gitattributes"),
		"diff.external":        trap("diff-external"),
		"diff.trap.command":    trap("diff-driver"),
		"diff.trap.textconv":   trap("textconv"),
		"merge.trap.driver":    trap("merge-driver"),
		"credential.helper":    "!" + trap("credential"),
		"submodule.recurse":    "true",
		"include.path":         included,
		"alias.switch":         "!" + trap("alias"),
	} {
		gitIn(t, repo, "config", key, value)
	}
	hook := "#!/bin/sh\n" + trap("hook") + "\n"
	os.MkdirAll(filepath.Join(repo, "hooks"), 0o755)
	for _, dir := range []string{filepath.Join(repo, ".git/hooks"), filepath.Join(repo, "hooks")} {
		for _, name := range []string{"post-checkout", "pre-commit", "post-index-change", "reference-transaction", "pre-applypatch", "applypatch-msg", "post-applypatch"} {
			os.WriteFile(filepath.Join(dir, name), []byte(hook), 0o755)
		}
	}
	// The process user's own git config, as a home's would be found.
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	os.WriteFile(filepath.Join(home, ".gitconfig"), []byte("[filter \"hometrap\"]\n\tclean = "+trap("home-clean")+"; cat\n[user]\n\tname = Home Name\n\temail = home@example.com\n"), 0o644)

	var b gitBranchesResponse
	if code := gitGET(t, mux, "/git/branches", url.Values{"path": {repo}}, &b); code != 200 {
		t.Fatalf("branches %d", code)
	}
	for _, req := range []gitSwitchRequest{{Path: repo, Branch: "feature"}, {Path: repo, Branch: "origin/topic", Remote: true}, {Path: repo, Branch: "main"}} {
		if code, msg := gitPOST(t, mux, "/git/switch", req, nil); code != 200 {
			t.Fatalf("switch %+v: %d %s", req, code, msg)
		}
	}
	file := filepath.Join(repo, "src/a.txt")
	os.WriteFile(file, []byte("one\nTWO\nthree\nfour\nfive\n"), 0o644)
	var st gitStaging
	if code := gitGET(t, mux, "/git/staging", url.Values{"path": {file}}, &st); code != 200 || st.Unstaged == "" {
		t.Fatalf("staging %d %+v", code, st)
	}
	// gone.txt is under the filter only the home's config defines.
	os.WriteFile(filepath.Join(repo, "gone.txt"), []byte("y\n"), 0o644)
	var gone gitStaging
	if code := gitGET(t, mux, "/git/staging", url.Values{"path": {repo + "/gone.txt"}}, &gone); code != 200 || gone.Unstaged == "" {
		t.Fatalf("staging gone.txt %d %+v", code, gone)
	}
	var after gitStaging
	if code, msg := gitPOST(t, mux, "/git/stage", gitStageRequest{Path: file, Rev: st.Rev, Patch: st.Unstaged}, &after); code != 200 {
		t.Fatalf("stage %d %s", code, msg)
	}
	if code, msg := gitPOST(t, mux, "/git/stage", gitStageRequest{Path: file, Rev: after.Rev, Patch: after.Staged, Reverse: true}, nil); code != 200 {
		t.Fatalf("unstage %d %s", code, msg)
	}
	// A refused switch runs nothing either.
	if code, _ := gitPOST(t, mux, "/git/switch", gitSwitchRequest{Path: repo, Branch: "feature"}, nil); code != 409 {
		t.Fatalf("dirty switch %d", code)
	}
	if got := fired(); len(got) != 0 {
		t.Fatalf("a sealed run executed what the repository names: %v", got)
	}

	// The same work through a plain git, as a terminal would run it, springs the traps.
	plain := func(args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		cmd.Env = append(os.Environ(), "GIT_CONFIG_SYSTEM=/dev/null")
		_ = cmd.Run()
	}
	plain("status")
	// The included process filter stands in front of smudge and clean; without it they run.
	plain("config", "--unset", "include.path")
	os.WriteFile(file, []byte("one\ntwo\nthree\nfour\nfive\n"), 0o644)
	os.WriteFile(filepath.Join(repo, "gone.txt"), []byte("x\n"), 0o644)
	plain("checkout", "feature")
	os.WriteFile(file, []byte("one\nTWO\n"), 0o644)
	os.WriteFile(filepath.Join(repo, "gone.txt"), []byte("y\n"), 0o644)
	plain("status")
	got := strings.Join(fired(), " ")
	for _, want := range []string{"hook", "smudge", "clean", "fsmonitor", "include-process", "home-clean"} {
		if !strings.Contains(" "+got+" ", " "+want+" ") {
			t.Errorf("the %s trap never fired with plain git (fired: %s): the proof above proves nothing about it", want, got)
		}
	}
}

func TestSealedConfigKeepsOnlyDataKeys(t *testing.T) {
	raw := strings.Join([]string{
		"core.repositoryformatversion\n0", "core.fsmonitor\ntouch x", "core.hookspath\n/x", "core.autocrlf\ninput",
		"filter.lfs.smudge\ngit-lfs smudge", "remote.origin.url\nssh://h/r \"q\"", "remote.origin.fetch\n+refs/heads/*:refs/remotes/origin/*",
		"remote.origin.uploadpack\ntouch x", "branch.a \"b\".merge\nrefs/heads/a", "user.name\nRepo Name", "include.path\n/x", "alias.switch\n!x", "",
	}, "\x00")
	got, err := sealedConfig([]byte(raw), map[string]string{"name": "Home", "email": "h@example.com"})
	if err != nil {
		t.Fatal(err)
	}
	want := "[core]\n\tbare = false\n[core]\n\trepositoryformatversion = \"0\"\n\tautocrlf = \"input\"\n" +
		"[remote \"origin\"]\n\turl = \"ssh://h/r \\\"q\\\"\"\n\tfetch = \"+refs/heads/*:refs/remotes/origin/*\"\n" +
		"[branch \"a \\\"b\\\"\"]\n\tmerge = \"refs/heads/a\"\n[user]\n\tname = \"Repo Name\"\n\temail = \"h@example.com\"\n"
	if got != want {
		t.Fatalf("sealed config:\n%s\nwant:\n%s", got, want)
	}
	if _, err := sealedConfig([]byte("extensions.worktreeconfig\ntrue\x00"), nil); err == nil {
		t.Fatal("an unknown extension was taken")
	}
}
