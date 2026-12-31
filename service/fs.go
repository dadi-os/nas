package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"syscall"

	"github.com/bmatcuk/doublestar/v4"
)

var (
	errForbidden   = errors.New("forbidden")
	errNotFound    = errors.New("not found")
	errInvalidPath = errors.New("invalid path")
	errBinaryFile  = errors.New("binary file")
	// errFileConflict is an if_match that no longer names the file on disk.
	errFileConflict = errors.New("file changed")
)

type fsHost struct {
	host *hostRuntime
	// uploadMax is the largest file POST /fs/upload accepts, in bytes.
	uploadMax int64
	// bus receives an fs_changed event per changed path and the fs_folders events; nil publishes nothing.
	bus *changeBus
	// index holds the names in the owner's home for POST /fs/find and GET /fs/folders.
	index *findIndex
	// writeMu makes the if_match check and the rename of one write a single step.
	writeMu sync.Mutex
}

// newFSHost returns the filesystem API backed by host.
func newFSHost(host *hostRuntime) *fsHost {
	asOwner := func(fn func() error) error {
		owner, err := host.accountFor("user")
		if err != nil {
			return err
		}
		return host.asAccount(owner, fn)
	}
	f := &fsHost{host: host, uploadMax: uploadMaxBytes, index: newFindIndex(host.ownerHome, osDisk{}, asOwner)}
	f.index.folders.publish = func(ev FSFoldersEvent) {
		if f.bus != nil {
			f.bus.publishFolders(ev)
		}
	}
	return f
}

// writePathError maps a path resolution or filesystem error to its HTTP status and code.
func writePathError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, errForbidden):
		writeError(w, r, http.StatusForbidden, CodeForbidden, "forbidden")
	case errors.Is(err, fs.ErrPermission):
		writeError(w, r, http.StatusForbidden, CodeForbidden, err.Error())
	case errors.Is(err, errNotFound), errors.Is(err, fs.ErrNotExist):
		writeError(w, r, http.StatusNotFound, CodeNotFound, "not_found")
	case errors.Is(err, errFileConflict):
		writeError(w, r, http.StatusConflict, CodeFileConflict, err.Error())
	case errors.Is(err, errBinaryFile):
		writeError(w, r, http.StatusUnsupportedMediaType, CodeBinaryFile, "binary file")
	case errors.Is(err, errInvalidPath):
		writeError(w, r, http.StatusBadRequest, CodeInvalidRequest, err.Error())
	default:
		writeError(w, r, http.StatusInternalServerError, CodeInternal, err.Error())
	}
}

// resolveHostPath requires an absolute path and resolves symlinks when mustExist.
// When forWrite is true, rejects OS / dadiOS runtime prefixes.
func (h *hostRuntime) resolveHostPath(path string, mustExist, forWrite bool) (string, error) {
	if !filepathIsAbs(path) {
		return "", fmt.Errorf("%w: path must be absolute", errInvalidPath)
	}
	clean := filepath.Clean(path)

	if mustExist {
		resolved, err := filepath.EvalSymlinks(clean)
		if err != nil {
			if os.IsNotExist(err) {
				return "", errNotFound
			}
			return "", err
		}
		clean = resolved
	} else {
		resolved, err := resolveExistingPrefix(clean)
		if err != nil {
			return "", err
		}
		clean = resolved
	}

	if forWrite && h.isWriteProtected(clean) {
		return "", errForbidden
	}
	return clean, nil
}

