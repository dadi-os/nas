package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func testFSEnv(t *testing.T) (*fsHost, *http.ServeMux, string) {
	t.Helper()
	dir := t.TempDir()
	state := stateConfig{dir: dir, runtime: "compose"}
	host, err := newHostRuntime(state, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	fh := newFSHost(host)
	mux := http.NewServeMux()
	fh.register(mux)
	return fh, mux, host.ownerHome
}

func TestFSReadOffsetLimit(t *testing.T) {
	_, mux, root := testFSEnv(t)
	path := filepath.Join(root, "sample.txt")
	content := "one\ntwo\nthree\nfour\nfive\n"
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}

	code, body := doJSON(t, mux, http.MethodPost, "/fs/read", map[string]any{
		"path":   path,
		"offset": 2,
		"limit":  2,
	})
	if code != http.StatusOK {
		t.Fatalf("status %d %s", code, body)
	}
	var resp readResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		t.Fatal(err)
	}
	if resp.TotalLines != 5 {
		t.Fatalf("total_lines %d", resp.TotalLines)
	}
	if !resp.Truncated {
		t.Fatal("expected truncated")
	}
	if !strings.Contains(resp.Content, "2\ttwo") || !strings.Contains(resp.Content, "3\tthree") {
		t.Fatalf("content %q", resp.Content)
	}
	if strings.Contains(resp.Content, "four") {
		t.Fatalf("should not include four: %q", resp.Content)
	}
}

// TestFSReadStreamsEdgeCases covers a missing final newline, a line longer than the read buffer,
// an offset past the end and the byte bound, all of which total_lines must still count whole.
func TestFSReadStreamsEdgeCases(t *testing.T) {
	_, mux, root := testFSEnv(t)
	long := strings.Repeat("x", 3*readChunk+17)
	path := filepath.Join(root, "edge.txt")
	if err := os.WriteFile(path, []byte("a\n"+long+"\nlast"), 0o644); err != nil {
		t.Fatal(err)
	}
	read := func(req map[string]any) readResponse {
		t.Helper()
		req["path"] = path
		code, body := doJSON(t, mux, http.MethodPost, "/fs/read", req)
		if code != http.StatusOK {
			t.Fatalf("status %d %s", code, body)
		}
		var resp readResponse
		if err := json.Unmarshal(body, &resp); err != nil {
			t.Fatal(err)
		}
		return resp
	}

	all := read(map[string]any{"max_bytes": 4 * readChunk})
	if all.TotalLines != 3 || all.Truncated || all.Content != "1\ta\n2\t"+long+"\n3\tlast\n" {
		t.Fatalf("whole file: total %d truncated %v", all.TotalLines, all.Truncated)
	}
	capped := read(map[string]any{"max_bytes": 100})
	if capped.TotalLines != 3 || !capped.Truncated || capped.Content != "1\ta\n" {
		t.Fatalf("byte bound: %+v", capped.Truncated)
	}
	past := read(map[string]any{"offset": 4})
	if past.TotalLines != 3 || past.Truncated || past.Content != "" {
		t.Fatalf("offset past end: %+v", past)
	}
	tail := read(map[string]any{"offset": 3})
	if tail.Content != "3\tlast\n" || tail.Truncated {
		t.Fatalf("last line without newline: %q", tail.Content)
	}
}

