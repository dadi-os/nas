package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fsCall makes a request attributed to by. One that names the user comes as the gate passes an
// owner's device on, since only such a caller may name the user.
func fsCall(mux *http.ServeMux, method, path string, body any, by string) (int, []byte) {
	raw, _ := json.Marshal(body)
	req := httptest.NewRequest(method, path, bytes.NewReader(raw))
	if by != "" {
		req.Header.Set("X-Dadi-By", by)
	}
	if by == "user" {
		req = req.WithContext(withCaller(req.Context(), caller{Kind: callerOwner, Via: viaEdge}))
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	return rec.Code, rec.Body.Bytes()
}

func errorType(t *testing.T, body []byte) string {
	t.Helper()
	var e struct {
		Error struct {
			Type string `json:"type"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &e); err != nil {
		t.Fatalf("%s: %v", body, err)
	}
	return e.Error.Type
}

func TestFSWriteIsAtomicAndKeepsTheMode(t *testing.T) {
	_, mux, root := testFSEnv(t)
	path := filepath.Join(root, "script.sh")
	if err := os.WriteFile(path, []byte("old"), 0o755); err != nil {
		t.Fatal(err)
	}
	if code, body := fsCall(mux, "POST", "/fs/write", map[string]any{"path": path, "content": "new"}, ""); code != 200 {
		t.Fatalf("%d %s", code, body)
	}
	info, _ := os.Stat(path)
	if got, _ := os.ReadFile(path); string(got) != "new" || info.Mode().Perm() != 0o755 {
		t.Fatalf("%q %v", got, info.Mode())
	}
	if left, _ := filepath.Glob(filepath.Join(root, ".*.dadi-*")); len(left) != 0 {
		t.Fatalf("temp files left: %v", left)
	}
}

func TestFSFailedWriteLeavesTheOldContentAndNoTempFile(t *testing.T) {
	_, mux, root := testFSEnv(t)
	dir := filepath.Join(root, "sub")
	if err := os.MkdirAll(filepath.Join(dir, "child"), 0o755); err != nil {
		t.Fatal(err)
	}
	// Renaming a file over a non-empty folder fails after the temp file is written and synced.
	if code, _ := fsCall(mux, "POST", "/fs/write", map[string]any{"path": dir, "content": "x"}, ""); code == 200 {
		t.Fatal("wrote over a folder")
	}
	if _, err := os.Stat(filepath.Join(dir, "child")); err != nil {
		t.Fatal("the folder was damaged")
	}
	if left, _ := filepath.Glob(filepath.Join(root, ".*.dadi-*")); len(left) != 0 {
		t.Fatalf("temp files left: %v", left)
	}
	// A read-only folder refuses the temp file; the file keeps its content.
	locked := filepath.Join(root, "locked")
	if err := os.MkdirAll(locked, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(locked, "a.txt")
	if err := os.WriteFile(path, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(locked, 0o555); err != nil {
		t.Skip("cannot lock the folder")
	}
	defer os.Chmod(locked, 0o755)
	if f, err := os.Create(filepath.Join(locked, "probe")); err == nil {
		f.Close()
		t.Skip("permissions are not enforced here")
	}
	if code, _ := fsCall(mux, "POST", "/fs/write", map[string]any{"path": path, "content": "lost"}, ""); code == 200 {
		t.Fatal("write succeeded")
	}
	if got, _ := os.ReadFile(path); string(got) != "keep" {
		t.Fatalf("content %q", got)
	}
}

func TestFSIfMatchRefusesAChangedFile(t *testing.T) {
	_, mux, root := testFSEnv(t)
	path := filepath.Join(root, "a.txt")
	_, body := fsCall(mux, "POST", "/fs/write", map[string]any{"path": path, "content": "one"}, "")
	var first writeResponse
	if err := json.Unmarshal(body, &first); err != nil || first.Etag == "" {
		t.Fatalf("%s %v", body, err)
	}
	code, body := fsCall(mux, "POST", "/fs/write", map[string]any{"path": path, "content": "two", "if_match": first.Etag}, "")
	if code != 200 {
		t.Fatalf("%d %s", code, body)
	}
	var second writeResponse
	_ = json.Unmarshal(body, &second)
	if second.Etag == first.Etag {
		t.Fatal("etag did not change")
	}
	// A stale etag is file_conflict for write and for edit, and the file is untouched.
	code, body = fsCall(mux, "POST", "/fs/write", map[string]any{"path": path, "content": "three", "if_match": first.Etag}, "")
	if code != http.StatusConflict || errorType(t, body) != CodeFileConflict {
		t.Fatalf("%d %s", code, body)
	}
	code, body = fsCall(mux, "POST", "/fs/edit", map[string]any{"path": path, "old_string": "two", "new_string": "x", "if_match": first.Etag}, "")
	if code != http.StatusConflict || errorType(t, body) != CodeFileConflict {
		t.Fatalf("%d %s", code, body)
	}
	if got, _ := os.ReadFile(path); string(got) != "two" {
		t.Fatalf("content %q", got)
	}
	// The current etag edits, stat and read return it, and a missing file is a conflict too.
	if code, body = fsCall(mux, "POST", "/fs/edit", map[string]any{"path": path, "old_string": "two", "new_string": "x", "if_match": second.Etag}, ""); code != 200 {
		t.Fatalf("%d %s", code, body)
	}
	var edited editResponse
	_ = json.Unmarshal(body, &edited)
	_, body = fsCall(mux, "POST", "/fs/read", map[string]any{"path": path}, "")
	var read readResponse
	_ = json.Unmarshal(body, &read)
	_, body = fsCall(mux, "GET", "/fs/stat?path="+path, nil, "")
	var stat fsEntry
	_ = json.Unmarshal(body, &stat)
	if edited.Etag == "" || read.Etag != edited.Etag || stat.Etag != edited.Etag {
		t.Fatalf("etags: edit %q read %q stat %q", edited.Etag, read.Etag, stat.Etag)
	}
	code, body = fsCall(mux, "POST", "/fs/write", map[string]any{"path": filepath.Join(root, "gone.txt"), "content": "x", "if_match": "1-1"}, "")
	if code != http.StatusConflict || errorType(t, body) != CodeFileConflict {
		t.Fatalf("%d %s", code, body)
	}
}

func TestFSWritesPublishAttributedChangeEvents(t *testing.T) {
	fh, mux, root := testFSEnv(t)
	bus := newChangeBus()
	fh.bus = bus
	_, reports, _, unsubscribe := bus.subscribe(false)
	defer unsubscribe()
	next := func() FSChangedEvent {
		t.Helper()
		select {
		case raw := <-reports:
			var ev FSChangedEvent
			if err := json.Unmarshal(raw, &ev); err != nil {
				t.Fatal(err)
			}
			return ev
		case <-time.After(time.Second):
			t.Fatal("no event")
			return FSChangedEvent{}
		}
	}
	path := filepath.Join(root, "a.txt")
	if code, body := fsCall(mux, "POST", "/fs/write", map[string]any{"path": path, "content": "x"}, "helper:ab12"); code != 200 {
		t.Fatalf("%d %s", code, body)
	}
	if ev := next(); ev.Type != "fs_changed" || ev.Path != path || ev.By != "helper:ab12" || ev.Mtime == 0 || ev.At.IsZero() {
		t.Fatalf("%+v", ev)
	}
	fsCall(mux, "POST", "/fs/edit", map[string]any{"path": path, "old_string": "x", "new_string": "y"}, "user")
	if ev := next(); ev.By != "user" {
		t.Fatalf("%+v", ev)
	}
	dest := filepath.Join(root, "b.txt")
	fsCall(mux, "POST", "/fs/move", map[string]any{"from": path, "to": dest}, "")
	if from, to := next(), next(); from.Path != path || from.Mtime != 0 || to.Path != dest || to.Mtime == 0 || to.By != "unknown" {
		t.Fatalf("%+v %+v", from, to)
	}
	fsCall(mux, "POST", "/fs/mkdir", map[string]any{"path": filepath.Join(root, "d")}, "")
	if ev := next(); !strings.HasSuffix(ev.Path, "/d") {
		t.Fatalf("%+v", ev)
	}
	fsCall(mux, "POST", "/fs/trash", map[string]any{"path": dest}, "")
	if gone, there := next(), next(); gone.Path != dest || gone.Mtime != 0 || there.Mtime == 0 {
		t.Fatalf("%+v %+v", gone, there)
	}
	if code, body := fsCall(mux, "POST", "/fs/write", map[string]any{"path": path, "content": "x"}, "root"); code != 400 || errorType(t, body) != CodeInvalidRequest {
		t.Fatalf("%d %s", code, body)
	}
	select {
	case raw := <-reports:
		t.Fatalf("a refused write published %s", raw)
	default:
	}
	// A write outside the home is not announced.
	fsCall(mux, "POST", "/fs/write", map[string]any{"path": filepath.Join(os.TempDir(), "dadi-fs-test-outside.txt"), "content": "x"}, "")
	os.Remove(filepath.Join(os.TempDir(), "dadi-fs-test-outside.txt"))
	select {
	case raw := <-reports:
		t.Fatalf("an outside write published %s", raw)
	default:
	}
}