// resolveExistingPrefix resolves symlinks in the longest existing prefix of path and appends
// the missing components, so a path being created is checked where it will really land.
func resolveExistingPrefix(path string) (string, error) {
	clean := filepath.Clean(path)
	if clean == "/" {
		return "/", nil
	}
	var missing []string
	cur := clean
	for {
		fi, err := os.Lstat(cur)
		if err == nil {
			if fi.Mode()&os.ModeSymlink != 0 {
				resolved, err := filepath.EvalSymlinks(cur)
				if err != nil {
					return "", err
				}
				cur = resolved
			}
			break
		}
		if !os.IsNotExist(err) {
			return "", err
		}
		missing = append([]string{filepath.Base(cur)}, missing...)
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	resolved := cur
	if resolved != "/" {
		if r, err := filepath.EvalSymlinks(resolved); err == nil {
			resolved = r
		}
	}
	for _, part := range missing {
		resolved = filepath.Join(resolved, part)
	}
	return filepath.Clean(resolved), nil
}

// readChunk is the buffer size for streaming a file or ripgrep's output; a line longer than it
// is read in pieces.
const readChunk = 64 << 10

// discardLine drops the rest of the line br is partway through.
func discardLine(br *bufio.Reader) error {
	for {
		_, err := br.ReadSlice('\n')
		if err != bufio.ErrBufferFull {
			return err
		}
	}
}

// isBinaryHead reports whether the first 8 KiB of path contain a NUL byte.
func isBinaryHead(path string) (bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer f.Close()
	buf := make([]byte, 8192)
	n, err := f.Read(buf)
	if err != nil && err != io.EOF {
		return false, err
	}
	return bytes.IndexByte(buf[:n], 0) >= 0, nil
}

type readRequest struct {
	Path     string `json:"path"`
	Offset   *int   `json:"offset"`
	Limit    *int   `json:"limit"`
	MaxBytes *int   `json:"max_bytes"`
}

type readResponse struct {
	// Etag is the file's validator when it was opened: send it back as if_match.
	Etag       string `json:"etag"`
	Content    string `json:"content"`
	TotalLines int    `json:"total_lines"`
	Truncated  bool   `json:"truncated"`
}

// handleRead is POST /fs/read: a text file as numbered lines from offset, bounded by limit
// lines and max_bytes. The file is streamed, so its size never sets Nas's memory; total_lines
// counts the whole file. Binary files are refused with CodeBinaryFile.
func (f *fsHost) handleRead(w http.ResponseWriter, r *http.Request) {
	var req readRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, r, http.StatusBadRequest, CodeInvalidRequest, "invalid json body")
		return
	}
	path, err := f.host.resolveHostPath(strings.TrimSpace(req.Path), true, false)
	if err != nil {
		writePathError(w, r, err)
		return
	}
	bin, err := isBinaryHead(path)
	if err != nil {
		writePathError(w, r, err)
		return
	}
	if bin {
		writePathError(w, r, errBinaryFile)
		return
	}
	info, err := os.Stat(path)
	if err != nil {
		writePathError(w, r, err)
		return
	}
	offset := 1
	if req.Offset != nil {
		offset = *req.Offset
	}
	if offset < 1 {
		writeError(w, r, http.StatusBadRequest, CodeInvalidRequest, "offset must be >= 1")
		return
	}
	limit := 500
	if req.Limit != nil {
		limit = *req.Limit
	}
	if limit < 1 {
		writeError(w, r, http.StatusBadRequest, CodeInvalidRequest, "limit must be positive")
		return
	}
	maxBytes := 65536
	if req.MaxBytes != nil {
		maxBytes = *req.MaxBytes
	}
	if maxBytes < 1 {
		writeError(w, r, http.StatusBadRequest, CodeInvalidRequest, "max_bytes must be positive")
		return
	}

	file, err := os.Open(path)
	if err != nil {
		writePathError(w, r, err)
		return
	}
	defer file.Close()

	var (
		b         strings.Builder
		written   int
		truncated bool
		byteCount int
		total     int
		stopped   bool
		cur       []byte
	)
	br := bufio.NewReaderSize(file, readChunk)
	for {
		chunk, rerr := br.ReadSlice('\n')
		collecting := !stopped && total+1 >= offset
		if collecting && len(cur) <= maxBytes {
			cur = append(cur, chunk...)
		}
		if rerr == bufio.ErrBufferFull {
			continue
		}
		if rerr != nil && rerr != io.EOF {
			writeError(w, r, http.StatusInternalServerError, CodeInternal, rerr.Error())
			return
		}
		if rerr == io.EOF && len(chunk) == 0 && len(cur) == 0 {
			break
		}
		total++
		if collecting {
			entry := fmt.Sprintf("%d\t%s\n", total, bytes.TrimSuffix(cur, []byte("\n")))
			if written >= limit || byteCount+len(entry) > maxBytes {
				truncated, stopped = true, true
			} else {
				b.WriteString(entry)
				byteCount += len(entry)
				written++
			}
		}
		cur = cur[:0]
		if rerr == io.EOF {
			break
		}
	}
	writeJSON(w, http.StatusOK, readResponse{
		Etag:       fsEtag(info),
		Content:    b.String(),
		TotalLines: total,
		Truncated:  truncated,
	})
}

