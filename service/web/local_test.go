package web

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const quizURL = "https://school.example/quiz/7"

func (a *api) localTab(ws, body string) Tab {
	a.t.Helper()
	var tab Tab
	if rec := a.call("POST", "/web/workspaces/"+ws+"/tabs", body, &tab); rec.Code != 201 {
		a.t.Fatalf("create local tab: %d %s", rec.Code, rec.Body.String())
	}
	return tab
}

func (a *api) workspace(name string) string {
	a.t.Helper()
	var c WorkspaceCreated
	a.call("POST", "/web/workspaces", `{"name":"`+name+`"}`, &c)
	return c.Workspace.ID
}

func TestLocalTabIsARecordWithNoChromium(t *testing.T) {
	a := newAPI(t)
	ws := a.workspace("Home")
	tab := a.localTab(ws, `{"url":"`+quizURL+`","where":"local","title":"Quiz 7","scroll":{"x":0,"y":320},"history":[{"url":"https://school.example/"},{"url":"`+quizURL+`"}]}`)
	if tab.Where != WhereLocal || tab.State != TabFrozen || tab.Loading || tab.SnapshotVersion != 0 || tab.Title != "Quiz 7" ||
		tab.Scroll == nil || tab.Scroll.Y != 320 || len(tab.History) != 2 || tab.HistoryIndex == nil || *tab.HistoryIndex != 1 ||
		tab.LastOpenedAt == nil || tab.ExpiresAt == nil || !tab.ExpiresAt.Equal(tab.LastOpenedAt.Add(UserTabLifetime)) {
		t.Fatalf("%+v", tab)
	}
	if got := a.h.procs.Running(); len(got) != 0 {
		t.Fatalf("a local tab started chromium: %v", got)
	}
	for ws, n := range a.h.procs.started {
		t.Fatalf("workspace %s started %d times", ws, n)
	}
	var detail TabDetail
	if rec := a.call("GET", "/web/tabs/"+tab.ID, "", &detail); rec.Code != 200 || detail.Where != WhereLocal {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
}

func TestLocalTabsRefuseEveryBoxRoute(t *testing.T) {
	a := newAPI(t)
	tab := a.localTab(a.workspace("Home"), `{"url":"`+quizURL+`","where":"local"}`)
	for _, c := range []struct{ method, path, body string }{
		{"GET", "/stream", ""}, {"POST", "/input", string(fixture(t, "input_request.json"))},
		{"POST", "/navigate", `{"action":"reload"}`}, {"POST", "/freeze", ""}, {"POST", "/wake", ""}, {"POST", "/close", ""},
		{"GET", "/snapshot", ""}, {"GET", "/snapshot?live=1", ""}, {"POST", "/rtc/offer", `{"sdp":"v=0"}`},
		{"POST", "/prompts/p-1", `{"accept":true}`},
	} {
		a.expectError(c.method, "/web/tabs/"+tab.ID+c.path, c.body, 409, CodeTabNotOnBox)
	}
	if got := a.h.procs.Running(); len(got) != 0 || len(a.h.procs.started) != 0 {
		t.Fatalf("chromium started: %v %v", got, a.h.procs.started)
	}
	a.expectError("POST", "/web/tabs/t-00000000/wake", "", 404, CodeNotFound)
}

func TestLocalTabCreateRules(t *testing.T) {
	a := newAPI(t)
	ws := a.workspace("Home")
	a.expectError("POST", "/web/workspaces/"+ws+"/tabs", `{"url":"`+quizURL+`","where":"cloud"}`, 400, CodeInvalidRequest)
	a.expectError("POST", "/web/workspaces/"+ws+"/tabs", `{"url":"`+quizURL+`","title":"x"}`, 400, CodeInvalidRequest)
	a.expectError("POST", "/web/workspaces/"+ws+"/tabs", `{"url":"`+quizURL+`","where":"local","history_index":0}`, 400, CodeInvalidRequest)
	a.expectError("POST", "/web/workspaces/"+ws+"/tabs", `{"url":"`+quizURL+`","where":"local","history":[{"url":"`+quizURL+`"}],"history_index":3}`, 400, CodeInvalidRequest)
	a.expectError("POST", "/web/workspaces/"+ws+"/tabs", `{"url":"ftp://x","where":"local"}`, 400, CodeInvalidRequest)
	a.expectError("POST", "/web/workspaces/"+ws+"/tabs", `{"url":"`+quizURL+`","where":"local","scroll":{"x":-1,"y":0}}`, 400, CodeInvalidRequest)
	var many []string
	for i := 0; i <= MaxLocalHistory; i++ {
		many = append(many, `{"url":"`+quizURL+`"}`)
	}
	a.expectError("POST", "/web/workspaces/"+ws+"/tabs", `{"url":"`+quizURL+`","where":"local","history":[`+strings.Join(many, ",")+`]}`, 400, CodeInvalidRequest)
	// A local first tab of a new workspace is a record too.
	var created WorkspaceCreated
	if rec := a.call("POST", "/web/workspaces", `{"name":"Imp","url":"`+quizURL+`","where":"local"}`, &created); rec.Code != 201 || created.Tab == nil || created.Tab.Where != WhereLocal || created.Tab.State != TabFrozen {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	a.expectError("POST", "/web/workspaces", `{"name":"Bad","where":"x"}`, 400, CodeInvalidRequest)
	if len(a.h.procs.started) != 0 {
		t.Fatalf("chromium started: %v", a.h.procs.started)
	}
}

func TestAgentWorkspacesNeverGetLocalTabs(t *testing.T) {
	a := newAPI(t)
	id, err := a.h.store.EnsureAgentWorkspace("agent-1", "Agent One")
	if err != nil {
		t.Fatal(err)
	}
	a.expectError("POST", "/web/workspaces/"+id+"/tabs", `{"url":"`+quizURL+`","where":"local"}`, 403, CodeSystemOwned)
	if _, err := a.h.store.CreateTabBy(id, TabCreate{URL: quizURL, Where: WhereLocal}, "agent:agent-1"); err == nil {
		t.Fatal("the store created a local tab in an agent workspace")
	}
	local := a.localTab(a.workspace("Home"), `{"url":"`+quizURL+`","where":"local"}`)
	a.expectError("PATCH", "/web/tabs/"+local.ID, `{"workspace_id":"`+id+`"}`, 403, CodeSystemOwned)
	if _, err := a.h.store.PatchTab(local.ID, TabPatch{WorkspaceID: &id}); err == nil {
		t.Fatal("the store moved a local tab into an agent workspace")
	}
	if err := validateTree(Tree{Workspaces: []Workspace{{ID: "w-00000001", Name: "A", Owner: &Owner{Kind: OwnerAgent, AgentID: "x"}}},
		Tabs: []Tab{{ID: "t-00000001", WorkspaceID: "w-00000001", State: TabFrozen, Where: WhereLocal, CreatedBy: "user", LastOpenedAt: &time.Time{}}}}); err == nil {
		t.Fatal("a tree with a local tab in an agent workspace validated")
	}
}

func TestLocalTabPatchReorderAndMove(t *testing.T) {
	a := newAPI(t)
	home, other := a.workspace("Home"), a.workspace("Other")
	t1 := a.localTab(home, `{"url":"https://a.example/","where":"local"}`)
	t2 := a.localTab(home, `{"url":"https://b.example/","where":"local"}`)
	var patched TabPatched
	if rec := a.call("PATCH", "/web/tabs/"+t2.ID, `{"after":""}`, &patched); rec.Code != 200 || patched.Tab.Order != 0 || patched.Reopened {
		t.Fatalf("reorder: %d %+v", rec.Code, patched)
	}
	patched = TabPatched{}
	if rec := a.call("PATCH", "/web/tabs/"+t1.ID, `{"pinned":true}`, &patched); rec.Code != 200 || !patched.Tab.Pinned || patched.Tab.ExpiresAt != nil {
		t.Fatalf("pin: %d %+v", rec.Code, patched)
	}
	// Moving keeps the id and the flags; nothing reopens.
	if rec := a.call("PATCH", "/web/tabs/"+t1.ID, `{"workspace_id":"`+other+`"}`, &patched); rec.Code != 200 || patched.Reopened || patched.PreviousID != "" ||
		patched.Tab.ID != t1.ID || patched.Tab.WorkspaceID != other || !patched.Tab.Pinned || patched.Tab.Where != WhereLocal {
		t.Fatalf("move: %d %+v", rec.Code, patched)
	}
	if rec := a.call("PATCH", "/web/tabs/"+t2.ID, `{"workspace_id":"`+other+`","pinned":true}`, &patched); rec.Code != 200 || patched.Tab.ID != t2.ID || !patched.Tab.Pinned || patched.Tab.Order != 1 {
		t.Fatalf("move pinned: %d %+v", rec.Code, patched)
	}
	var tree Tree
	a.call("GET", "/web/tree", "", &tree)
	if err := validateTree(tree); err != nil {
		t.Fatal(err)
	}
	if len(a.h.procs.started) != 0 {
		t.Fatalf("chromium started: %v", a.h.procs.started)
	}
	if rec := a.call("DELETE", "/web/tabs/"+t1.ID, "", nil); rec.Code != 204 {
		t.Fatalf("delete: %d", rec.Code)
	}
	a.call("GET", "/web/tree", "", &tree)
	if len(tree.Tabs) != 1 {
		t.Fatalf("%+v", tree)
	}
}

func TestLocalReportUpdatesThePointer(t *testing.T) {
	a := newAPI(t)
	tab := a.localTab(a.workspace("Home"), `{"url":"`+quizURL+`","where":"local"}`)
	rev := a.h.store.Tree().Rev
	body := `{"url":"https://school.example/quiz/8","title":"Quiz 8","can_back":true,"scroll":{"x":0,"y":9},"history":[{"url":"` + quizURL + `"},{"url":"https://school.example/quiz/8"}],"device":"mac"}`
	var got Tab
	if rec := a.call("PATCH", "/web/tabs/"+tab.ID+"/local", body, &got); rec.Code != 200 || got.URL != "https://school.example/quiz/8" || got.Title != "Quiz 8" || !got.CanBack ||
		got.Domain != "school.example" || got.Scroll.Y != 9 || *got.HistoryIndex != 1 || got.State != TabFrozen {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	if !got.LastOpenedAt.Equal(*tab.LastOpenedAt) {
		t.Fatal("a report must not restart the expiry clock")
	}
	if rec := a.call("PATCH", "/web/tabs/"+tab.ID+"/local", `{"history_index":0}`, &got); rec.Code != 200 || *got.HistoryIndex != 0 {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	a.expectError("PATCH", "/web/tabs/"+tab.ID+"/local", `{"history_index":5}`, 400, CodeInvalidRequest)
	a.expectError("PATCH", "/web/tabs/"+tab.ID+"/local", `{}`, 400, CodeInvalidRequest)
	a.expectError("PATCH", "/web/tabs/"+tab.ID+"/local", `{"device":"mac"}`, 400, CodeInvalidRequest)
	a.expectError("PATCH", "/web/tabs/"+tab.ID+"/local", `{"url":"javascript:1"}`, 400, CodeInvalidRequest)
	a.expectError("PATCH", "/web/tabs/"+tab.ID+"/local", `{"nope":1}`, 400, CodeInvalidRequest)
	a.expectError("PATCH", "/web/tabs/t-00000000/local", `{"title":"x"}`, 404, CodeNotFound)
	if a.h.store.Tree().Rev != rev {
		t.Fatal("a device report is volatile and must not change rev")
	}
	states := a.h.sink.tabStates()
	if len(states) == 0 || states[len(states)-1].Tab != tab.ID {
		t.Fatalf("no tab_state published: %v", states)
	}
	box := a.h.Manager
	_ = box
	var boxTab Tab
	var c WorkspaceCreated
	a.call("POST", "/web/workspaces", `{"name":"B","url":"https://b.example/"}`, &c)
	boxTab = *c.Tab
	a.expectError("PATCH", "/web/tabs/"+boxTab.ID+"/local", `{"title":"x"}`, 409, CodeTabNotLocal)
	a.expectError("POST", "/web/tabs/"+boxTab.ID+"/opened", "", 409, CodeTabNotLocal)
	a.expectError("PUT", "/web/tabs/"+boxTab.ID+"/favicon", "x", 400, CodeInvalidRequest)
}

func TestLocalExpiryIsMeasuredFromLastOpened(t *testing.T) {
	a := newAPI(t)
	a.h.store.sweepGap = 10000 * time.Hour // these tests jump the clock; the outage rules have their own
	ws := a.workspace("Home")
	plain := a.localTab(ws, `{"url":"https://a.example/","where":"local"}`)
	pinned := a.localTab(ws, `{"url":"https://b.example/","where":"local","pinned":true}`)
	reopened := a.localTab(ws, `{"url":"https://d.example/","where":"local"}`)
	clock := a.h.clock

	clock.advance(30 * time.Hour)
	var got Tab
	if rec := a.call("POST", "/web/tabs/"+reopened.ID+"/opened", "", &got); rec.Code != 200 || !got.LastOpenedAt.Equal(clock.now()) ||
		!got.ExpiresAt.Equal(clock.now().Add(UserTabLifetime)) || !got.LastUsedAt.Equal(clock.now()) {
		t.Fatalf("opened: %d %s", rec.Code, rec.Body.String())
	}
	// A device report is not an open: it leaves the clock alone.
	a.call("PATCH", "/web/tabs/"+plain.ID+"/local", `{"title":"busy"}`, nil)
	clock.advance(6*time.Hour - time.Second)
	if err := a.h.Sweep(context.Background()); err != nil {
		t.Fatal(err)
	}
	if rec := a.call("GET", "/web/tabs/"+plain.ID, "", nil); rec.Code != 200 {
		t.Fatalf("expired before 36 h: %d", rec.Code)
	}
	clock.advance(2 * time.Second)
	if err := a.h.Sweep(context.Background()); err != nil {
		t.Fatal(err)
	}
	a.expectError("GET", "/web/tabs/"+plain.ID, "", 404, CodeNotFound)
	for name, id := range map[string]string{"reopened": reopened.ID, "pinned": pinned.ID} {
		if rec := a.call("GET", "/web/tabs/"+id, "", nil); rec.Code != 200 {
			t.Fatalf("%s tab expired: %d", name, rec.Code)
		}
	}
	clock.advance(31 * time.Hour)
	_ = a.h.Sweep(context.Background())
	a.expectError("GET", "/web/tabs/"+reopened.ID, "", 404, CodeNotFound)
	clock.advance(1000 * time.Hour)
	_ = a.h.Sweep(context.Background())
	if rec := a.call("GET", "/web/tabs/"+pinned.ID, "", nil); rec.Code != 200 {
		t.Fatalf("pinned tab %s expired", pinned.ID)
	}
	// Unpinning starts the 36 hours afresh.
	var patched TabPatched
	if rec := a.call("PATCH", "/web/tabs/"+pinned.ID, `{"pinned":false}`, &patched); rec.Code != 200 || !patched.Tab.LastOpenedAt.Equal(clock.now()) || patched.Tab.ExpiresAt == nil {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	if len(a.h.procs.started) != 0 {
		t.Fatalf("chromium started: %v", a.h.procs.started)
	}
}

func TestLocalFaviconUpload(t *testing.T) {
	a := newAPI(t)
	tab := a.localTab(a.workspace("Home"), `{"url":"`+quizURL+`","where":"local"}`)
	png := append([]byte("\x89PNG\r\n\x1a\n"), make([]byte, 64)...)
	put := func(typ string, body []byte) *httptest.ResponseRecorder {
		req := httptest.NewRequest("PUT", "/web/tabs/"+tab.ID+"/favicon", bytes.NewReader(body))
		if typ != "" {
			req.Header.Set("Content-Type", typ)
		}
		rec := httptest.NewRecorder()
		a.mux.ServeHTTP(rec, req)
		return rec
	}
	rec := put("image/png", png)
	var got Tab
	_ = json.Unmarshal(rec.Body.Bytes(), &got)
	if rec.Code != 200 || got.FaviconURL == "" {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	if served := a.call("GET", got.FaviconURL, "", nil); served.Code != 200 || served.Header().Get("Content-Type") != "image/png" || !bytes.Equal(served.Body.Bytes(), png) {
		t.Fatalf("served %d %s", served.Code, served.Header().Get("Content-Type"))
	}
	if rec := put("", png); rec.Code != 400 {
		t.Fatalf("no content type: %d", rec.Code)
	}
	if rec := put("image/jpeg", png); rec.Code != 400 {
		t.Fatalf("mismatched content type: %d", rec.Code)
	}
	if rec := put("image/png", []byte("not an image")); rec.Code != 400 {
		t.Fatalf("not an image: %d", rec.Code)
	}
	rec = put("image/png", append(png, make([]byte, maxIconBytes)...))
	var e ErrorBody
	_ = json.Unmarshal(rec.Body.Bytes(), &e)
	if rec.Code != 413 || e.Error.Type != CodeFaviconTooLarge {
		t.Fatalf("too large: %d %s", rec.Code, rec.Body.String())
	}
}

func TestMigrationKeepsAnExistingTreeAndLocalTabsSurviveARestart(t *testing.T) {
	dir := t.TempDir()
	old := `{"schema":3,"rev":7,"workspaces":[{"id":"w-00000001","name":"Home","order":0,"created_at":"2026-12-16T12:00:00Z"}],` +
		`"tabs":[{"id":"t-00000001","workspace_id":"w-00000001","order":0,"pinned":false,"where":"box","state":"live","loading":true,"url":"https://a.example/","title":"A","snapshot_version":0,"can_back":false,"can_forward":false,"created_by":"user","created_at":"2026-12-16T12:00:00Z","last_used_at":"2026-12-16T12:00:00Z"}]}`
	if err := os.WriteFile(filepath.Join(dir, "tree.json"), []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	clock := &fakeClock{t: time.Date(2026, 12, 16, 13, 0, 0, 0, time.UTC)}
	h := openHarness(t, dir, clock)
	tree := h.Tree()
	if tree.Rev != 7 || len(tree.Tabs) != 1 || tree.Tabs[0].Where != WhereBox || tree.Tabs[0].State != TabFrozen || tree.Tabs[0].LastOpenedAt != nil {
		t.Fatalf("%+v", tree)
	}
	if _, err := os.Stat(filepath.Join(dir, "tree.schema3.json")); err == nil {
		t.Fatal("an additive change must not rewrite or back up the tree")
	}
	local, err := h.CreateTab("w-00000001", TabCreate{URL: quizURL, Where: WhereLocal, Title: "Q"})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}
	h2 := openHarness(t, dir, clock)
	got, err := h2.Tab(local.ID)
	if err != nil || got.Where != WhereLocal || got.Title != "Q" || got.State != TabFrozen || got.LastOpenedAt == nil {
		t.Fatalf("%+v %v", got, err)
	}
	raw, _ := os.ReadFile(filepath.Join(dir, "tree.json"))
	if !strings.Contains(string(raw), `"schema": 3`) {
		t.Fatal("the schema version must stay 3")
	}
}

func syncReq(a *api, method, ws string, hdr map[string]string, body []byte) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, "/web/workspaces/"+ws+"/sync", bytes.NewReader(body))
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	a.mux.ServeHTTP(rec, req)
	return rec
}

func errType(rec *httptest.ResponseRecorder) string {
	var e ErrorBody
	_ = json.Unmarshal(rec.Body.Bytes(), &e)
	return e.Error.Type
}

func TestSyncBlobRoutes(t *testing.T) {
	a := newAPI(t)
	ws := a.workspace("Home")
	octet := map[string]string{"Content-Type": "application/octet-stream"}
	with := func(kv ...string) map[string]string {
		m := map[string]string{"Content-Type": "application/octet-stream"}
		for i := 0; i < len(kv); i += 2 {
			m[kv[i]] = kv[i+1]
		}
		return m
	}
	if rec := syncReq(a, "GET", ws, nil, nil); rec.Code != 404 || errType(rec) != CodeSyncNotFound {
		t.Fatalf("empty get: %d %s", rec.Code, rec.Body.String())
	}
	if rec := syncReq(a, "DELETE", ws, map[string]string{"If-Match": "1"}, nil); rec.Code != 404 || errType(rec) != CodeSyncNotFound {
		t.Fatalf("empty delete: %d", rec.Code)
	}
	if rec := syncReq(a, "PUT", ws, octet, []byte("v1")); rec.Code != 428 || errType(rec) != CodeSyncPrecondition {
		t.Fatalf("no precondition: %d %s", rec.Code, rec.Body.String())
	}
	if rec := syncReq(a, "PUT", ws, map[string]string{"Content-Type": "application/json", "If-None-Match": "*"}, []byte("v1")); rec.Code != 415 || errType(rec) != CodeSyncContentType {
		t.Fatalf("content type: %d", rec.Code)
	}
	if rec := syncReq(a, "PUT", ws, with("If-None-Match", "*", "If-Match", "1"), []byte("v1")); rec.Code != 400 {
		t.Fatalf("both headers: %d", rec.Code)
	}
	if rec := syncReq(a, "PUT", ws, with("If-Match", "abc"), []byte("v1")); rec.Code != 400 {
		t.Fatalf("bad if-match: %d", rec.Code)
	}
	if rec := syncReq(a, "PUT", ws, with("If-None-Match", "*"), nil); rec.Code != 400 {
		t.Fatalf("empty body: %d", rec.Code)
	}
	if rec := syncReq(a, "PUT", ws, with("If-Match", "5"), []byte("v1")); rec.Code != 412 || errType(rec) != CodeSyncConflict || rec.Header().Get("ETag") != "" {
		t.Fatalf("if-match with no blob: %d %s", rec.Code, rec.Body.String())
	}
	if rec := syncReq(a, "PUT", ws, with("If-None-Match", "*", headerSyncDevice, "bad\x01name"), []byte("v1")); rec.Code != 400 {
		t.Fatalf("device: %d", rec.Code)
	}

	var v1 SyncVersion
	rec := syncReq(a, "PUT", ws, with("If-None-Match", "*", headerSyncDevice, "ankur-mac"), []byte("cipher-1"))
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &v1) != nil || v1.Version <= 0 || v1.Device != "ankur-mac" || rec.Header().Get("ETag") != syncETag(v1.Version) {
		t.Fatalf("first put: %d %s", rec.Code, rec.Body.String())
	}
	rec = syncReq(a, "GET", ws, nil, nil)
	if rec.Code != 200 || rec.Body.String() != "cipher-1" || rec.Header().Get("Content-Type") != "application/octet-stream" || rec.Header().Get("ETag") != syncETag(v1.Version) ||
		rec.Header().Get(headerSyncDevice) != "ankur-mac" || rec.Header().Get(headerSyncUpdatedAt) == "" {
		t.Fatalf("get: %d %q %v", rec.Code, rec.Body.String(), rec.Header())
	}
	if rec := syncReq(a, "GET", ws, map[string]string{"If-None-Match": syncETag(v1.Version)}, nil); rec.Code != 304 {
		t.Fatalf("conditional get: %d", rec.Code)
	}
	if rec := syncReq(a, "PUT", ws, with("If-None-Match", "*"), []byte("x")); rec.Code != 412 || rec.Header().Get("ETag") != syncETag(v1.Version) {
		t.Fatalf("second first-write: %d %v", rec.Code, rec.Header())
	}
	a.h.clock.advance(time.Second)
	var v2 SyncVersion
	rec = syncReq(a, "PUT", ws, with("If-Match", syncETag(v1.Version)), []byte("cipher-2"))
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &v2) != nil || v2.Version <= v1.Version {
		t.Fatalf("second put: %d %s", rec.Code, rec.Body.String())
	}
	if rec := syncReq(a, "PUT", ws, with("If-Match", syncETag(v1.Version)), []byte("stale")); rec.Code != 412 || errType(rec) != CodeSyncConflict ||
		rec.Header().Get("ETag") != syncETag(v2.Version) || !strings.Contains(rec.Body.String(), "version") {
		t.Fatalf("stale put: %d %v %s", rec.Code, rec.Header(), rec.Body.String())
	}
	if got := syncReq(a, "GET", ws, nil, nil).Body.String(); got != "cipher-2" {
		t.Fatalf("a refused write changed the blob: %q", got)
	}
	// Unquoted If-Match is accepted too.
	if rec := syncReq(a, "PUT", ws, with("If-Match", strings.Trim(syncETag(v2.Version), `"`)), []byte("cipher-3")); rec.Code != 200 {
		t.Fatalf("unquoted if-match: %d", rec.Code)
	}

	events := 0
	for _, e := range a.h.sink.events {
		if ev, ok := e.(WorkspaceSyncChangedEvent); ok && ev.ID == ws && ev.Type == EventWorkspaceSyncChanged && ev.Version > 0 {
			events++
		}
	}
	if events != 3 {
		t.Fatalf("workspace_sync_changed events: %d, want 3 (refused writes publish none)", events)
	}

	path := filepath.Join(a.h.dir, "sync", ws+".blob")
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("blob file: %v %v", info, err)
	}
	left, _ := filepath.Glob(filepath.Join(a.h.dir, "sync", "*.tmp"))
	if len(left) != 0 {
		t.Fatalf("temporary files left: %v", left)
	}

	if rec := syncReq(a, "DELETE", ws, nil, nil); rec.Code != 428 || errType(rec) != CodeSyncPrecondition {
		t.Fatalf("unconditional delete: %d %s", rec.Code, rec.Body.String())
	}
	if rec := syncReq(a, "DELETE", ws, map[string]string{"If-None-Match": "*"}, nil); rec.Code != 428 {
		t.Fatalf("delete with If-None-Match: %d", rec.Code)
	}
	if rec := syncReq(a, "DELETE", ws, map[string]string{"If-Match": syncETag(v1.Version)}, nil); rec.Code != 412 || errType(rec) != CodeSyncConflict || rec.Header().Get("ETag") == "" {
		t.Fatalf("stale delete: %d %v", rec.Code, rec.Header())
	}
	if rec := syncReq(a, "GET", ws, nil, nil); rec.Code != 200 {
		t.Fatalf("a refused delete removed the blob: %d", rec.Code)
	}
	cur := syncReq(a, "GET", ws, nil, nil).Header().Get("ETag")
	if rec := syncReq(a, "DELETE", ws, map[string]string{"If-Match": cur}, nil); rec.Code != 204 {
		t.Fatalf("delete: %d", rec.Code)
	}
	last := a.h.sink.events[len(a.h.sink.events)-1]
	if ev, ok := last.(WorkspaceSyncChangedEvent); !ok || ev.Version != 0 {
		t.Fatalf("delete event: %#v", last)
	}
	if rec := syncReq(a, "GET", ws, nil, nil); rec.Code != 404 {
		t.Fatalf("get after delete: %d", rec.Code)
	}
	// After a delete the next first write has a higher version than any before it.
	a.h.clock.advance(-48 * time.Hour) // a clock gone backwards must not repeat a version
	var v4 SyncVersion
	rec = syncReq(a, "PUT", ws, with("If-None-Match", "*"), []byte("again"))
	_ = json.Unmarshal(rec.Body.Bytes(), &v4)
	if rec.Code != 200 || v4.Version <= v2.Version {
		t.Fatalf("version after delete: %d %+v", rec.Code, v4)
	}
}

func TestSyncSizeCap(t *testing.T) {
	a := newAPI(t)
	ws := a.workspace("Home")
	hdr := map[string]string{"Content-Type": "application/octet-stream", "If-None-Match": "*"}
	big := make([]byte, MaxSyncBytes+1)
	if rec := syncReq(a, "PUT", ws, hdr, big); rec.Code != 413 || errType(rec) != CodeSyncTooLarge {
		t.Fatalf("over the cap: %d %s", rec.Code, rec.Body.String())
	}
	// A body whose length is not declared is cut at the cap too.
	req := httptest.NewRequest("PUT", "/web/workspaces/"+ws+"/sync", strings.NewReader(string(big)))
	req.ContentLength = -1
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	a.mux.ServeHTTP(rec, req)
	if rec.Code != 413 || errType(rec) != CodeSyncTooLarge {
		t.Fatalf("undeclared length: %d", rec.Code)
	}
	if rec := syncReq(a, "GET", ws, nil, nil); rec.Code != 404 {
		t.Fatalf("a refused blob was stored: %d", rec.Code)
	}
	if rec := syncReq(a, "PUT", ws, hdr, big[:MaxSyncBytes]); rec.Code != 200 {
		t.Fatalf("exactly the cap: %d %s", rec.Code, rec.Body.String())
	}
}

func TestSyncRefusesAgentAndMissingWorkspaces(t *testing.T) {
	a := newAPI(t)
	id, _ := a.h.store.EnsureAgentWorkspace("agent-1", "Agent One")
	hdr := map[string]string{"Content-Type": "application/octet-stream", "If-None-Match": "*"}
	for _, method := range []string{"GET", "PUT", "DELETE"} {
		if rec := syncReq(a, method, id, hdr, []byte("x")); rec.Code != 403 || errType(rec) != CodeSystemOwned {
			t.Fatalf("%s agent workspace: %d %s", method, rec.Code, rec.Body.String())
		}
		if rec := syncReq(a, method, "w-99999999", hdr, []byte("x")); rec.Code != 404 || errType(rec) != CodeNotFound {
			t.Fatalf("%s missing workspace: %d %s", method, rec.Code, rec.Body.String())
		}
	}
}

func TestWorkspaceDeletionRemovesPointersAndSyncBlob(t *testing.T) {
	a := newAPI(t)
	ws := a.workspace("Home")
	keep := a.workspace("Keep")
	a.localTab(ws, `{"url":"https://a.example/","where":"local"}`)
	a.localTab(ws, `{"url":"https://b.example/","where":"local"}`)
	other := a.localTab(keep, `{"url":"https://c.example/","where":"local"}`)
	hdr := map[string]string{"Content-Type": "application/octet-stream", "If-None-Match": "*"}
	if err := os.MkdirAll(filepath.Join(a.h.dir, "sync"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(a.h.dir, "sync", "sync-crash.tmp"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	syncReq(a, "PUT", ws, hdr, []byte("a"))
	syncReq(a, "PUT", keep, hdr, []byte("b"))
	if rec := a.call("DELETE", "/web/workspaces/"+ws, "", nil); rec.Code != 200 {
		t.Fatalf("delete: %d %s", rec.Code, rec.Body.String())
	}
	var tree Tree
	a.call("GET", "/web/tree", "", &tree)
	if len(tree.Tabs) != 1 || tree.Tabs[0].ID != other.ID {
		t.Fatalf("%+v", tree)
	}
	if _, err := os.Stat(filepath.Join(a.h.dir, "sync", ws+".blob")); !os.IsNotExist(err) {
		t.Fatalf("the blob outlived its workspace: %v", err)
	}
	if rec := syncReq(a, "GET", keep, nil, nil); rec.Code != 200 {
		t.Fatalf("another workspace's blob went: %d", rec.Code)
	}
	// A blob left by a crash is removed with the other orphans.
	if err := os.WriteFile(filepath.Join(a.h.dir, "sync", "w-deadbeef.blob"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := a.h.store.RemoveOrphanProfiles(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(a.h.dir, "sync", "w-deadbeef.blob")); !os.IsNotExist(err) {
		t.Fatal("orphan blob kept")
	}
	if _, err := os.Stat(filepath.Join(a.h.dir, "sync", "sync-crash.tmp")); !os.IsNotExist(err) {
		t.Fatal("crash leftover kept")
	}
	if _, err := os.Stat(filepath.Join(a.h.dir, "sync", ws+".blob.ver")); !os.IsNotExist(err) {
		t.Fatal("the version mark outlived its workspace")
	}
	if _, err := os.Stat(filepath.Join(a.h.dir, "sync", keep+".blob")); err != nil {
		t.Fatal("a live workspace's blob was removed as an orphan")
	}
	_ = http.StatusOK
}

func TestTreeIsBackedUpOnceBeforeTheFirstLocalTab(t *testing.T) {
	dir := t.TempDir()
	h := openHarness(t, dir, &fakeClock{t: time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)})
	ws := h.workspace(t, "Home")
	h.tab(t, ws.ID, "https://a.example/")
	backup := filepath.Join(dir, localBackupName)
	if _, err := os.Stat(backup); err == nil {
		t.Fatal("backed up without a local tab")
	}
	before, _ := os.ReadFile(filepath.Join(dir, "tree.json"))
	if _, err := h.CreateTab(ws.ID, TabCreate{URL: quizURL, Where: WhereLocal}); err != nil {
		t.Fatal(err)
	}
	kept, err := os.ReadFile(backup)
	if err != nil || !bytes.Equal(kept, before) {
		t.Fatalf("backup is not the tree as it was before: %v", err)
	}
	if err := decodeStrict(kept, &treeFile{}); err != nil || bytes.Contains(kept, []byte(`"local"`)) {
		t.Fatalf("the backup holds local tabs: %v", err)
	}
	if _, err := h.CreateTab(ws.ID, TabCreate{URL: quizURL, Where: WhereLocal}); err != nil {
		t.Fatal(err)
	}
	if again, _ := os.ReadFile(backup); !bytes.Equal(again, before) {
		t.Fatal("the backup was overwritten")
	}
}

func TestLocalPointersSurviveAnOutageAndABadClock(t *testing.T) {
	dir := t.TempDir()
	clock := &fakeClock{t: time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)}
	h := openHarness(t, dir, clock)
	ws := h.workspace(t, "Home")
	local, _ := h.CreateTab(ws.ID, TabCreate{URL: quizURL, Where: WhereLocal})
	box := h.tab(t, ws.ID, "https://box.example/")
	if _, err := h.Sweep(); err != nil {
		t.Fatal(err)
	}
	// The box runs 10 hours, then is off for 100.
	for i := 0; i < 10; i++ {
		clock.advance(time.Hour - time.Minute)
		h.Sweep()
		clock.advance(time.Minute)
		h.Sweep()
	}
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}
	clock.advance(100 * time.Hour)
	h2 := openHarness(t, dir, clock)
	gone, err := h2.Sweep()
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range gone {
		if id == local.ID {
			t.Fatal("an outage expired a local pointer")
		}
	}
	if len(gone) != 1 || gone[0] != box.ID {
		t.Fatalf("gone %v: a box tab keeps its old rule", gone)
	}
	got, _ := h2.Tab(local.ID)
	if got.ExpiresAt.Sub(clock.now()) < 25*time.Hour {
		t.Fatalf("the pointer's clock was not credited for the downtime: expires %v now %v", got.ExpiresAt, clock.now())
	}
	// 26 more hours of running (minute by minute) is not yet 36 of box time; after 36 it goes.
	run := func(d time.Duration) []string {
		var all []string
		for end := clock.now().Add(d); clock.now().Before(end); {
			clock.advance(time.Minute)
			g, _ := h2.Sweep()
			all = append(all, g...)
		}
		return all
	}
	if g := run(20 * time.Hour); len(g) != 0 {
		t.Fatalf("expired early: %v", g)
	}
	if g := run(20 * time.Hour); len(g) != 1 || g[0] != local.ID {
		t.Fatalf("not expired after running past 36 h: %v", g)
	}
	// A clock that reads before the last sweep removes nothing until it catches up.
	other, _ := h2.CreateTab(ws.ID, TabCreate{URL: quizURL, Where: WhereLocal})
	h2.Sweep()
	clock.advance(-30 * 24 * time.Hour)
	h2.Sweep()
	clock.advance(30*24*time.Hour - time.Hour)
	if g, _ := h2.Sweep(); len(g) != 0 {
		t.Fatalf("swept with the clock behind: %v", g)
	}
	if _, err := h2.Tab(other.ID); err != nil {
		t.Fatal(err)
	}
}

func TestTabStateEventSendsHistoryLengthNotTheList(t *testing.T) {
	a := newAPI(t)
	tab := a.localTab(a.workspace("Home"), `{"url":"`+quizURL+`","where":"local","history":[{"url":"`+quizURL+`"},{"url":"https://school.example/"}]}`)
	a.call("PATCH", "/web/tabs/"+tab.ID+"/local", `{"scroll":{"x":0,"y":1}}`, nil)
	states := a.h.sink.tabStates()
	if len(states) == 0 || states[len(states)-1].HistoryLen != 2 || states[len(states)-1].HistoryIndex == nil {
		t.Fatalf("%+v", states)
	}
}

func TestCreateTabWithAClientIDIsIdempotent(t *testing.T) {
	a := newAPI(t)
	ws := a.workspace("Home")
	other := a.workspace("Work")
	body := `{"id":"t-0a1b2c3d","url":"` + quizURL + `","where":"local"}`
	var first, again Tab
	if rec := a.call("POST", "/web/workspaces/"+ws+"/tabs", body, &first); rec.Code != 201 || first.ID != "t-0a1b2c3d" {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	if rec := a.call("POST", "/web/workspaces/"+ws+"/tabs", body, &again); rec.Code != 200 || again.ID != first.ID {
		t.Fatalf("a repeated create: %d %s", rec.Code, rec.Body.String())
	}
	var tree Tree
	a.call("GET", "/web/tree", "", &tree)
	count := 0
	for _, tab := range tree.Tabs {
		if tab.ID == "t-0a1b2c3d" {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("%d tabs with the id", count)
	}
	a.expectError("POST", "/web/workspaces/"+other+"/tabs", body, 409, CodeTabIDConflict)
	for _, bad := range []string{"t-1", "x-0a1b2c3d", "t-0A1B2C3D", "t-0a1b2c3d4"} {
		a.expectError("POST", "/web/workspaces/"+ws+"/tabs", `{"id":"`+bad+`","url":"`+quizURL+`","where":"local"}`, 400, CodeInvalidRequest)
	}
	var minted Tab
	if rec := a.call("POST", "/web/workspaces/"+ws+"/tabs", `{"url":"`+quizURL+`","where":"local"}`, &minted); rec.Code != 201 || minted.ID == "" || minted.ID == first.ID {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
}
