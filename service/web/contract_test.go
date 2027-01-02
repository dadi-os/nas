package web

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func strictDecode(t *testing.T, raw []byte, into any) {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(into); err != nil {
		t.Fatalf("decode %T: %v", into, err)
	}
}

func assertRoundTrip(t *testing.T, name string, into any) {
	t.Helper()
	raw := fixture(t, name)
	strictDecode(t, raw, into)
	again, err := json.Marshal(into)
	if err != nil {
		t.Fatal(err)
	}
	var want, got any
	if err := json.Unmarshal(raw, &want); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(again, &got); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(want, got) {
		t.Errorf("%s does not round-trip through %T:\nfixture %s\nencoded %s", name, into, raw, again)
	}
}

func TestFixturesRoundTrip(t *testing.T) {
	cases := []struct {
		file string
		into any
	}{
		{"tree.json", &Tree{}},
		{"tree_schema3.json", &TreeSchema3{}},
		{"tab_detail.json", &TabDetail{}},
		{"tab_patched_moved.json", &TabPatched{}},
		{"workspace_created.json", &WorkspaceCreated{}},
		{"event_web_changed.json", &WebChangedEvent{}},
		{"event_tab_upsert.json", &TabUpsertEvent{}},
		{"event_folder_upsert.json", &FolderUpsertEvent{}},
		{"event_workspace_upsert.json", &WorkspaceUpsertEvent{}},
		{"event_tab_remove.json", &RemoveEvent{}},
		{"event_web_deleted.json", &WebDeletedEvent{}},
		{"workspace_deleted.json", &struct{}{}},
		{"agent_workspaces.json", &AgentWorkspaceList{}},
		{"agent_workspace_removed.json", &AgentWorkspaceRemoval{}},
		{"workspace_create_identity.json", &WorkspaceCreate{}},
		{"event_tab_state.json", &TabStateEvent{}},
		{"event_tab_prompt_closed.json", &TabPromptClosedEvent{}},
		{"event_tab_download.json", &TabDownloadEvent{}},
		{"event_tab_download_done.json", &TabDownloadEvent{}},
		{"rtc_offer_request.json", &RTCOfferRequest{}},
		{"rtc_offer_response.json", &RTCOfferResponse{}},
		{"rtc_offer_response_datachannel.json", &RTCOfferResponse{}},
		{"rtc_session_stats.json", &RTCSessionStats{}},
		{"datachannel_move.json", &PointerMessage{}},
		{"tab_navigate_url.json", &TabNavigate{}},
		{"tab_navigate_action.json", &TabNavigate{}},
		{"prompt_answer.json", &PromptAnswer{}},
		{"prompt_answer_auth.json", &PromptAnswer{}},
		{"prompt_answer_auth_cancel.json", &PromptAnswer{}},
		{"prompt_answer_file_chooser.json", &PromptAnswer{}},
		{"prompt_answer_file_chooser_cancel.json", &PromptAnswer{}},
		{"input_request.json", &InputRequest{}},
		{"input_ack.json", &InputAck{}},
		{"event_tab_meta.json", &TabMetaEvent{}},
		{"tab_local.json", &TabDetail{}},
		{"tab_create_local.json", &TabCreate{}},
		{"tab_local_patch.json", &LocalPatch{}},
		{"tab_patch_pinned_url.json", &TabPatch{}},
		{"tab_patch_pin_with_url.json", &TabPatch{}},
		{"workspace_create_local.json", &WorkspaceCreate{}},
		{"sync_version.json", &SyncVersion{}},
		{"event_workspace_sync_changed.json", &WorkspaceSyncChangedEvent{}},
		{"folder_create.json", &FolderCreate{}},
		{"folder_patch.json", &FolderPatch{}},
		{"tab_create_file.json", &TabCreate{}},
		{"tab_create_new.json", &TabCreate{}},
		{"tab_become_web.json", &TabBecome{}},
		{"tab_become_file.json", &TabBecome{}},
		{"tab_become_terminal.json", &TabBecome{}},
		{"tab_become_end_running.json", &TabBecome{}},
		{"tab_patch_folder.json", &TabPatch{}},
		{"tab_create_terminal.json", &TabCreate{}},
		{"tab_patch_view_state.json", &TabPatch{}},
		{"tab_patch_pinned_path.json", &TabPatch{}},
		{"tab_patch_pinned_cwd.json", &TabPatch{}},
		{"tab_patch_pinned_view.json", &TabPatch{}},
		{"tab_patch_live.json", &TabPatch{}},
		{"tab_patch_home.json", &TabPatch{}},
		{"tab_patch_cwd.json", &TabPatch{}},
		{"event_tab_state_file.json", &TabStateEvent{}},
		{"event_tab_state_terminal.json", &TabStateEvent{}},
		{"event_tab_state_terminal_helper.json", &TabStateEvent{}},
		{"pty_resize.json", &ptyMessage{}},
		{"pty_closed.json", &ptyNotice{}},
	}
	for _, c := range cases {
		t.Run(c.file, func(t *testing.T) { assertRoundTrip(t, c.file, c.into) })
	}
}

