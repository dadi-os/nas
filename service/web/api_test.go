package web

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func testWriteError(w http.ResponseWriter, _ *http.Request, status int, code, message string) {
	var body ErrorBody
	body.Error.Type, body.Error.Message = code, message
	testWriteJSON(w, status, body)
}

func testWriteJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

type api struct {
	t   *testing.T
	mux *http.ServeMux
	h   *mgr
}

func newAPI(t *testing.T) *api {
	h := newMgr(t)
	mux := http.NewServeMux()
	Register(mux, h.Manager, testWriteError, testWriteJSON)
	return &api{t: t, mux: mux, h: h}
}

func (a *api) call(method, path, body string, into any) *httptest.ResponseRecorder {
	a.t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	rec := httptest.NewRecorder()
	a.mux.ServeHTTP(rec, req)
	if into != nil && rec.Code < 300 {
		if err := json.Unmarshal(rec.Body.Bytes(), into); err != nil {
			a.t.Fatalf("%s %s: decode %q: %v", method, path, rec.Body.String(), err)
		}
	}
	return rec
}

func (a *api) expectError(method, path, body string, status int, code string) {
	a.t.Helper()
	rec := a.call(method, path, body, nil)
	var e ErrorBody
	if rec.Code != status || json.Unmarshal(rec.Body.Bytes(), &e) != nil || e.Error.Type != code || e.Error.Message == "" {
		a.t.Fatalf("%s %s %s: got %d %s, want %d %s", method, path, body, rec.Code, rec.Body.String(), status, code)
	}
}

func TestHandlersWalkTheContract(t *testing.T) {
	a := newAPI(t)
	var created WorkspaceCreated
	body := `{"name":"Math","url":"https://school.example/"}`
	if rec := a.call("POST", "/web/workspaces", body, &created); rec.Code != 201 || created.Tab == nil || created.Tab.State != TabLive || created.Tab.ExpiresAt == nil {
		t.Fatalf("create workspace: %d %+v", rec.Code, created)
	}
	var tab Tab
	if rec := a.call("POST", "/web/workspaces/"+created.Workspace.ID+"/tabs", `{"url":"https://docs.example/","pinned":true,"after":""}`, &tab); rec.Code != 201 || !tab.Pinned || tab.Order != 0 || tab.ExpiresAt != nil {
		t.Fatalf("create tab: %d %+v", rec.Code, tab)
	}
	var detail TabDetail
	if rec := a.call("GET", "/web/tabs/"+tab.ID, "", &detail); rec.Code != 200 || detail.Prompts == nil || len(detail.Prompts) != 0 {
		t.Fatalf("get tab: %d %s", rec.Code, rec.Body.String())
	}
	var tree Tree
	a.call("GET", "/web/tree", "", &tree)
	if len(tree.Workspaces) != 1 || len(tree.Tabs) != 2 || tree.Tabs[0].ID != tab.ID {
		t.Fatalf("tree %+v", tree)
	}

	var other WorkspaceCreated
	a.call("POST", "/web/workspaces", `{"name":"Top"}`, &other)
	var patched TabPatched
	if rec := a.call("PATCH", "/web/tabs/"+tab.ID, `{"workspace_id":"`+other.Workspace.ID+`"}`, &patched); rec.Code != 200 || !patched.Reopened || patched.PreviousID != tab.ID || patched.Tab.ID == tab.ID {
		t.Fatalf("move: %d %+v", rec.Code, patched)
	}
	var ws Workspace
	if rec := a.call("PATCH", "/web/workspaces/"+created.Workspace.ID, `{"name":"Maths"}`, &ws); rec.Code != 200 || ws.Name != "Maths" {
		t.Fatalf("patch workspace: %d %+v", rec.Code, ws)
	}
	var fav TabPatched
	if rec := a.call("PATCH", "/web/tabs/"+patched.Tab.ID, `{"favorite":true,"favorite_after":null}`, &fav); rec.Code != 200 || !fav.Tab.Favorite || !fav.Tab.Pinned {
		t.Fatalf("favorite: %d %s", rec.Code, rec.Body.String())
	}
	a.call("GET", "/web/tree", "", &tree)
	if len(tree.Favorites) != 1 || tree.Favorites[0] != patched.Tab.ID {
		t.Fatalf("favorites %v", tree.Favorites)
	}
	if rec := a.call("DELETE", "/web/tabs/"+patched.Tab.ID, "", nil); rec.Code != 204 {
		t.Fatalf("DELETE tab: %d %s", rec.Code, rec.Body.String())
	}
	var res DeleteResult
	if rec := a.call("DELETE", "/web/workspaces/"+created.Workspace.ID, "", &res); rec.Code != 200 || res.FavoritesRemoved != 0 {
		t.Fatalf("DELETE workspace: %d %s", rec.Code, rec.Body.String())
	}
}