type readBytesRequest struct {
	Path     string `json:"path"`
	MaxBytes int    `json:"max_bytes"`
}

type readBytesResponse struct {
	Data      []byte `json:"data"`
	SizeBytes int    `json:"size_bytes"`
}

// handleReadBytes is POST /fs/read_bytes: a whole file of any kind as base64, for callers
// that pass files on rather than read them. A file larger than max_bytes is refused, never
// cut short, since a partial binary is useless.
func (f *fsHost) handleReadBytes(w http.ResponseWriter, r *http.Request) {
	var req readBytesRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, r, http.StatusBadRequest, CodeInvalidRequest, "invalid json body")
		return
	}
	if req.MaxBytes < 1 {
		writeError(w, r, http.StatusBadRequest, CodeInvalidRequest, "max_bytes must be positive")
		return
	}
	path, err := f.host.resolveHostPath(strings.TrimSpace(req.Path), true, false)
	if err != nil {
		writePathError(w, r, err)
		return
	}
	info, err := os.Stat(path)
	if err != nil {
		writePathError(w, r, err)
		return
	}
	if info.Size() > int64(req.MaxBytes) {
		writeError(w, r, http.StatusBadRequest, CodeInvalidRequest,
			fmt.Sprintf("%s is %d bytes, over max_bytes %d", req.Path, info.Size(), req.MaxBytes))
		return
	}
	data, err := os.ReadFile(path)
	if err != nil {
		writePathError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, readBytesResponse{Data: data, SizeBytes: len(data)})
}

type writeRequest struct {
	Path    string `json:"path"`
	Content string `json:"content"`
	// Data is the file's bytes (base64 in JSON), for a file that is not text. Send content
	// or data, not both.
	Data []byte `json:"data"`
	// IfMatch is the etag the caller last saw. When it no longer names the file on disk (changed,
	// replaced or gone) the write is refused with file_conflict. Absent writes unconditionally.
	IfMatch string `json:"if_match"`
}

type writeResponse struct {
	Bytes int    `json:"bytes"`
	Etag  string `json:"etag"`
}

// handleWrite is POST /fs/write: creates or replaces a file from content (text) or data
// (bytes), creating missing parents. Write-protected paths are forbidden. The replacement is
// atomic (see writeFileAtomic) and, with if_match, conditional on the file being unchanged.
func (f *fsHost) handleWrite(w http.ResponseWriter, r *http.Request) {
	var req writeRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, r, http.StatusBadRequest, CodeInvalidRequest, "invalid json body")
		return
	}
	if req.Data != nil && req.Content != "" {
		writeError(w, r, http.StatusBadRequest, CodeInvalidRequest, "send content or data, not both")
		return
	}
	body := []byte(req.Content)
	if req.Data != nil {
		body = req.Data
	}
	path, err := f.host.resolveHostPath(strings.TrimSpace(req.Path), false, true)
	if err != nil {
		writePathError(w, r, err)
		return
	}
	by, ok := fsCaller(w, r)
	if !ok {
		return
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o775); err != nil {
		writePathError(w, r, err)
		return
	}
	etag, err := f.replaceFile(path, req.IfMatch, func([]byte) ([]byte, error) { return body, nil })
	if err != nil {
		writePathError(w, r, err)
		return
	}
	f.changed(path, by)
	writeJSON(w, http.StatusOK, writeResponse{Bytes: len(body), Etag: etag})
}

type editRequest struct {
	Path      string `json:"path"`
	OldString string `json:"old_string"`
	NewString string `json:"new_string"`
	// IfMatch is as in writeRequest.
	IfMatch string `json:"if_match"`
}

type editResponse struct {
	Replaced bool   `json:"replaced"`
	Etag     string `json:"etag"`
}

