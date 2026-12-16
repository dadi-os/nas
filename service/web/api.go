package web

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
)

// maxBody bounds a request body.
const maxBody = 64 << 10

// Register mounts the /web routes on mux. writeError and writeJSON are Nas's response writers.
func Register(mux *http.ServeMux, s *Store,
	writeError func(http.ResponseWriter, *http.Request, int, string, string),
	writeJSON func(http.ResponseWriter, int, any)) {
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

	mux.HandleFunc("GET /web/tree", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, s.Tree())
	})
	mux.HandleFunc("POST /web/groups", func(w http.ResponseWriter, r *http.Request) {
		var req GroupCreate
		if decode(w, r, &req) {
			g, err := s.CreateGroup(req)
			reply(w, r, http.StatusCreated, g, err)
		}
	})
	mux.HandleFunc("PATCH /web/groups/{id}", func(w http.ResponseWriter, r *http.Request) {
		var req GroupPatch
		if decode(w, r, &req) {
			g, err := s.UpdateGroup(r.PathValue("id"), req)
			reply(w, r, http.StatusOK, g, err)
		}
	})
	mux.HandleFunc("DELETE /web/groups/{id}", func(w http.ResponseWriter, r *http.Request) {
		done(w, r, s.DeleteGroup(r.PathValue("id")))
	})
	mux.HandleFunc("POST /web/workspaces", func(w http.ResponseWriter, r *http.Request) {
		var req WorkspaceCreate
		if decode(w, r, &req) {
			created, err := s.CreateWorkspace(req)
			reply(w, r, http.StatusCreated, created, err)
		}
	})
	mux.HandleFunc("PATCH /web/workspaces/{id}", func(w http.ResponseWriter, r *http.Request) {
		var req WorkspacePatch
		if decode(w, r, &req) {
			ws, err := s.UpdateWorkspace(r.PathValue("id"), req)
			reply(w, r, http.StatusOK, ws, err)
		}
	})
	mux.HandleFunc("DELETE /web/workspaces/{id}", func(w http.ResponseWriter, r *http.Request) {
		done(w, r, s.DeleteWorkspace(r.PathValue("id")))
	})
	mux.HandleFunc("POST /web/workspaces/{id}/tabs", func(w http.ResponseWriter, r *http.Request) {
		var req TabCreate
		if decode(w, r, &req) {
			tab, err := s.CreateTab(r.PathValue("id"), req)
			reply(w, r, http.StatusCreated, tab, err)
		}
	})
	mux.HandleFunc("GET /web/tabs/{id}", func(w http.ResponseWriter, r *http.Request) {
		tab, err := s.Tab(r.PathValue("id"))
		reply(w, r, http.StatusOK, tab, err)
	})
	mux.HandleFunc("PATCH /web/tabs/{id}", func(w http.ResponseWriter, r *http.Request) {
		var req TabPatch
		if decode(w, r, &req) {
			patched, err := s.PatchTab(r.PathValue("id"), req)
			reply(w, r, http.StatusOK, patched, err)
		}
	})
	mux.HandleFunc("DELETE /web/tabs/{id}", func(w http.ResponseWriter, r *http.Request) {
		done(w, r, s.DeleteTab(r.PathValue("id")))
	})
}
