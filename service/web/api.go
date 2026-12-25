package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// maxBody bounds a request body.
const maxBody = 64 << 10

// Register mounts the /web routes on mux. writeError and writeJSON are Nas's response writers.
func Register(mux *http.ServeMux, m *Manager,
	writeError func(http.ResponseWriter, *http.Request, int, string, string),
	writeJSON func(http.ResponseWriter, int, any)) {
	s := m.Store()
	fail := func(w http.ResponseWriter, r *http.Request, err error) {
		var e Error
		if errors.As(err, &e) {
			writeError(w, r, e.Status, e.Code, e.Message)
			return
		}
		writeError(w, r, http.StatusInternalServerError, CodeInternal, err.Error())
	}
	decode := func(w http.ResponseWriter, r *http.Request, into any) bool {
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody))
		dec.DisallowUnknownFields()
		if err := dec.Decode(into); err != nil {
			message := "invalid json body: " + err.Error()
			if errors.Is(err, io.EOF) {
				message = "a json body is required"
			}
			writeError(w, r, http.StatusBadRequest, CodeInvalidRequest, message)
			return false
		}
		return true
	}
	// reply runs a store call that returns a value and writes it, or its error.
	reply := func(w http.ResponseWriter, r *http.Request, status int, v any, err error) {
		if err != nil {
			fail(w, r, err)
			return
		}
		writeJSON(w, status, v)
	}
	done := func(w http.ResponseWriter, r *http.Request, err error) {
		if err != nil {
			fail(w, r, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}

	registerSync(mux, s, writeError, writeJSON, fail)
	mux.HandleFunc("GET /web/tree", func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("v") {
		case "4":
			writeJSON(w, http.StatusOK, s.Tree())
		case "":
			writeJSON(w, http.StatusOK, s.Tree().Schema3())
		default:
			fail(w, r, invalid("v must be 4 or absent"))
		}
	})
	mux.HandleFunc("POST /web/workspaces", func(w http.ResponseWriter, r *http.Request) {
		var req WorkspaceCreate
		if decode(w, r, &req) {
			created, err := m.CreateWorkspace(r.Context(), req)
			reply(w, r, http.StatusCreated, created, err)
		}
	})
	mux.HandleFunc("PATCH /web/workspaces/{id}", func(w http.ResponseWriter, r *http.Request) {
		var req WorkspacePatch
		if decode(w, r, &req) {
			if err := s.userWorkspace(r.PathValue("id")); err != nil {
				fail(w, r, err)
				return
			}
			ws, err := m.UpdateWorkspace(r.Context(), r.PathValue("id"), req)
			reply(w, r, http.StatusOK, ws, err)
		}
	})
	mux.HandleFunc("DELETE /web/workspaces/{id}", func(w http.ResponseWriter, r *http.Request) {
		if err := s.userWorkspace(r.PathValue("id")); err != nil {
			fail(w, r, err)
			return
		}
		err := s.DeleteWorkspace(r.PathValue("id"))
		reply(w, r, http.StatusOK, struct{}{}, err)
	})
	mux.HandleFunc("POST /web/workspaces/{id}/tabs", func(w http.ResponseWriter, r *http.Request) {
		var req TabCreate
		if decode(w, r, &req) {
			if err := s.userWorkspace(r.PathValue("id")); err != nil {
				fail(w, r, err)
				return
			}
			tab, made, err := m.CreateTabOnce(r.Context(), r.PathValue("id"), req, "user")
			status := http.StatusCreated
			if !made {
				status = http.StatusOK
			}
			reply(w, r, status, tab, err)
		}
	})
	mux.HandleFunc("POST /web/workspaces/{id}/folders", func(w http.ResponseWriter, r *http.Request) {
		var req FolderCreate
		if decode(w, r, &req) {
			folder, made, err := s.CreateFolder(r.PathValue("id"), req)
			status := http.StatusCreated
			if !made {
				status = http.StatusOK
			}
			reply(w, r, status, folder, err)
		}
	})
	mux.HandleFunc("PATCH /web/folders/{id}", func(w http.ResponseWriter, r *http.Request) {
		var req FolderPatch
		if decode(w, r, &req) {
			folder, err := s.UpdateFolder(r.PathValue("id"), req)
			reply(w, r, http.StatusOK, folder, err)
		}
	})
	mux.HandleFunc("DELETE /web/folders/{id}", func(w http.ResponseWriter, r *http.Request) {
		done(w, r, s.DeleteFolder(r.PathValue("id")))
	})
	mux.HandleFunc("GET /web/agent-workspaces", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, AgentWorkspaceList{AgentWorkspaces: s.AgentWorkspaces()})
	})
	mux.HandleFunc("DELETE /web/agent-workspaces/{agent_id}", func(w http.ResponseWriter, r *http.Request) {
		removal, err := m.RemoveAgentWorkspace(r.PathValue("agent_id"))
		reply(w, r, http.StatusOK, removal, err)
	})
	mux.HandleFunc("GET /web/tabs/{id}", func(w http.ResponseWriter, r *http.Request) {
		tab, err := m.Tab(r.PathValue("id"))
		reply(w, r, http.StatusOK, tab, err)
	})
	mux.HandleFunc("PATCH /web/tabs/{id}", func(w http.ResponseWriter, r *http.Request) {
		var req TabPatch
		if decode(w, r, &req) {
			if err := s.userTab(r.PathValue("id"), req.WorkspaceID); err != nil {
				fail(w, r, err)
				return
			}
			patched, err := m.PatchTab(r.Context(), r.PathValue("id"), req)
			reply(w, r, http.StatusOK, patched, err)
		}
	})
	mux.HandleFunc("POST /web/tabs/{id}/become", func(w http.ResponseWriter, r *http.Request) {
		var req TabBecome
		if decode(w, r, &req) {
			tab, err := m.Become(r.Context(), r.PathValue("id"), req)
			reply(w, r, http.StatusOK, tab, err)
		}
	})
	mux.HandleFunc("PATCH /web/tabs/{id}/local", func(w http.ResponseWriter, r *http.Request) {
		var req LocalPatch
		if decode(w, r, &req) {
			tab, err := s.UpdateLocal(r.PathValue("id"), req)
			reply(w, r, http.StatusOK, tab, err)
		}
	})
	mux.HandleFunc("POST /web/tabs/{id}/opened", func(w http.ResponseWriter, r *http.Request) {
		tab, err := m.MarkOpened(r.PathValue("id"))
		reply(w, r, http.StatusOK, tab, err)
	})
	mux.HandleFunc("PUT /web/tabs/{id}/favicon", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Content-Type") == "" {
			writeError(w, r, http.StatusBadRequest, CodeInvalidRequest, "Content-Type is required")
			return
		}
		data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxIconBytes+1))
		if err != nil {
			var tooLarge *http.MaxBytesError
			if errors.As(err, &tooLarge) {
				writeError(w, r, http.StatusRequestEntityTooLarge, CodeFaviconTooLarge, fmt.Sprintf("the icon is over %d bytes", maxIconBytes))
				return
			}
			writeError(w, r, http.StatusBadRequest, CodeInvalidRequest, "reading the body failed: "+err.Error())
			return
		}
		tab, err := m.SetFavicon(r.PathValue("id"), r.Header.Get("Content-Type"), data)
		reply(w, r, http.StatusOK, tab, err)
	})
	mux.HandleFunc("DELETE /web/tabs/{id}", func(w http.ResponseWriter, r *http.Request) {
		done(w, r, m.ForceClose(r.Context(), r.PathValue("id")))
	})
	mux.HandleFunc("POST /web/tabs/{id}/navigate", func(w http.ResponseWriter, r *http.Request) {
		var req TabNavigate
		if decode(w, r, &req) {
			done(w, r, m.Navigate(r.Context(), r.PathValue("id"), req))
		}
	})
	mux.HandleFunc("POST /web/tabs/{id}/close", func(w http.ResponseWriter, r *http.Request) {
		closed, err := m.Close(r.Context(), r.PathValue("id"))
		if err != nil || closed {
			done(w, r, err)
			return
		}
		tab, err := m.Tab(r.PathValue("id"))
		reply(w, r, http.StatusAccepted, tab, err)
	})
	mux.HandleFunc("POST /web/tabs/{id}/freeze", func(w http.ResponseWriter, r *http.Request) {
		tab, err := m.Freeze(r.Context(), r.PathValue("id"))
		reply(w, r, http.StatusOK, tab, err)
	})
	mux.HandleFunc("POST /web/tabs/{id}/wake", func(w http.ResponseWriter, r *http.Request) {
		tab, err := m.Wake(r.Context(), r.PathValue("id"))
		reply(w, r, http.StatusOK, tab, err)
	})
	mux.HandleFunc("GET /web/tabs/{id}/snapshot", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("live") == "1" {
			img, err := m.LiveSnapshot(r.Context(), r.PathValue("id"))
			if err != nil {
				fail(w, r, err)
				return
			}
			w.Header().Set("Content-Type", "image/jpeg")
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("X-Snapshot-At", time.Now().UTC().Format(time.RFC3339Nano))
			_, _ = w.Write(img)
			return
		}
		img, version, err := m.Snapshot(r.PathValue("id"))
		if err != nil {
			fail(w, r, err)
			return
		}
		w.Header().Set("Content-Type", "image/jpeg")
		w.Header().Set("ETag", fmt.Sprintf(`"%d"`, version))
		w.Header().Set("Cache-Control", "private, max-age=0, must-revalidate")
		if r.Header.Get("If-None-Match") == fmt.Sprintf(`"%d"`, version) {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		_, _ = w.Write(img)
	})
	mux.HandleFunc("GET /web/tabs/{id}/favicon", func(w http.ResponseWriter, r *http.Request) {
		key := r.URL.Query().Get("v")
		icon, err := m.Favicon(r.PathValue("id"), key)
		if err != nil {
			fail(w, r, err)
			return
		}
		h := w.Header()
		h.Set("Content-Type", icon.ContentType)
		h.Set("ETag", icon.ETag)
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; sandbox")
		if key != "" {
			h.Set("Cache-Control", "private, max-age=31536000, immutable")
		} else {
			h.Set("Cache-Control", "private, max-age=0, must-revalidate")
		}
		if r.Header.Get("If-None-Match") == icon.ETag {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		_, _ = w.Write(icon.Data)
	})
	mux.HandleFunc("POST /web/tabs/{id}/input", func(w http.ResponseWriter, r *http.Request) {
		var req InputRequest
		if decode(w, r, &req) {
			ack, err := m.Input(r.Context(), r.PathValue("id"), req.Events)
			reply(w, r, http.StatusOK, ack, err)
		}
	})
	mux.HandleFunc("GET /web/tabs/{id}/stream", func(w http.ResponseWriter, r *http.Request) {
		p, err := streamParams(r)
		if err != nil {
			fail(w, r, err)
			return
		}
		serveStream(w, r, m, r.PathValue("id"), p, fail)
	})
	mux.HandleFunc("GET /web/tabs/{id}/pty", func(w http.ResponseWriter, r *http.Request) {
		cols, rows, err := PTYSize(r)
		if err == nil {
			err = m.ServePTY(w, r, r.PathValue("id"), cols, rows)
		}
		if err != nil {
			fail(w, r, err)
		}
	})
	mux.HandleFunc("POST /web/tabs/{id}/rtc/offer", func(w http.ResponseWriter, r *http.Request) {
		var req RTCOfferRequest
		if decode(w, r, &req) {
			answer, err := m.OfferRTC(r.Context(), r.PathValue("id"), req)
			reply(w, r, http.StatusOK, answer, err)
		}
	})
	mux.HandleFunc("GET /web/tabs/{id}/rtc/{session}", func(w http.ResponseWriter, r *http.Request) {
		stats, err := m.RTCStats(r.PathValue("id"), r.PathValue("session"))
		reply(w, r, http.StatusOK, stats, err)
	})
	mux.HandleFunc("DELETE /web/tabs/{id}/rtc/{session}", func(w http.ResponseWriter, r *http.Request) {
		done(w, r, m.CloseRTC(r.PathValue("id"), r.PathValue("session")))
	})
	mux.HandleFunc("POST /web/tabs/{id}/prompts/{pid}", func(w http.ResponseWriter, r *http.Request) {
		var req PromptAnswer
		if decode(w, r, &req) {
			done(w, r, m.AnswerPrompt(r.Context(), r.PathValue("id"), r.PathValue("pid"), req))
		}
	})
}