// handleEdit is POST /fs/edit: replaces old_string with new_string in a file. old_string
// must occur exactly once, otherwise it is a conflict.
func (f *fsHost) handleEdit(w http.ResponseWriter, r *http.Request) {
	var req editRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, r, http.StatusBadRequest, CodeInvalidRequest, "invalid json body")
		return
	}
	if req.OldString == "" {
		writeError(w, r, http.StatusBadRequest, CodeInvalidRequest, "old_string is required")
		return
	}
	path, err := f.host.resolveHostPath(strings.TrimSpace(req.Path), true, true)
	if err != nil {
		writePathError(w, r, err)
		return
	}
	by, ok := fsCaller(w, r)
	if !ok {
		return
	}
	var matches int
	etag, err := f.replaceFile(path, req.IfMatch, func(body []byte) ([]byte, error) {
		matches = strings.Count(string(body), req.OldString)
		if matches != 1 {
			return nil, errEditMatches
		}
		return []byte(strings.Replace(string(body), req.OldString, req.NewString, 1)), nil
	})
	if errors.Is(err, errEditMatches) {
		writeError(w, r, http.StatusConflict, CodeConflict, fmt.Sprintf("expected exactly 1 match, got %d", matches))
		return
	}
	if err != nil {
		writePathError(w, r, err)
		return
	}
	f.changed(path, by)
	writeJSON(w, http.StatusOK, editResponse{Replaced: true, Etag: etag})
}

type globRequest struct {
	Pattern string `json:"pattern"`
	Cwd     string `json:"cwd"`
	Limit   *int   `json:"limit"`
}

// globResponse is the reply of POST /fs/glob. Entries is Paths again, in the same order, saying
// which match is a folder.
type globResponse struct {
	Paths     []string    `json:"paths"`
	Entries   []globEntry `json:"entries"`
	Truncated bool        `json:"truncated"`
}

type globEntry struct {
	Path  string `json:"path"`
	IsDir bool   `json:"is_dir"`
}

type pathMtime struct {
	path  string
	mtime int64
	isDir bool
}

// handleGlob is POST /fs/glob: doublestar matches under cwd (the owner's home when omitted),
// newest first, up to limit. Each match is in paths and, with is_dir, in entries.
func (f *fsHost) handleGlob(w http.ResponseWriter, r *http.Request) {
	var req globRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, r, http.StatusBadRequest, CodeInvalidRequest, "invalid json body")
		return
	}
	if strings.TrimSpace(req.Pattern) == "" {
		writeError(w, r, http.StatusBadRequest, CodeInvalidRequest, "pattern is required")
		return
	}
	cwd := strings.TrimSpace(req.Cwd)
	if cwd == "" {
		cwd = f.host.defaultCwd()
	}
	cwdResolved, err := f.host.resolveHostPath(cwd, true, false)
	if err != nil {
		writePathError(w, r, err)
		return
	}
	limit := 500
	if req.Limit != nil {
		limit = *req.Limit
	}
	if limit < 1 {
		writeError(w, r, http.StatusBadRequest, CodeInvalidRequest, "limit must be positive")
		return
	}

	matches, err := doublestar.Glob(os.DirFS(cwdResolved), req.Pattern)
	if err != nil {
		writeError(w, r, http.StatusBadRequest, CodeInvalidRequest, err.Error())
		return
	}
	items := make([]pathMtime, 0, len(matches))
	for _, rel := range matches {
		abs := filepath.Join(cwdResolved, rel)
		resolved, err := f.host.resolveHostPath(abs, true, false)
		if err != nil {
			continue
		}
		fi, err := os.Stat(resolved)
		if err != nil {
			continue
		}
		items = append(items, pathMtime{path: resolved, mtime: fi.ModTime().UnixNano(), isDir: fi.IsDir()})
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].mtime == items[j].mtime {
			return items[i].path < items[j].path
		}
		return items[i].mtime > items[j].mtime
	})
	truncated := false
	if len(items) > limit {
		items = items[:limit]
		truncated = true
	}
	paths := make([]string, len(items))
	entries := make([]globEntry, len(items))
	for i, it := range items {
		paths[i], entries[i] = it.path, globEntry{Path: it.path, IsDir: it.isDir}
	}
	writeJSON(w, http.StatusOK, globResponse{Paths: paths, Entries: entries, Truncated: truncated})
}

type grepRequest struct {
	Pattern  string `json:"pattern"`
	Cwd      string `json:"cwd"`
	Glob     string `json:"glob"`
	Limit    *int   `json:"limit"`
	MaxBytes *int   `json:"max_bytes"`
}

type grepMatch struct {
	Path string `json:"path"`
	Line int    `json:"line"`
	Text string `json:"text"`
}