func TestHandlersReportFavoritesThatWentWithADelete(t *testing.T) {
	a := newAPI(t)
	var ws WorkspaceCreated
	a.call("POST", "/web/workspaces", `{"name":"W","url":"https://a.example","icon":"flask","color":"teal"}`, &ws)
	if ws.Workspace.Icon != "flask" || ws.Workspace.Color != "teal" {
		t.Fatalf("%+v", ws.Workspace)
	}
	if rec := a.call("PATCH", "/web/tabs/"+ws.Tab.ID, `{"favorite":true}`, nil); rec.Code != 200 {
		t.Fatalf("favorite: %d %s", rec.Code, rec.Body.String())
	}
	var res DeleteResult
	if rec := a.call("DELETE", "/web/workspaces/"+ws.Workspace.ID, "", &res); rec.Code != 200 || res.FavoritesRemoved != 1 {
		t.Fatalf("delete: %d %s", rec.Code, rec.Body.String())
	}
}

func TestHandlerErrors(t *testing.T) {
	a := newAPI(t)
	var ws WorkspaceCreated
	a.call("POST", "/web/workspaces", `{"name":"W","url":"https://a.example"}`, &ws)
	cases := []struct {
		method, path, body string
		status             int
		code               string
	}{
		{"POST", "/web/workspaces", `{"name":"x","group_id":"g-00000000"}`, 400, CodeInvalidRequest},
		{"POST", "/web/workspaces", `{"name":""}`, 400, CodeInvalidRequest},
		{"POST", "/web/workspaces", `{"name":"` + strings.Repeat("x", 81) + `"}`, 400, CodeInvalidRequest},
		{"POST", "/web/workspaces", `{"name":"x","extra":1}`, 400, CodeInvalidRequest},
		{"POST", "/web/workspaces", ``, 400, CodeInvalidRequest},
		{"POST", "/web/workspaces", `not json`, 400, CodeInvalidRequest},
		{"POST", "/web/workspaces", `{"name":"x","url":"ftp://a"}`, 400, CodeInvalidRequest},
		{"POST", "/web/workspaces", `{}`, 400, CodeInvalidRequest},
		{"PATCH", "/web/workspaces/w-00000000", `{"name":"x"}`, 404, CodeNotFound},
		{"PATCH", "/web/workspaces/" + ws.Workspace.ID, `{"order":3}`, 400, CodeInvalidRequest},
		{"DELETE", "/web/workspaces/w-00000000", ``, 404, CodeNotFound},
		{"POST", "/web/workspaces/w-00000000/tabs", `{"url":"https://a.example"}`, 404, CodeNotFound},
		{"POST", "/web/workspaces/" + ws.Workspace.ID + "/tabs", `{"url":"javascript:alert(1)"}`, 400, CodeInvalidRequest},
		{"POST", "/web/workspaces/" + ws.Workspace.ID + "/tabs", `{"url":"https://a.example","after":"t-00000000"}`, 400, CodeInvalidRequest},
		{"GET", "/web/tabs/t-00000000", ``, 404, CodeNotFound},
		{"PATCH", "/web/tabs/t-00000000", `{"pinned":true}`, 404, CodeNotFound},
		{"PATCH", "/web/tabs/" + ws.Tab.ID, `{}`, 400, CodeInvalidRequest},
		{"PATCH", "/web/tabs/" + ws.Tab.ID, `{"favorite":true,"pinned":false}`, 400, CodeInvalidRequest},
		{"PATCH", "/web/tabs/" + ws.Tab.ID, `{"favorite_after":null}`, 400, CodeInvalidRequest},
		{"POST", "/web/workspaces", `{"name":"x","color":"mauve"}`, 400, CodeInvalidRequest},
		{"POST", "/web/workspaces", `{"name":"x","icon":"Not An Icon"}`, 400, CodeInvalidRequest},
		{"PATCH", "/web/workspaces/" + ws.Workspace.ID, `{"icon":"abc def"}`, 400, CodeInvalidRequest},
		{"DELETE", "/web/tabs/t-00000000", ``, 404, CodeNotFound},
	}
	rev := a.h.store.Tree().Rev
	for _, c := range cases {
		a.expectError(c.method, c.path, c.body, c.status, c.code)
	}
	if a.h.store.Tree().Rev != rev {
		t.Fatal("rejected requests must not change the tree")
	}
}