func streamParam(r *http.Request, name string, def, lo, hi int) (int, error) {
	raw := r.URL.Query().Get(name)
	if raw == "" {
		return def, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < lo || n > hi {
		return 0, invalid("%s must be %d to %d", name, lo, hi)
	}
	return n, nil
}

func streamParams(r *http.Request) (StreamParams, error) {
	var p StreamParams
	var err error
	if p.FPS, err = streamParam(r, "fps", StreamDefaultFPS, 1, StreamMaxFPS); err != nil {
		return p, err
	}
	if p.Width, err = streamParam(r, "width", StreamDefaultWidth, StreamMinWidth, StreamMaxWidth); err != nil {
		return p, err
	}
	p.Kbps, err = streamParam(r, "kbps", StreamDefaultKbps, StreamMinKbps, StreamMaxKbps)
	return p, err
}

// streamFirstWait bounds how long a viewer waits for its first bytes before the request fails
// with the encoder's error.
const streamFirstWait = 15 * time.Second

// serveStream sends a tab's H.264 as one chunked response (Annex B, an access unit delimiter
// after every frame, a keyframe first). The first bytes are awaited before the headers so a
// capture or encoder failure is still a JSON error. The viewer leaves, and with the last one the
// encoder exits, when the client disconnects or the stream ends.
func serveStream(w http.ResponseWriter, r *http.Request, m *Manager, tab string, p StreamParams, fail func(http.ResponseWriter, *http.Request, error)) {
	v, err := m.Subscribe(r.Context(), tab, p)
	if err != nil {
		fail(w, r, err)
		return
	}
	defer v.Close()
	wait, cancel := context.WithTimeout(r.Context(), streamFirstWait)
	first, err := v.next(wait)
	cancel()
	if err != nil {
		if r.Context().Err() == nil {
			fail(w, r, internal("stream of tab %s: %v", tab, err))
		}
		return
	}
	w.Header().Set("Content-Type", "video/h264")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	rc := http.NewResponseController(w)
	for c := first; ; {
		if _, err := w.Write(delimitAfter(c.data)); err != nil {
			return
		}
		if err := rc.Flush(); err != nil {
			return
		}
		if c.cause != nil {
			c.cause.firstByte(time.Now())
		}
		if c, err = v.next(r.Context()); err != nil {
			return
		}
	}
}

// Headers of the sync routes.
const (
	headerSyncDevice    = "X-Dadi-Device"
	headerSyncUpdatedAt = "X-Dadi-Updated-At"
)

func syncETag(version int64) string { return `"` + strconv.FormatInt(version, 10) + `"` }

// registerSync mounts the sync blob routes: one opaque blob per user workspace, which Nas stores
// and never reads.
func registerSync(mux *http.ServeMux, s *Store,
	writeError func(http.ResponseWriter, *http.Request, int, string, string),
	writeJSON func(http.ResponseWriter, int, any),
	fail func(http.ResponseWriter, *http.Request, error)) {
	mux.HandleFunc("GET /web/workspaces/{id}/sync", func(w http.ResponseWriter, r *http.Request) {
		blob, err := s.SyncGet(r.PathValue("id"))
		if err != nil {
			fail(w, r, err)
			return
		}
		h := w.Header()
		h.Set("Content-Type", "application/octet-stream")
		h.Set("ETag", syncETag(blob.Version))
		h.Set("Cache-Control", "no-store")
		h.Set(headerSyncUpdatedAt, blob.UpdatedAt.Format(time.RFC3339Nano))
		if blob.Device != "" {
			h.Set(headerSyncDevice, blob.Device)
		}
		if r.Header.Get("If-None-Match") == syncETag(blob.Version) {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		_, _ = w.Write(blob.Data)
	})
	mux.HandleFunc("PUT /web/workspaces/{id}/sync", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		if err := s.syncWorkspace(id); err != nil {
			fail(w, r, err)
			return
		}
		if typ, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); typ != "application/octet-stream" {
			writeError(w, r, http.StatusUnsupportedMediaType, CodeSyncContentType, "the sync blob must be sent as application/octet-stream")
			return
		}
		expect, ok := syncPrecondition(w, r, true, writeError)
		if !ok {
			return
		}
		if r.ContentLength > MaxSyncBytes {
			writeError(w, r, http.StatusRequestEntityTooLarge, CodeSyncTooLarge, fmt.Sprintf("the sync blob is over %d bytes", MaxSyncBytes))
			return
		}
		data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, MaxSyncBytes))
		if err != nil {
			var tooLarge *http.MaxBytesError
			if errors.As(err, &tooLarge) {
				writeError(w, r, http.StatusRequestEntityTooLarge, CodeSyncTooLarge, fmt.Sprintf("the sync blob is over %d bytes", MaxSyncBytes))
				return
			}
			writeError(w, r, http.StatusBadRequest, CodeInvalidRequest, "reading the body failed: "+err.Error())
			return
		}
		v, current, err := s.SyncPut(id, r.Header.Get(headerSyncDevice), expect, data)
		if err != nil {
			var e Error
			if errors.As(err, &e) && e.Code == CodeSyncConflict && current > 0 {
				w.Header().Set("ETag", syncETag(current))
			}
			fail(w, r, err)
			return
		}
		w.Header().Set("ETag", syncETag(v.Version))
		writeJSON(w, http.StatusOK, v)
	})
	mux.HandleFunc("DELETE /web/workspaces/{id}/sync", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		if err := s.syncWorkspace(id); err != nil {
			fail(w, r, err)
			return
		}
		expect, ok := syncPrecondition(w, r, false, writeError)
		if !ok {
			return
		}
		current, err := s.SyncDelete(id, expect)
		if err != nil {
			var e Error
			if errors.As(err, &e) && e.Code == CodeSyncConflict && current > 0 {
				w.Header().Set("ETag", syncETag(current))
			}
			fail(w, r, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
}

// syncPrecondition reads the version a write expects: If-Match <version>, or for a first write
// (firstOK) If-None-Match: * which is 0. It answers 428 or 400 itself and reports false.
func syncPrecondition(w http.ResponseWriter, r *http.Request, firstOK bool,
	writeError func(http.ResponseWriter, *http.Request, int, string, string)) (int64, bool) {
	match, none := strings.TrimSpace(r.Header.Get("If-Match")), strings.TrimSpace(r.Header.Get("If-None-Match"))
	switch {
	case match != "" && none != "":
		writeError(w, r, http.StatusBadRequest, CodeInvalidRequest, "give If-Match or If-None-Match, not both")
	case none == "*" && firstOK:
		return 0, true
	case match != "":
		v, err := strconv.ParseInt(strings.Trim(match, `"`), 10, 64)
		if err != nil || v <= 0 {
			writeError(w, r, http.StatusBadRequest, CodeInvalidRequest, "If-Match must be a version from an earlier answer")
			return 0, false
		}
		return v, true
	case firstOK:
		writeError(w, r, http.StatusPreconditionRequired, CodeSyncPrecondition, "send If-Match: <version> to replace the blob, or If-None-Match: * for the first write")
	default:
		writeError(w, r, http.StatusPreconditionRequired, CodeSyncPrecondition, "send If-Match: <version> to delete the blob")
	}
	return 0, false
}