type grepResponse struct {
	Matches   []grepMatch `json:"matches"`
	Truncated bool        `json:"truncated"`
}

// handleGrep is POST /fs/grep: ripgrep matches under cwd (the owner's home when omitted),
// bounded by limit and max_bytes. ripgrep is a process of its own and runs as the caller's
// account (runAs): asCaller's filesystem identity does not reach a child, which would read as Nas. ripgrep's output is streamed and ripgrep is stopped once a
// bound is hit, so a broad pattern costs only the matches returned.
func (f *fsHost) handleGrep(w http.ResponseWriter, r *http.Request) {
	var req grepRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, r, http.StatusBadRequest, CodeInvalidRequest, "invalid json body")
		return
	}
	if strings.TrimSpace(req.Pattern) == "" {
		writeError(w, r, http.StatusBadRequest, CodeInvalidRequest, "pattern is required")
		return
	}
	cwd := strings.TrimSpace(req.Cwd)
	if cwd == "" {
		cwd = f.host.defaultCwd()
	}
	cwdResolved, err := f.host.resolveHostPath(cwd, true, false)
	if err != nil {
		writePathError(w, r, err)
		return
	}
	limit := 200
	if req.Limit != nil {
		limit = *req.Limit
	}
	if limit < 1 {
		writeError(w, r, http.StatusBadRequest, CodeInvalidRequest, "limit must be positive")
		return
	}
	maxBytes := 65536
	if req.MaxBytes != nil {
		maxBytes = *req.MaxBytes
	}
	if maxBytes < 1 {
		writeError(w, r, http.StatusBadRequest, CodeInvalidRequest, "max_bytes must be positive")
		return
	}

	args := []string{"--json", "--color", "never", "-e", req.Pattern}
	if g := strings.TrimSpace(req.Glob); g != "" {
		args = append(args, "--glob", g)
	}
	args = append(args, cwdResolved)
	cmd := exec.CommandContext(r.Context(), "rg", args...)
	f.host.runAs(cmd, f.host.callerAccount(r.Context()))
	stderr := &limitBuffer{max: 64 << 10, stop: func() {}}
	cmd.Stderr = stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, CodeInternal, "rg: "+err.Error())
		return
	}
	if err := cmd.Start(); err != nil {
		writeError(w, r, http.StatusInternalServerError, CodeInternal, "rg: "+err.Error())
		return
	}

	matches := make([]grepMatch, 0)
	truncated := false
	byteCount := 0
	br := bufio.NewReaderSize(stdout, readChunk)
	for !truncated {
		line, rerr := br.ReadSlice('\n')
		if rerr == bufio.ErrBufferFull {
			if err := discardLine(br); err != nil {
				break
			}
			continue
		}
		if len(line) > 0 {
			var ev struct {
				Type string `json:"type"`
				Data struct {
					Path struct {
						Text string `json:"text"`
					} `json:"path"`
					LineNumber int `json:"line_number"`
					Lines      struct {
						Text string `json:"text"`
					} `json:"lines"`
				} `json:"data"`
			}
			if json.Unmarshal(line, &ev) == nil && ev.Type == "match" {
				abs := ev.Data.Path.Text
				if !filepathIsAbs(abs) {
					abs = filepath.Join(cwdResolved, abs)
				}
				if resolved, err := f.host.resolveHostPath(abs, true, false); err == nil {
					m := grepMatch{Path: resolved, Line: ev.Data.LineNumber, Text: strings.TrimRight(ev.Data.Lines.Text, "\n")}
					entryLen := len(m.Path) + len(m.Text) + 16
					if len(matches) >= limit || byteCount+entryLen > maxBytes {
						truncated = true
					} else {
						matches = append(matches, m)
						byteCount += entryLen
					}
				}
			}
		}
		if rerr != nil {
			break
		}
	}
	if truncated {
		_ = cmd.Process.Kill()
	}
	if err := cmd.Wait(); err != nil && !truncated {
		if ee, ok := err.(*exec.ExitError); !ok || (ee.ExitCode() != 1 && !(ee.ExitCode() == 2 && onlyUnreadable(stderr.buf.String()))) {
			if clientGone(r) {
				return
			}
			writeError(w, r, http.StatusInternalServerError, CodeInternal, "rg: "+err.Error())
			return
		}
	}
	writeJSON(w, http.StatusOK, grepResponse{Matches: matches, Truncated: truncated})
}