func TestAboutBlankIsAllowed(t *testing.T) {
	a := newAPI(t)
	var ws WorkspaceCreated
	a.call("POST", "/web/workspaces", `{"name":"W"}`, &ws)
	if ws.Tab != nil {
		t.Fatal("a workspace without a url has no first tab")
	}
	if rec := a.call("POST", "/web/workspaces/"+ws.Workspace.ID+"/tabs", `{"url":"about:blank"}`, nil); rec.Code != 201 {
		t.Fatalf("about:blank: %d", rec.Code)
	}
}

func TestUserAPIRefusesAgentWorkspacesAndTheirTabs(t *testing.T) {
	a := newAPI(t)
	agentWS, err := a.h.store.EnsureAgentWorkspace("finance", "finance")
	if err != nil {
		t.Fatal(err)
	}
	agentTab, err := a.h.CreateTabBy(context.Background(), agentWS, TabCreate{URL: "https://bank.example/"}, "agent:finance")
	if err != nil {
		t.Fatal(err)
	}
	var user WorkspaceCreated
	a.call("POST", "/web/workspaces", `{"name":"Mine","url":"https://a.example"}`, &user)
	rev := a.h.store.Tree().Rev
	for _, c := range []struct{ method, path, body string }{
		{"PATCH", "/web/workspaces/" + agentWS, `{"name":"renamed"}`},
		{"PATCH", "/web/workspaces/" + agentWS, `{"order":0}`},
		{"PATCH", "/web/workspaces/" + agentWS, `{"permissions":{"geolocation":"granted"}}`},
		{"DELETE", "/web/workspaces/" + agentWS, ``},
		{"POST", "/web/workspaces/" + agentWS + "/tabs", `{"url":"https://a.example"}`},
		{"PATCH", "/web/tabs/" + agentTab.ID, `{"favorite":true}`},
		{"PATCH", "/web/tabs/" + agentTab.ID, `{"pinned":true}`},
		{"PATCH", "/web/tabs/" + agentTab.ID, `{"workspace_id":"` + user.Workspace.ID + `"}`},
		{"PATCH", "/web/tabs/" + user.Tab.ID, `{"workspace_id":"` + agentWS + `"}`},
	} {
		a.expectError(c.method, c.path, c.body, 403, CodeSystemOwned)
	}
	if a.h.store.Tree().Rev != rev {
		t.Fatal("refused requests must not change the tree")
	}
	if rec := a.call("DELETE", "/web/tabs/"+agentTab.ID, "", nil); rec.Code != 204 {
		t.Fatalf("closing an agent's tab from the viewer stays allowed: %d", rec.Code)
	}
}

func TestAgentWorkspaceRoutesListAndRemoveIdempotently(t *testing.T) {
	a := newAPI(t)
	ws, err := a.h.store.EnsureAgentWorkspace("finance", "finance")
	if err != nil {
		t.Fatal(err)
	}
	var list AgentWorkspaceList
	if rec := a.call("GET", "/web/agent-workspaces", "", &list); rec.Code != 200 || len(list.AgentWorkspaces) != 1 || list.AgentWorkspaces[0].WorkspaceID != ws || list.AgentWorkspaces[0].Live {
		t.Fatalf("%d %+v", rec.Code, list)
	}
	var out AgentWorkspaceRemoval
	if rec := a.call("DELETE", "/web/agent-workspaces/finance", "", &out); rec.Code != 200 || !out.Removed || out.WorkspaceID != ws {
		t.Fatalf("%d %+v", rec.Code, out)
	}
	if rec := a.call("DELETE", "/web/agent-workspaces/finance", "", &out); rec.Code != 200 || out.Removed {
		t.Fatalf("a second removal is a no-op: %d %+v", rec.Code, out)
	}
	if _, ok := a.h.store.Workspace(ws); ok {
		t.Fatal("the workspace must be gone")
	}
}
