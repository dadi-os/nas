package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func testGit(t *testing.T) (*gitHost, *http.ServeMux, string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	fh, _, home := testFSEnv(t)
	fh.bus = newChangeBus()
	g := newGitHost(fh)
	mux := http.NewServeMux()
	g.register(mux)
	return g, mux, home
}

func gitIn(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=T", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false"}, args...)...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v %s", args, err, out)
	}
}

func gitGET(t *testing.T, mux *http.ServeMux, route string, q url.Values, into any) int {
	t.Helper()
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, route+"?"+q.Encode(), nil))
	if into != nil && rec.Code == http.StatusOK {
		if err := json.Unmarshal(rec.Body.Bytes(), into); err != nil {
			t.Fatalf("%s: %v %s", route, err, rec.Body)
		}
	}
	if rec.Code != http.StatusOK && into != nil {
		t.Logf("%s -> %d %s", route, rec.Code, rec.Body)
	}
	return rec.Code
}

func gitRepoFixture(t *testing.T, home string) string {
	t.Helper()
	repo := filepath.Join(home, "app")
	if err := os.MkdirAll(filepath.Join(repo, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	write := func(name, body string) {
		if err := os.WriteFile(filepath.Join(repo, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	gitIn(t, repo, "init", "-q", "-b", "main")
	write("src/a.txt", "one\ntwo\nthree\nfour\nfive\n")
	write("gone.txt", "x\n")
	write("bin.dat", "a\x00b")
	write(".gitignore", "ignored.txt\n")
	gitIn(t, repo, "add", ".")
	gitIn(t, repo, "commit", "-q", "-m", "init")
	return repo
}

func TestGitStatusAndHunks(t *testing.T) {
	_, mux, home := testGit(t)
	repo := gitRepoFixture(t, home)
	os.WriteFile(filepath.Join(repo, "src/a.txt"), []byte("one\nTWO\nthree\nfive\nsix\n"), 0o644)
	os.WriteFile(filepath.Join(repo, "new.txt"), []byte("n\n"), 0o644)
	os.WriteFile(filepath.Join(repo, "ignored.txt"), []byte("n\n"), 0o644)
	os.Remove(filepath.Join(repo, "gone.txt"))

	var st gitStatus
	if code := gitGET(t, mux, "/git/status", url.Values{"path": {"file://" + repo + "/src/a.txt"}}, &st); code != 200 {
		t.Fatalf("status %d", code)
	}
	got := map[string]string{}
	for _, f := range st.Files {
		got[f.Path] = f.Index + f.Worktree
	}
	want := map[string]string{"src/a.txt": ".M", "gone.txt": ".D", "new.txt": "??"}
	if !reflect.DeepEqual(got, want) || st.Branch != "main" || st.Root != repo || st.State != "none" || st.Head == "" {
		t.Fatalf("status %+v", st)
	}

	var h gitHunksResponse
	if code := gitGET(t, mux, "/git/hunks", url.Values{"path": {repo + "/src/a.txt"}}, &h); code != 200 {
		t.Fatalf("hunks %d", code)
	}
	kinds := []string{}
	for _, x := range h.Hunks {
		kinds = append(kinds, x.Kind)
	}
	if !reflect.DeepEqual(kinds, []string{"modified", "deleted", "added"}) || h.Hunks[0].Removed[0] != "two" || h.Hunks[1].Removed[0] != "four" {
		t.Fatalf("hunks %+v", h.Hunks)
	}

	var d gitDiffResponse
	gitGET(t, mux, "/git/diff", url.Values{"path": {repo + "/src/a.txt"}, "context": {"0"}}, &d)
	if !strings.Contains(d.Diff, "+TWO") || strings.Contains(d.Diff, "\n one\n") {
		t.Fatalf("diff %q", d.Diff)
	}
	var none gitHunksResponse
	gitGET(t, mux, "/git/hunks", url.Values{"path": {repo + "/new.txt"}}, &none)
	if len(none.Hunks) != 0 {
		t.Fatalf("untracked hunks %+v", none)
	}
}

func TestGitShowAndErrors(t *testing.T) {
	_, mux, home := testGit(t)
	repo := gitRepoFixture(t, home)
	var s gitShowResponse
	if code := gitGET(t, mux, "/git/show", url.Values{"path": {repo + "/src/a.txt"}}, &s); code != 200 || !strings.HasPrefix(s.Content, "one\ntwo") {
		t.Fatalf("show %d %+v", code, s)
	}
	for _, c := range []struct {
		route string
		q     url.Values
		code  int
	}{
		{"/git/show", url.Values{"path": {repo + "/bin.dat"}}, 415},
		{"/git/show", url.Values{"path": {repo + "/src/a.txt"}, "rev": {"--output=x"}}, 400},
		{"/git/show", url.Values{"path": {repo + "/nope.txt"}}, 404},
		{"/git/diff", url.Values{"path": {repo + "/src/a.txt"}, "against": {"index"}}, 400},
		{"/git/show", url.Values{"path": {"/etc/passwd"}}, 403},
		{"/git/show", url.Values{"path": {home + "/plain.txt"}}, 404},
		{"/git/status", url.Values{"path": {"relative"}}, 400},
	} {
		if code := gitGET(t, mux, c.route, c.q, nil); code != c.code {
			t.Errorf("%s %v: %d want %d", c.route, c.q, code, c.code)
		}
	}
	os.WriteFile(filepath.Join(repo, "bin.dat"), []byte("a\x00c"), 0o644)
	if code := gitGET(t, mux, "/git/diff", url.Values{"path": {repo + "/bin.dat"}}, nil); code != 415 {
		t.Errorf("binary diff %d", code)
	}
	big := bytes.Repeat([]byte("line\n"), 400000)
	os.WriteFile(filepath.Join(repo, "src/a.txt"), big, 0o644)
	if code := gitGET(t, mux, "/git/diff", url.Values{"path": {repo + "/src/a.txt"}}, nil); code != 413 {
		t.Errorf("big diff %d", code)
	}
}

func TestGitNotARepoIsCheap(t *testing.T) {
	_, mux, home := testGit(t)
	var raw map[string]any
	if code := gitGET(t, mux, "/git/status", url.Values{"path": {home}}, &raw); code != 200 {
		t.Fatalf("%d", code)
	}
	if v, ok := raw["repo"]; !ok || v != nil || len(raw) != 1 {
		t.Fatalf("%v", raw)
	}
}

func TestGitStatusStateAndUnborn(t *testing.T) {
	_, mux, home := testGit(t)
	repo := filepath.Join(home, "fresh")
	os.MkdirAll(repo, 0o755)
	gitIn(t, repo, "init", "-q", "-b", "main")
	os.WriteFile(filepath.Join(repo, "a.txt"), []byte("a\n"), 0o644)
	os.WriteFile(filepath.Join(repo, ".git", "MERGE_HEAD"), []byte("x\n"), 0o644)
	var st gitStatus
	gitGET(t, mux, "/git/status", url.Values{"path": {repo}}, &st)
	if st.Head != "" || st.State != "merge" || len(st.Files) != 1 {
		t.Fatalf("%+v", st)
	}
	var h gitHunksResponse
	if code := gitGET(t, mux, "/git/hunks", url.Values{"path": {repo + "/a.txt"}}, &h); code != 200 || len(h.Hunks) != 0 {
		t.Fatalf("unborn hunks %d %+v", code, h)
	}
}

func TestGitStatusSharesRunAndWatcherPublishes(t *testing.T) {
	g, mux, home := testGit(t)
	repo := gitRepoFixture(t, home)
	_, events, _, unsub := g.fs.bus.subscribe(false)
	defer unsub()
	var st gitStatus
	gitGET(t, mux, "/git/status", url.Values{"path": {repo}}, &st)
	if len(st.Files) != 0 {
		t.Fatalf("clean repo: %+v", st.Files)
	}
	time.Sleep(300 * time.Millisecond)
	os.WriteFile(filepath.Join(repo, "src", "a.txt"), []byte("changed\n"), 0o644)
	select {
	case raw := <-events:
		var ev GitChangedEvent
		if err := json.Unmarshal(raw, &ev); err != nil || ev.Type != "git_changed" || ev.Root != repo {
			t.Fatalf("event %s %v", raw, err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("no git_changed")
	}
	gitGET(t, mux, "/git/status", url.Values{"path": {repo}}, &st)
	if len(st.Files) != 1 || st.Files[0].Path != "src/a.txt" {
		t.Fatalf("after change: %+v", st.Files)
	}
	gitIn(t, repo, "commit", "-aqm", "two")
	select {
	case <-events:
	case <-time.After(3 * time.Second):
		t.Fatal("no git_changed after commit")
	}
}