// onlyUnreadable reports whether ripgrep's errors are all files and folders the account it ran as
// may not read. Those are skipped, as a search from that account's own terminal skips them, and
// the matches found elsewhere stand; any other error fails the search.
func onlyUnreadable(stderr string) bool {
	lines := strings.Split(strings.TrimSpace(stderr), "\n")
	for _, line := range lines {
		if !strings.Contains(line, "Permission denied") {
			return false
		}
	}
	return true
}

// headerBy names who a write is for: "user" or "helper:<task_id>". Absent is recorded as
// "unknown", which is what an agent or script that does not say sends.
const headerBy = "X-Dadi-By"

var byPattern = regexp.MustCompile(`^(user|helper:[A-Za-z0-9._-]{1,128})$`)

// fsCaller returns the attribution of a mutating request, or answers 400 and reports false.
func fsCaller(w http.ResponseWriter, r *http.Request) (string, bool) {
	by := r.Header.Get(headerBy)
	if by == "" {
		return "unknown", true
	}
	if !byPattern.MatchString(by) {
		writeError(w, r, http.StatusBadRequest, CodeInvalidRequest, headerBy+" must be user or helper:<task_id>")
		return "", false
	}
	return by, true
}

// changed puts path right in the file name index and publishes an fs_changed event for it, which a mutation has just written, created,
// moved or removed. Only paths in the owner's home are announced. A path that is gone has mtime 0.
func (f *fsHost) changed(path, by string) {
	if node, at := f.index.touch(path); node != nil {
		go func() {
			if err := f.index.as(func() error { f.index.walk(node, at); return nil }); err != nil {
				slog.Error("new folder not read into the file name index", "code", LogFindIndexFailed, "path", at, "err", err)
			}
		}()
	}
	if f.bus == nil || !pathUnderPrefix(path, f.host.ownerHome) {
		return
	}
	var mtime int64
	if info, err := os.Lstat(path); err == nil {
		mtime = info.ModTime().UnixNano()
	}
	f.bus.publishFS(path, mtime, by)
}

// errEditMatches is an edit whose old_string did not occur exactly once.
var errEditMatches = errors.New("edit does not match once")

// fsEtag is a file's validator: its modification time in nanoseconds and its size, so a change
// that keeps the timestamp but not the length is still seen. Clients treat it as opaque.
func fsEtag(info fs.FileInfo) string {
	return fmt.Sprintf("%d-%d", info.ModTime().UnixNano(), info.Size())
}

// replaceFile reads path (when it exists), checks ifMatch against it, applies edit to its bytes
// and replaces the file atomically with the result, under one lock so the check and the rename
// are a single step. It returns the new etag.
func (f *fsHost) replaceFile(path, ifMatch string, edit func(old []byte) ([]byte, error)) (string, error) {
	f.writeMu.Lock()
	defer f.writeMu.Unlock()
	info, err := os.Stat(path)
	var old []byte
	switch {
	case err == nil:
		if ifMatch != "" && fsEtag(info) != ifMatch {
			return "", fmt.Errorf("%w: it is now %s, not %s", errFileConflict, fsEtag(info), ifMatch)
		}
		if old, err = os.ReadFile(path); err != nil {
			return "", err
		}
	case errors.Is(err, fs.ErrNotExist):
		if ifMatch != "" {
			return "", fmt.Errorf("%w: it no longer exists", errFileConflict)
		}
		info = nil
	default:
		return "", err
	}
	body, err := edit(old)
	if err != nil {
		return "", err
	}
	if err := writeFileAtomic(path, body, info); err != nil {
		return "", err
	}
	after, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	return fsEtag(after), nil
}

