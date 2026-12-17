package browser

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dadi-os/nas/service/web"
)

func TestAgentWorkspaceIsMadeOnFirstUseOwnedByItsAgentAndKeptByIdentity(t *testing.T) {
	h := newTree(t, "unused")
	agents := NewAgents(h.m)
	a, err := agents.Workspace("agent-a")
	if err != nil {
		t.Fatal(err)
	}
	if again, err := agents.Workspace("agent-a"); err != nil || again != a {
		t.Fatalf("a second look-up made %q, want %q: %v", again, a, err)
	}
	b, err := agents.Workspace("agent-b")
	if err != nil || b == a {
		t.Fatalf("another agent got %q: %v", b, err)
	}
	for id, agent := range map[string]string{a: "agent-a", b: "agent-b"} {
		ws, ok := h.store.Workspace(id)
		if !ok || ws.Owner == nil || ws.Owner.Kind != web.OwnerAgent || ws.Owner.AgentID != agent || ws.Name != agent {
			t.Fatalf("workspace %s is not agent-owned: %+v", id, ws)
		}
	}
	if len(h.store.Tree().Workspaces) != 2 {
		t.Fatalf("one workspace per agent and nothing else: %+v", h.store.Tree().Workspaces)
	}
	if got, ok := NewAgents(h.m).existing("agent-a"); !ok || got != a {
		t.Fatalf("the owner is the identity, so a new registry finds it: %q %v", got, ok)
	}
	if _, ok := agents.existing("agent-z"); ok {
		t.Fatal("looking up an agent without a workspace makes none")
	}

	if _, err := h.store.DeleteWorkspace(a); err != nil {
		t.Fatal(err)
	}
	made, err := agents.Workspace("agent-a")
	if err != nil || made == a {
		t.Fatalf("a deleted workspace is made again: %q %v", made, err)
	}
}

func TestLegacyAgentRecordGivesWorkspacesTheirOwnerKeepsTheFileAndTouchesNoProfile(t *testing.T) {
	h := newTree(t, "unused")
	user, err := h.store.CreateWorkspace(web.WorkspaceCreate{Name: "agent-a"})
	if err != nil {
		t.Fatal(err)
	}
	other, err := h.store.CreateWorkspace(web.WorkspaceCreate{Name: "agent-b"})
	if err != nil {
		t.Fatal(err)
	}
	dir, _ := h.profiles.Dir(user.Workspace.ID)
	writeFile(t, filepath.Join(dir, "Default", "Cookies"), "sign-in")
	record := filepath.Join(h.dir, "agents.json")
	writeFile(t, record, `{"group":"g-00000001","workspaces":{"agent-a":"`+user.Workspace.ID+`","agent-b":"`+other.Workspace.ID+`","agent-gone":"w-deadbeef"}}`)
	agents := NewAgents(h.m)
	if err := AdoptLegacyOwners(h.store, record); err != nil {
		t.Fatal(err)
	}
	for ws, agent := range map[string]string{user.Workspace.ID: "agent-a", other.Workspace.ID: "agent-b"} {
		if got, ok := agents.existing(agent); !ok || got != ws {
			t.Fatalf("%s did not take its owner: %q %v", agent, got, ok)
		}
	}
	if _, err := os.Stat(record); err != nil {
		t.Fatalf("the record stays until the BRIDGE is removed, so the previous image can still map agents: %v", err)
	}
	if raw, err := os.ReadFile(filepath.Join(dir, "Default", "Cookies")); err != nil || string(raw) != "sign-in" {
		t.Fatalf("the profile is untouched: %q %v", raw, err)
	}
	rev := h.store.Tree().Rev
	if err := AdoptLegacyOwners(h.store, record); err != nil || h.store.Tree().Rev != rev {
		t.Fatalf("a second run does nothing: %v", err)
	}
}