func TestFSEditMatches(t *testing.T) {
	_, mux, root := testFSEnv(t)
	path := filepath.Join(root, "edit.txt")
	if err := os.WriteFile(path, []byte("aaa bbb aaa\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	code, body := doJSON(t, mux, http.MethodPost, "/fs/edit", map[string]any{
		"path":       path,
		"old_string": "zzz",
		"new_string": "y",
	})
	if code != http.StatusConflict {
		t.Fatalf("zero matches status %d %s", code, body)
	}
	var zero errorResponse
	if err := json.Unmarshal(body, &zero); err != nil {
		t.Fatal(err)
	}
	if zero.Error.Type != CodeConflict {
		t.Fatalf("type %s", zero.Error.Type)
	}

	code, body = doJSON(t, mux, http.MethodPost, "/fs/edit", map[string]any{
		"path":       path,
		"old_string": "aaa",
		"new_string": "xxx",
	})
	if code != http.StatusConflict {
		t.Fatalf("multi status %d %s", code, body)
	}
	var multi errorResponse
	if err := json.Unmarshal(body, &multi); err != nil {
		t.Fatal(err)
	}
	if multi.Error.Type != CodeConflict || !strings.Contains(multi.Error.Message, "2") {
		t.Fatalf("body %+v", multi)
	}

	code, body = doJSON(t, mux, http.MethodPost, "/fs/edit", map[string]any{
		"path":       path,
		"old_string": "bbb",
		"new_string": "ccc",
	})
	if code != http.StatusOK {
		t.Fatalf("one match status %d %s", code, body)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "aaa ccc aaa\n" {
		t.Fatalf("got %q", got)
	}
}

func TestFSWriteBytes(t *testing.T) {
	_, mux, root := testFSEnv(t)
	path := filepath.Join(root, "sub", "file.bin")
	want := []byte{0x00, 0xff, 0x10, 'p', 'd', 'f'}
	code, body := doJSON(t, mux, http.MethodPost, "/fs/write", map[string]any{
		"path": path,
		"data": want,
	})
	if code != http.StatusOK {
		t.Fatalf("status %d %s", code, body)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(want) {
		t.Fatalf("wrote %v, want %v", got, want)
	}
	code, body = doJSON(t, mux, http.MethodPost, "/fs/write", map[string]any{
		"path":    path,
		"content": "text",
		"data":    want,
	})
	if code != http.StatusBadRequest {
		t.Fatalf("content and data together: status %d %s", code, body)
	}
}

func TestFSWriteProtectedOS(t *testing.T) {
	_, mux, _ := testFSEnv(t)
	code, body := doJSON(t, mux, http.MethodPost, "/fs/write", map[string]any{
		"path":    "/etc/dadi-agent-should-not-write",
		"content": "nope",
	})
	if code != http.StatusForbidden {
		t.Fatalf("status %d %s", code, body)
	}
	var errBody errorResponse
	if err := json.Unmarshal(body, &errBody); err != nil {
		t.Fatal(err)
	}
	if errBody.Error.Type != CodeForbidden {
		t.Fatalf("type %s", errBody.Error.Type)
	}
}

func TestFSReadOSAllowed(t *testing.T) {
	_, mux, _ := testFSEnv(t)
	path := "/etc/hosts"
	if _, err := os.Stat(path); err != nil {
		t.Skip("no /etc/hosts")
	}
	code, body := doJSON(t, mux, http.MethodPost, "/fs/read", map[string]any{
		"path": path,
	})
	if code != http.StatusOK {
		t.Fatalf("status %d %s", code, body)
	}
}

func TestFSWriteProtectedStateRuntime(t *testing.T) {
	fh, mux, _ := testFSEnv(t)
	for _, path := range []string{
		filepath.Join(fh.host.stateDir, "modules", "dwar", ".env"),
		filepath.Join(fh.host.stateDir, "tpm.json"),
	} {
		code, body := doJSON(t, mux, http.MethodPost, "/fs/write", map[string]any{
			"path":    path,
			"content": "stolen",
		})
		if code != http.StatusForbidden {
			t.Fatalf("%s status %d %s", path, code, body)
		}
		var errBody errorResponse
		if err := json.Unmarshal(body, &errBody); err != nil {
			t.Fatal(err)
		}
		if errBody.Error.Type != CodeForbidden {
			t.Fatalf("%s type %s", path, errBody.Error.Type)
		}
	}
}

func TestFSSymlinkWriteEscapeForbidden(t *testing.T) {
	_, mux, root := testFSEnv(t)
	outside := filepath.Join(t.TempDir(), "secret.txt")
	if err := os.WriteFile(outside, []byte("nope\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "escape")
	if err := os.Symlink("/etc/passwd", link); err != nil {
		t.Fatal(err)
	}
	code, body := doJSON(t, mux, http.MethodPost, "/fs/write", map[string]any{
		"path":    link,
		"content": "hacked",
	})
	if code != http.StatusForbidden {
		t.Fatalf("status %d %s", code, body)
	}
	var errBody errorResponse
	if err := json.Unmarshal(body, &errBody); err != nil {
		t.Fatal(err)
	}
	if errBody.Error.Type != CodeForbidden {
		t.Fatalf("type %s", errBody.Error.Type)
	}
}

func TestFSBinaryReadUnsupported(t *testing.T) {
	_, mux, root := testFSEnv(t)
	path := filepath.Join(root, "bin.dat")
	data := append([]byte("hello"), 0x00, 0x01, 0x02)
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
	code, body := doJSON(t, mux, http.MethodPost, "/fs/read", map[string]any{
		"path": path,
	})
	if code != http.StatusUnsupportedMediaType {
		t.Fatalf("status %d %s", code, body)
	}
	var errBody errorResponse
	if err := json.Unmarshal(body, &errBody); err != nil {
		t.Fatal(err)
	}
	if errBody.Error.Type != CodeBinaryFile {
		t.Fatalf("type %s", errBody.Error.Type)
	}
}

func TestFSReadBytesWholeOrRefused(t *testing.T) {
	_, mux, root := testFSEnv(t)
	path := filepath.Join(root, "resume.pdf")
	data := append([]byte("%PDF-1.7"), 0x00, 0xff, 0x0a)
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}

	code, body := doJSON(t, mux, http.MethodPost, "/fs/read_bytes", map[string]any{
		"path":      path,
		"max_bytes": len(data),
	})
	if code != http.StatusOK {
		t.Fatalf("status %d %s", code, body)
	}
	var resp readBytesResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(resp.Data, data) || resp.SizeBytes != len(data) {
		t.Fatalf("data %v size %d", resp.Data, resp.SizeBytes)
	}

	code, body = doJSON(t, mux, http.MethodPost, "/fs/read_bytes", map[string]any{
		"path":      path,
		"max_bytes": len(data) - 1,
	})
	if code != http.StatusBadRequest {
		t.Fatalf("oversized status %d %s", code, body)
	}
	var errBody errorResponse
	if err := json.Unmarshal(body, &errBody); err != nil {
		t.Fatal(err)
	}
	if errBody.Error.Type != CodeInvalidRequest {
		t.Fatalf("type %s", errBody.Error.Type)
	}
}

func TestFSWriteAndGlob(t *testing.T) {
	_, mux, root := testFSEnv(t)
	path := filepath.Join(root, "sub", "a.txt")
	code, body := doJSON(t, mux, http.MethodPost, "/fs/write", map[string]any{
		"path":    path,
		"content": "hello",
	})
	if code != http.StatusOK {
		t.Fatalf("write %d %s", code, body)
	}
	code, body = doJSON(t, mux, http.MethodPost, "/fs/glob", map[string]any{
		"pattern": "**/*.txt",
		"cwd":     root,
	})
	if code != http.StatusOK {
		t.Fatalf("glob %d %s", code, body)
	}
	var resp globResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		t.Fatal(err)
	}
	if len(resp.Paths) != 1 || resp.Paths[0] != path || len(resp.Entries) != 1 || resp.Entries[0] != (globEntry{Path: path}) {
		t.Fatalf("paths %+v entries %+v", resp.Paths, resp.Entries)
	}
	code, body = doJSON(t, mux, http.MethodPost, "/fs/glob", map[string]any{"pattern": "su?", "cwd": root})
	resp = globResponse{}
	if err := json.Unmarshal(body, &resp); err != nil || code != http.StatusOK || len(resp.Entries) != 1 || resp.Entries[0] != (globEntry{Path: filepath.Join(root, "sub"), IsDir: true}) || resp.Paths[0] != resp.Entries[0].Path {
		t.Fatalf("folder match %d %s", code, body)
	}
}

func TestFSGrep(t *testing.T) {
	if _, err := exec.LookPath("rg"); err != nil {
		t.Skip("rg not on PATH")
	}
	_, mux, root := testFSEnv(t)
	path := filepath.Join(root, "g.txt")
	if err := os.WriteFile(path, []byte("alpha\nbeta findme\ngamma\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	code, body := doJSON(t, mux, http.MethodPost, "/fs/grep", map[string]any{
		"pattern": "findme",
		"cwd":     root,
	})
	if code != http.StatusOK {
		t.Fatalf("grep %d %s", code, body)
	}
	var resp grepResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		t.Fatal(err)
	}
	if len(resp.Matches) != 1 || resp.Matches[0].Line != 2 {
		t.Fatalf("matches %+v", resp.Matches)
	}
}

// TestFSGrepStopsAtLimit checks that a pattern with far more matches than limit returns limit
// of them, marked truncated, and succeeds once ripgrep is stopped.
func TestFSGrepStopsAtLimit(t *testing.T) {
	if _, err := exec.LookPath("rg"); err != nil {
		t.Skip("rg not on PATH")
	}
	_, mux, root := testFSEnv(t)
	for i := 0; i < 50; i++ {
		path := filepath.Join(root, fmt.Sprintf("m%02d.txt", i))
		if err := os.WriteFile(path, []byte(strings.Repeat("hit\n", 200)), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	code, body := doJSON(t, mux, http.MethodPost, "/fs/grep", map[string]any{"pattern": "hit", "cwd": root, "limit": 7})
	if code != http.StatusOK {
		t.Fatalf("grep %d %s", code, body)
	}
	var resp grepResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		t.Fatal(err)
	}
	if len(resp.Matches) != 7 || !resp.Truncated {
		t.Fatalf("matches %d truncated %v", len(resp.Matches), resp.Truncated)
	}
}