// writeFileAtomic replaces path with body through a temporary file in the same folder: written,
// synced and renamed over the target, so a crash or failure leaves the old content (or no file)
// and never a half-written one. The mode and owner of the file it replaces (prior, nil for a new
// file) carry over. A new file is 0664 in a group-writable folder (the six home folders, shared
// with dadi) and 0644 elsewhere, so nothing new at the top of a home, where startup
// files run as the owner, is writable by the group. In the owner's home the writer usually cannot give the file
// back to another account; then only the group is kept, and a group that cannot be kept is logged.
func writeFileAtomic(path string, body []byte, prior fs.FileInfo) error {
	if real, err := filepath.EvalSymlinks(path); err == nil {
		path = real
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".dadi-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	mode := fs.FileMode(0o644)
	if prior != nil {
		mode = prior.Mode().Perm()
	} else if dir, err := os.Stat(filepath.Dir(path)); err == nil && dir.Mode().Perm()&0o020 != 0 {
		mode = 0o664
	}
	if _, err := tmp.Write(body); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(mode); err != nil {
		tmp.Close()
		return err
	}
	if prior != nil {
		if st, ok := prior.Sys().(*syscall.Stat_t); ok {
			if tmp.Chown(int(st.Uid), int(st.Gid)) != nil {
				if err := tmp.Chown(-1, int(st.Gid)); err != nil {
					slog.Warn("write keeps a different group than the file it replaced", "code", CodeInternal, "path", path, "err", err)
				}
			}
		}
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// register mounts the /fs routes on mux, each run as the account its caller names (asCaller).
func (f *fsHost) register(mux *http.ServeMux) {
	mux.HandleFunc("POST /fs/read", f.asCaller(f.handleRead))
	mux.HandleFunc("POST /fs/read_bytes", f.asCaller(f.handleReadBytes))
	mux.HandleFunc("POST /fs/write", f.asCaller(f.handleWrite))
	mux.HandleFunc("POST /fs/edit", f.asCaller(f.handleEdit))
	mux.HandleFunc("POST /fs/glob", f.asCaller(f.handleGlob))
	mux.HandleFunc("POST /fs/find", f.asCaller(f.handleFind))
	mux.HandleFunc("GET /fs/folders", f.asCaller(f.handleFolders))
	mux.HandleFunc("POST /fs/grep", f.asCaller(f.handleGrep))
	mux.HandleFunc("GET /fs/list", f.asCaller(f.handleList))
	mux.HandleFunc("GET /fs/stat", f.asCaller(f.handleStat))
	mux.HandleFunc("GET /fs/raw", f.asCaller(f.handleRaw))
	mux.HandleFunc("POST /fs/upload", f.asCaller(f.handleUpload))
	mux.HandleFunc("POST /fs/mkdir", f.asCaller(f.handleMkdir))
	mux.HandleFunc("POST /fs/move", f.asCaller(f.handleMove))
	mux.HandleFunc("POST /fs/trash", f.asCaller(f.handleTrash))
}

// accountKey carries the account asCaller chose in a request's context.
type accountKey struct{}

// callerAccount is the account asCaller put in ctx, else the agent account.
func (h *hostRuntime) callerAccount(ctx context.Context) account {
	if a, ok := ctx.Value(accountKey{}).(account); ok {
		return a
	}
	return h.agent
}

// asCaller serves h with the filesystem identity of the account the request's X-Dadi-By names
// (hostRuntime.accountFor): the owner for "user" on the owner's home, dadi otherwise, so a write
// belongs to whoever made it, as from their own terminal. Only an owner caller (callerGate) may
// name "user": from the box it is 403 forbidden. A missing owner is 503 owner_missing.
func (f *fsHost) asCaller(h http.HandlerFunc) http.HandlerFunc {
	if !f.host.switchUser {
		return h
	}
	return func(w http.ResponseWriter, r *http.Request) {
		by := r.Header.Get(headerBy)
		if by == "user" && callerFrom(r.Context()).Kind != callerOwner {
			writeError(w, r, http.StatusForbidden, CodeForbidden, headerBy+": user is for the owner's devices; a caller on the box works as "+f.host.agent.name)
			return
		}
		a, err := f.host.accountFor(by)
		if errors.Is(err, errOwnerMissing) {
			writeError(w, r, http.StatusServiceUnavailable, CodeOwnerMissing, err.Error())
			return
		}
		if err != nil {
			writeError(w, r, http.StatusInternalServerError, CodeInternal, err.Error())
			return
		}
		r = r.WithContext(context.WithValue(r.Context(), accountKey{}, a))
		if err := f.host.asAccount(a, func() error { h(w, r); return nil }); err != nil {
			writeError(w, r, http.StatusInternalServerError, CodeInternal, err.Error())
		}
	}
}