func writeFile(t *testing.T, path, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestAnAgentIdLongerThanAWorkspaceNameStillGetsItsWorkspace(t *testing.T) {
	h := newTree(t, "unused")
	agents := NewAgents(h.m)
	long := "application-bot-" + strings.Repeat("a-long-company-and-role-", 4) + "2027"
	if len([]rune(long)) <= 80 {
		t.Fatalf("test id is only %d characters", len([]rune(long)))
	}
	id, err := agents.Workspace(long)
	if err != nil {
		t.Fatalf("a long agent id has no workspace: %v", err)
	}
	ws, ok := h.store.Workspace(id)
	if !ok || len([]rune(ws.Name)) > 80 || !strings.HasPrefix(long, ws.Name) {
		t.Fatalf("workspace label %q does not cut the agent id", ws.Name)
	}
	if again, err := agents.Workspace(long); err != nil || again != id {
		t.Fatalf("a second look-up made %q, want %q: %v", again, id, err)
	}
}

func TestLegacyFoldersBecomeWorkspaceProfilesOnceAndOthersStayUntouched(t *testing.T) {
	h := newTree(t, "unused")
	old := filepath.Join(h.dir, "browsers")
	for _, f := range []string{"1", "2", "3"} {
		writeFile(t, filepath.Join(old, "agent-a", f, "Default", "Cookies"), "cookies of "+f)
	}
	writeFile(t, filepath.Join(old, "agent-a", legacySitesFile), `{"1":{"linkedin.com":"2026-12-01T10:00:00Z"},"2":{"d2l.msu.edu":"2026-12-10T10:00:00Z","chase.com":"2026-12-09T10:00:00Z"},"3":{"x.com":"2026-11-01T10:00:00Z"}}`)
	for _, f := range []string{"1", "2"} {
		writeFile(t, filepath.Join(old, "agent-b", f, "Default", "Cookies"), "b cookies of "+f)
	}
	writeFile(t, filepath.Join(old, "agent-c", "notes.txt"), "no folders")
	agents := NewAgents(h.m)
	if err := MigrateLegacyProfiles(agents, h.profiles, old, h.dir); err != nil {
		t.Fatal(err)
	}

	wsOf := func(agent string) string {
		t.Helper()
		id, err := agents.Workspace(agent)
		if err != nil {
			t.Fatal(err)
		}
		ws, _ := h.store.Workspace(id)
		if ws.Owner == nil || ws.Owner.AgentID != agent || ws.Name != agent {
			t.Fatalf("workspace of %s: %+v", agent, ws)
		}
		return id
	}
	cookies := func(ws string) string {
		t.Helper()
		dir, _ := h.profiles.Dir(ws)
		raw, err := os.ReadFile(filepath.Join(dir, "Default", "Cookies"))
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	if got := cookies(wsOf("agent-a")); got != "cookies of 2" {
		t.Fatalf("agent-a's profile is the folder with the newest sign-in: %q", got)
	}
	if got := cookies(wsOf("agent-b")); got != "b cookies of 1" {
		t.Fatalf("with no record the profile is folder 1: %q", got)
	}
	for _, kept := range []string{"agent-a/1/Default/Cookies", "agent-a/3/Default/Cookies", "agent-b/2/Default/Cookies", "agent-a/" + legacySitesFile} {
		if _, err := os.Stat(filepath.Join(old, kept)); err != nil {
			t.Fatalf("%s must stay on disk: %v", kept, err)
		}
	}
	if _, err := os.Stat(filepath.Join(old, "agent-a", "2")); !os.IsNotExist(err) {
		t.Fatal("the folder that became a profile moved")
	}
	if len(h.store.Tree().Workspaces) != 2 {
		t.Fatalf("an agent without folders gets its workspace on first use, not from the migration: %+v", h.store.Tree().Workspaces)
	}

	before := h.store.Tree()
	if err := MigrateLegacyProfiles(NewAgents(h.m), h.profiles, old, h.dir); err != nil {
		t.Fatal(err)
	}
	after := h.store.Tree()
	if after.Rev != before.Rev || len(after.Workspaces) != 2 {
		t.Fatalf("a second run changed the tree: rev %d to %d, %d workspaces", before.Rev, after.Rev, len(after.Workspaces))
	}
	if _, err := os.Stat(filepath.Join(h.dir, legacyPendingFile)); !os.IsNotExist(err) {
		t.Fatal("no move may stay recorded as under way")
	}
}

func TestLegacyMoveInterruptedAfterTheWorkspaceWasMadeIsFinishedNotRepeated(t *testing.T) {
	h := newTree(t, "unused")
	old := filepath.Join(h.dir, "browsers")
	writeFile(t, filepath.Join(old, "agent-a", "1", "Default", "Cookies"), "kept sign-in")
	agents := NewAgents(h.m)
	ws, err := agents.Workspace("agent-a")
	if err != nil {
		t.Fatal(err)
	}
	if err := writeRecord(h.dir, legacyPendingFile, map[string]string{"agent-a": filepath.Join(old, "agent-a", "1")}); err != nil {
		t.Fatal(err)
	}
	if err := MigrateLegacyProfiles(NewAgents(h.m), h.profiles, old, h.dir); err != nil {
		t.Fatal(err)
	}
	dir, _ := h.profiles.Dir(ws)
	if raw, err := os.ReadFile(filepath.Join(dir, "Default", "Cookies")); err != nil || string(raw) != "kept sign-in" {
		t.Fatalf("the interrupted move was not finished in the workspace made before it: %q %v", raw, err)
	}
	if len(h.store.Tree().Workspaces) != 1 {
		t.Fatalf("a second workspace was made: %+v", h.store.Tree().Workspaces)
	}
}

func TestLegacyFolderIsNeverMovedOverAProfileThatHoldsData(t *testing.T) {
	h := newTree(t, "unused")
	old := filepath.Join(h.dir, "browsers")
	writeFile(t, filepath.Join(old, "agent-a", "1", "Default", "Cookies"), "old")
	agents := NewAgents(h.m)
	ws, err := agents.Workspace("agent-a")
	if err != nil {
		t.Fatal(err)
	}
	dir, _ := h.profiles.Dir(ws)
	writeFile(t, filepath.Join(dir, "Default", "Cookies"), "in use")
	if err := MigrateLegacyProfiles(agents, h.profiles, old, h.dir); err != nil {
		t.Fatalf("an agent with a workspace is left alone: %v", err)
	}
	if err := writeRecord(h.dir, legacyPendingFile, map[string]string{"agent-a": filepath.Join(old, "agent-a", "1")}); err != nil {
		t.Fatal(err)
	}
	if err := MigrateLegacyProfiles(agents, h.profiles, old, h.dir); err == nil {
		t.Fatal("a profile that holds data was replaced")
	}
	if raw, _ := os.ReadFile(filepath.Join(dir, "Default", "Cookies")); string(raw) != "in use" {
		t.Fatalf("profile now holds %q", raw)
	}
	if _, err := os.Stat(filepath.Join(old, "agent-a", "1")); err != nil {
		t.Fatalf("the legacy folder must survive a refused move: %v", err)
	}
}

func TestChooseLegacyFallsBackToFolderOneThenTheLowest(t *testing.T) {
	base := t.TempDir()
	writeFile(t, filepath.Join(base, "4", "x"), "")
	writeFile(t, filepath.Join(base, "2", "x"), "")
	if got, err := chooseLegacy(base); err != nil || filepath.Base(got) != "2" {
		t.Fatalf("lowest folder when 1 is gone: %q %v", got, err)
	}
	writeFile(t, filepath.Join(base, "1", "x"), "")
	writeFile(t, filepath.Join(base, legacySitesFile), `{"9":{"gone.com":"2026-12-12T00:00:00Z"}}`)
	if got, err := chooseLegacy(base); err != nil || filepath.Base(got) != "1" {
		t.Fatalf("a record for a missing folder is ignored: %q %v", got, err)
	}
	empty := t.TempDir()
	if got, err := chooseLegacy(empty); err != nil || got != "" {
		t.Fatalf("no folders: %q %v", got, err)
	}
}

func legacyCookies(t *testing.T, h *harness, agents *Agents, agent string) string {
	t.Helper()
	ws, err := agents.Workspace(agent)
	if err != nil {
		t.Fatal(err)
	}
	dir, _ := h.profiles.Dir(ws)
	raw, err := os.ReadFile(filepath.Join(dir, "Default", "Cookies"))
	if err != nil {
		t.Fatalf("%s: %v", agent, err)
	}
	return string(raw)
}

func TestLegacyOneAgentFailingDoesNotStopTheOthersAndIsRetried(t *testing.T) {
	logs := captureLogs(t)
	h := newTree(t, "unused")
	old := filepath.Join(h.dir, "browsers")
	writeFile(t, filepath.Join(old, "agent-a", "1", "Default", "Cookies"), "a")
	writeFile(t, filepath.Join(old, "agent-a", legacySitesFile), "{not json")
	writeFile(t, filepath.Join(old, "agent-b", "1", "Default", "Cookies"), "b")
	agents := NewAgents(h.m)
	err := MigrateLegacyProfiles(agents, h.profiles, old, h.dir)
	if err == nil || !strings.Contains(err.Error(), "agent-a") {
		t.Fatalf("the failing agent is reported: %v", err)
	}
	if got := legacyCookies(t, h, agents, "agent-b"); got != "b" {
		t.Fatalf("the agent after the failing one was not migrated: %q", got)
	}
	if !strings.Contains(logs.String(), "code=web_legacy_profile_failed") || !strings.Contains(logs.String(), "will_retry_next_start=true") {
		t.Fatalf("log: %s", logs.String())
	}
	writeFile(t, filepath.Join(old, "agent-a", legacySitesFile), "{}")
	agents = NewAgents(h.m)
	if err := MigrateLegacyProfiles(agents, h.profiles, old, h.dir); err != nil {
		t.Fatal(err)
	}
	if got := legacyCookies(t, h, agents, "agent-a"); got != "a" {
		t.Fatalf("agent-a is migrated at the next start: %q", got)
	}
}

func TestLegacyMovesIntoAnEmptyWorkspaceTheHelperAlreadyMade(t *testing.T) {
	h := newTree(t, "unused")
	old := filepath.Join(h.dir, "browsers")
	writeFile(t, filepath.Join(old, "agent-a", "1", "Default", "Cookies"), "sign-in")
	agents := NewAgents(h.m)
	made, err := agents.Workspace("agent-a")
	if err != nil {
		t.Fatal(err)
	}
	if err := MigrateLegacyProfiles(agents, h.profiles, old, h.dir); err != nil {
		t.Fatal(err)
	}
	if got := legacyCookies(t, h, agents, "agent-a"); got != "sign-in" {
		t.Fatalf("%q", got)
	}
	if ws, _ := agents.Workspace("agent-a"); ws != made || len(h.store.Tree().Workspaces) != 1 {
		t.Fatalf("the workspace the helper made is the one migrated into: %q %+v", ws, h.store.Tree().Workspaces)
	}
}

func TestLegacyCrashMidwayIsFinishedAndRerunChangesNothing(t *testing.T) {
	for name, crash := range map[string]func(t *testing.T, dest, from string){
		"after the destination was cleared": func(t *testing.T, dest, from string) {
			if err := os.Remove(dest); err != nil {
				t.Fatal(err)
			}
		},
		"after the rename": func(t *testing.T, dest, from string) {
			if err := os.Remove(dest); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(from, dest); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := newTree(t, "unused")
			old := filepath.Join(h.dir, "browsers")
			from := filepath.Join(old, "agent-a", "1")
			writeFile(t, filepath.Join(from, "Default", "Cookies"), "sign-in")
			agents := NewAgents(h.m)
			ws, err := agents.Workspace("agent-a")
			if err != nil {
				t.Fatal(err)
			}
			dest, _ := h.profiles.Dir(ws)
			if err := writeRecord(h.dir, legacyPendingFile, map[string]string{"agent-a": from}); err != nil {
				t.Fatal(err)
			}
			crash(t, dest, from)
			agents = NewAgents(h.m)
			if err := MigrateLegacyProfiles(agents, h.profiles, old, h.dir); err != nil {
				t.Fatal(err)
			}
			if got := legacyCookies(t, h, agents, "agent-a"); got != "sign-in" {
				t.Fatalf("%q", got)
			}
			before := h.store.Tree().Rev
			if err := MigrateLegacyProfiles(NewAgents(h.m), h.profiles, old, h.dir); err != nil || h.store.Tree().Rev != before {
				t.Fatalf("a re-run changes nothing: %v", err)
			}
			if _, err := os.Stat(filepath.Join(h.dir, legacyPendingFile)); !os.IsNotExist(err) {
				t.Fatal("a finished move is not recorded as under way")
			}
		})
	}
}

func TestLegacyBlockedAgentBlocksOnlyItselfAndSaysItWillNotBeRetriedBlindly(t *testing.T) {
	logs := captureLogs(t)
	h := newTree(t, "unused")
	old := filepath.Join(h.dir, "browsers")
	writeFile(t, filepath.Join(old, "agent-a", "1", "Default", "Cookies"), "old")
	writeFile(t, filepath.Join(old, "agent-b", "1", "Default", "Cookies"), "b")
	agents := NewAgents(h.m)
	ws, _ := agents.Workspace("agent-a")
	dir, _ := h.profiles.Dir(ws)
	writeFile(t, filepath.Join(dir, "Default", "Cookies"), "in use")
	if err := writeRecord(h.dir, legacyPendingFile, map[string]string{"agent-a": filepath.Join(old, "agent-a", "1")}); err != nil {
		t.Fatal(err)
	}
	err := MigrateLegacyProfiles(agents, h.profiles, old, h.dir)
	if !errors.Is(err, errLegacyBlocked) {
		t.Fatalf("%v", err)
	}
	if got := legacyCookies(t, h, agents, "agent-b"); got != "b" {
		t.Fatalf("agent-b must still migrate: %q", got)
	}
	if !strings.Contains(logs.String(), "will_retry_next_start=false") {
		t.Fatalf("a blocked agent is not told it will be retried: %s", logs.String())
	}
}

func TestTaskStatusKeepsItsAgentsWorkspaceLiveOnlyWhileItIsAwake(t *testing.T) {
	h := newTree(t, "unused")
	k := kitOn(t, h)
	ws, err := k.agents.Workspace("agent-a")
	if err != nil {
		t.Fatal(err)
	}
	live := func() bool {
		t.Helper()
		w, _ := h.store.Workspace(ws)
		return w.Live != nil && *w.Live
	}
	task := newTask("1", "agent-a", "look")
	for status, want := range map[string]bool{"working": true, "paused": true, "idle": true, "asking": true, "asleep": false, "stopped": false, "": false} {
		k.StatusChanged(task, "working")
		if !live() {
			t.Fatal("a working task makes the workspace live")
		}
		k.StatusChanged(task, status)
		if live() != want {
			t.Errorf("status %q: live %v, want %v", status, live(), want)
		}
	}
	k.StatusChanged(task, "")
	other := newTask("2", "agent-b", "look")
	k.StatusChanged(other, "working")
	if live() {
		t.Fatal("another agent's task must not light this workspace")
	}
}

func TestAdoptionRefusesAnUnreadableRecordAndLeavesIt(t *testing.T) {
	h := newTree(t, "unused")
	record := filepath.Join(h.dir, "agents.json")
	writeFile(t, record, `{not json`)
	if err := AdoptLegacyOwners(h.store, record); err == nil {
		t.Fatal("an unreadable record must fail so the browser does not start and agents get no second workspace")
	}
	if raw, _ := os.ReadFile(record); string(raw) != `{not json` {
		t.Fatalf("the record is left as it was: %q", raw)
	}
	if err := AdoptLegacyOwners(h.store, filepath.Join(h.dir, "none.json")); err != nil {
		t.Fatalf("no record is nothing to adopt: %v", err)
	}
}

func TestAdoptionClearsPinsAndFavoritesSoAgentTabsCanExpire(t *testing.T) {
	h := newTree(t, "unused")
	ws, _ := h.store.CreateWorkspace(web.WorkspaceCreate{Name: "agent-a"})
	tab, err := h.store.CreateTab(ws.Workspace.ID, web.TabCreate{URL: "https://a.example", Pinned: true})
	if err != nil {
		t.Fatal(err)
	}
	yes := true
	if _, err := h.store.PatchTab(tab.ID, web.TabPatch{Favorite: &yes}); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := h.store.AdoptAgentOwners(map[string]string{"agent-a": ws.Workspace.ID}); err != nil {
		t.Fatal(err)
	}
	tree := h.store.Tree()
	if tree.Tabs[0].Pinned || tree.Tabs[0].Favorite || len(tree.Favorites) != 0 {
		t.Fatalf("agent tabs are never pinned: %+v %v", tree.Tabs[0], tree.Favorites)
	}
}