func TestPromptFixturesDecodeByKind(t *testing.T) {
	payloads := map[string]func() any{
		"event_tab_prompt_dialog.json":       func() any { return &DialogPayload{} },
		"event_tab_prompt_beforeunload.json": func() any { return &BeforeUnloadPayload{} },
		"event_tab_prompt_auth.json":         func() any { return &AuthPayload{} },
		"event_tab_prompt_file_chooser.json": func() any { return &FileChooserPayload{} },
		"event_tab_prompt_passkey.json":      func() any { return &PasskeyPayload{} },
	}
	kinds := map[string]string{
		"event_tab_prompt_dialog.json":       PromptDialog,
		"event_tab_prompt_beforeunload.json": PromptBeforeUnload,
		"event_tab_prompt_auth.json":         PromptAuth,
		"event_tab_prompt_file_chooser.json": PromptFileChooser,
		"event_tab_prompt_passkey.json":      PromptPasskey,
	}
	for file, payload := range payloads {
		t.Run(file, func(t *testing.T) {
			var ev TabPromptEvent
			assertRoundTrip(t, file, &ev)
			if ev.Prompt.Kind != kinds[file] {
				t.Fatalf("kind %q, want %q", ev.Prompt.Kind, kinds[file])
			}
			p := payload()
			strictDecode(t, ev.Prompt.Payload, p)
			again, _ := json.Marshal(p)
			var want, got any
			_ = json.Unmarshal(ev.Prompt.Payload, &want)
			_ = json.Unmarshal(again, &got)
			if !reflect.DeepEqual(want, got) {
				t.Errorf("payload %s does not round-trip: %s", ev.Prompt.Payload, again)
			}
		})
	}
}

func TestTreeFixtureCoversEveryTabState(t *testing.T) {
	var tree Tree
	strictDecode(t, fixture(t, "tree.json"), &tree)
	seen := map[TabState]bool{}
	var loading, driving, pinned, expiring bool
	for _, tab := range tree.Tabs {
		seen[tab.State] = true
		loading = loading || tab.Loading
		pinned = pinned || tab.Pinned
		expiring = expiring || tab.ExpiresAt != nil
		driving = driving || tab.Driving != nil
	}
	for _, s := range []TabState{TabLive, TabFrozen, TabWaking, TabCrashed} {
		if !seen[s] {
			t.Errorf("tree fixture has no %s tab", s)
		}
	}
	if !loading || !driving || !pinned || !expiring {
		t.Errorf("fixture misses a case: loading=%v driving=%v pinned=%v expiring=%v", loading, driving, pinned, expiring)
	}
}

func TestDataChannelFixturesDecode(t *testing.T) {
	var input []json.RawMessage
	strictDecode(t, fixture(t, "datachannel_input.json"), &input)
	for _, raw := range input {
		var head struct {
			T string `json:"t"`
		}
		_ = json.Unmarshal(raw, &head)
		switch head.T {
		case InputDown, InputUp, InputWheel, InputMove:
			var m PointerMessage
			strictDecode(t, raw, &m)
		case InputKeyDown, InputKeyUp:
			var m KeyMessage
			strictDecode(t, raw, &m)
		case InputText:
			var m TextMessage
			strictDecode(t, raw, &m)
		case InputComposition:
			var m CompositionMessage
			strictDecode(t, raw, &m)
		case InputKeyframe:
			var m KeyframeMessage
			strictDecode(t, raw, &m)
		default:
			t.Errorf("unknown input type %q", head.T)
		}
	}
	var meta []json.RawMessage
	strictDecode(t, fixture(t, "datachannel_meta.json"), &meta)
	for _, raw := range meta {
		var head struct {
			T string `json:"t"`
		}
		_ = json.Unmarshal(raw, &head)
		switch head.T {
		case MetaFrame:
			var m FrameMeta
			strictDecode(t, raw, &m)
		case MetaCursor:
			var m CursorMeta
			strictDecode(t, raw, &m)
		case MetaReady:
			var m ReadyMeta
			strictDecode(t, raw, &m)
		case MetaError:
			var m ErrorMeta
			strictDecode(t, raw, &m)
		case MetaClosed:
			var m ClosedMeta
			strictDecode(t, raw, &m)
		default:
			t.Errorf("unknown meta type %q", head.T)
		}
	}
}

func TestErrorFixtures(t *testing.T) {
	var all map[string]struct {
		Status int       `json:"status"`
		Body   ErrorBody `json:"body"`
	}
	strictDecode(t, fixture(t, "errors.json"), &all)
	for _, code := range []string{CodeInvalidRequest, CodeNotFound, CodeConflict, CodeBusy, CodeInternal,
		CodeFrozen, CodePromptClosed, CodeProfileUnavailable, CodeEncoderUnavailable, CodeRTCFailed, CodeStreamLimit, CodeFaviconNotFound, CodeSystemOwned,
		CodeTabNotOnBox, CodeTabNotLocal, CodeTabIDConflict, CodeTabNotWeb, CodeFolderIDConflict, CodeFolderNotEmpty, CodeTabNotTerminal, CodeTerminalGone, CodeSyncNotFound, CodeSyncConflict, CodeSyncPrecondition, CodeSyncTooLarge, CodeSyncContentType, CodeFaviconTooLarge} {
		e, ok := all[code]
		if !ok {
			t.Errorf("no error fixture for %s", code)
			continue
		}
		if e.Body.Error.Type != code || e.Body.Error.Message == "" {
			t.Errorf("fixture %s: body %+v", code, e.Body)
		}
	}
}

func TestWorkspacePatchPermissionsFixtureDecodes(t *testing.T) {
	var p WorkspacePatch
	strictDecode(t, fixture(t, "workspace_patch_permissions.json"), &p)
	if p.Permissions == nil || (*p.Permissions)["geolocation"] != PermissionGranted {
		t.Fatalf("%+v", p)
	}
}

func TestWorkspacePatchIdentityFixtureDecodes(t *testing.T) {
	var p WorkspacePatch
	strictDecode(t, fixture(t, "workspace_patch_identity.json"), &p)
	if p.Icon == nil || *p.Icon != "flask" || p.Color == nil || *p.Color != "teal" {
		t.Fatalf("%+v", p)
	}
}

func TestTreeFixtureTabsAndIdentity(t *testing.T) {
	var tree Tree
	strictDecode(t, fixture(t, "tree.json"), &tree)
	for _, tab := range tree.Tabs {
		if tab.Where != WhereBox {
			t.Errorf("tab %s where=%q", tab.ID, tab.Where)
		}
	}
	if err := validateTree(tree); err != nil {
		t.Fatal(err)
	}
}

func TestTreeFixtureHasUserAndAgentWorkspaces(t *testing.T) {
	var tree Tree
	strictDecode(t, fixture(t, "tree.json"), &tree)
	var users, live, idle int
	for _, w := range tree.Workspaces {
		switch {
		case w.Owner == nil && w.Live == nil:
			users++
		case w.Owner != nil && w.Owner.Kind == OwnerAgent && w.Live != nil && *w.Live:
			live++
		case w.Owner != nil && w.Live != nil:
			idle++
		default:
			t.Errorf("workspace %s: owner %v live %v", w.ID, w.Owner, w.Live)
		}
	}
	if users == 0 || live == 0 || idle == 0 {
		t.Errorf("fixture needs user, live agent and idle agent workspaces: %d %d %d", users, live, idle)
	}
}
