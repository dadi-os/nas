package browser

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dadi-os/nas/service/web"
)

func groupNamed(t *testing.T, h *harness, name string) web.Group {
	t.Helper()
	for _, g := range h.store.Tree().Groups {
		if g.Name == name {
			return g
		}
	}
	t.Fatalf("no group named %q in %+v", name, h.store.Tree().Groups)
	return web.Group{}
}

func TestAgentWorkspaceIsMadeOnFirstUseInTheAgentsGroupAndKeptByIdentity(t *testing.T) {
	h := newTree(t, "unused")
	ctx := context.Background()
	agents := NewAgents(h.m, filepath.Join(h.dir, "agents.json"))
	a, err := agents.Workspace(ctx, "agent-a")
	if err != nil {
		t.Fatal(err)
	}
	if again, err := agents.Workspace(ctx, "agent-a"); err != nil || again != a {
		t.Fatalf("a second look-up made %q, want %q: %v", again, a, err)
	}
	b, err := agents.Workspace(ctx, "agent-b")
	if err != nil || b == a {
		t.Fatalf("another agent got %q: %v", b, err)
	}
	group := groupNamed(t, h, agentsGroup)
	for _, id := range []string{a, b} {
		ws, ok := h.store.Workspace(id)
		if !ok || ws.GroupID == nil || *ws.GroupID != group.ID {
			t.Fatalf("workspace %s is not filed in the Agents group: %+v", id, ws)
		}
	}
	if len(h.store.Tree().Groups) != 1 {
		t.Fatalf("one group for every agent: %+v", h.store.Tree().Groups)
	}

	renamed, other := "Helpers", "Research"
	if _, err := h.store.UpdateGroup(group.ID, web.GroupPatch{Name: &renamed}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.UpdateWorkspace(a, web.WorkspacePatch{Name: &other}); err != nil {
		t.Fatal(err)
	}
	reopened := NewAgents(h.m, filepath.Join(h.dir, "agents.json"))
	if got, err := reopened.Workspace(ctx, "agent-a"); err != nil || got != a {
		t.Fatalf("a renamed workspace stays the agent's, across a restart: %q %v", got, err)
	}
	if c, err := reopened.Workspace(ctx, "agent-c"); err != nil || len(h.store.Tree().Groups) != 1 {
		t.Fatalf("a renamed group stays the group of new workspaces: %q %v %+v", c, err, h.store.Tree().Groups)
	}

	if _, err := h.store.DeleteWorkspace(a); err != nil {
		t.Fatal(err)
	}
	made, err := reopened.Workspace(ctx, "agent-a")
	if err != nil || made == a {
		t.Fatalf("a deleted workspace is made again: %q %v", made, err)
	}
	if _, err := h.store.DeleteGroup(group.ID); err != nil {
		t.Fatal(err)
	}
	again, err := reopened.Workspace(ctx, "agent-b")
	if err != nil || again == b || len(h.store.Tree().Groups) != 1 {
		t.Fatalf("deleting the group deleted its workspaces; the next use makes both again: %q %v %+v", again, err, h.store.Tree().Groups)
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
	ctx := context.Background()
	agents := NewAgents(h.m, filepath.Join(h.dir, "agents.json"))
	long := "application-bot-" + strings.Repeat("a-long-company-and-role-", 4) + "2027"
	if len([]rune(long)) <= 80 {
		t.Fatalf("test id is only %d characters", len([]rune(long)))
	}
	id, err := agents.Workspace(ctx, long)
	if err != nil {
		t.Fatalf("a long agent id has no workspace: %v", err)
	}
	ws, ok := h.store.Workspace(id)
	if !ok || len([]rune(ws.Name)) > 80 || !strings.HasPrefix(long, ws.Name) {
		t.Fatalf("workspace label %q does not cut the agent id", ws.Name)
	}
	if again, err := agents.Workspace(ctx, long); err != nil || again != id {
		t.Fatalf("a second look-up made %q, want %q: %v", again, id, err)
	}
}

func TestLegacyFoldersBecomeWorkspaceProfilesOnceAndOthersStayUntouched(t *testing.T) {
	h := newTree(t, "unused")
	ctx := context.Background()
	old := filepath.Join(h.dir, "browsers")
	for _, f := range []string{"1", "2", "3"} {
		writeFile(t, filepath.Join(old, "agent-a", f, "Default", "Cookies"), "cookies of "+f)
	}
	writeFile(t, filepath.Join(old, "agent-a", legacySitesFile), `{"1":{"linkedin.com":"2026-12-01T10:00:00Z"},"2":{"d2l.msu.edu":"2026-12-10T10:00:00Z","chase.com":"2026-12-09T10:00:00Z"},"3":{"x.com":"2026-11-01T10:00:00Z"}}`)
	for _, f := range []string{"1", "2"} {
		writeFile(t, filepath.Join(old, "agent-b", f, "Default", "Cookies"), "b cookies of "+f)
	}
	writeFile(t, filepath.Join(old, "agent-c", "notes.txt"), "no folders")
	agents := NewAgents(h.m, filepath.Join(h.dir, "agents.json"))
	if err := MigrateLegacyProfiles(ctx, agents, h.profiles, old, h.dir); err != nil {
		t.Fatal(err)
	}

	group := groupNamed(t, h, agentsGroup)
	wsOf := func(agent string) string {
		t.Helper()
		id, err := agents.Workspace(ctx, agent)
		if err != nil {
			t.Fatal(err)
		}
		ws, _ := h.store.Workspace(id)
		if ws.GroupID == nil || *ws.GroupID != group.ID || ws.Name != agent {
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
	if err := MigrateLegacyProfiles(ctx, NewAgents(h.m, filepath.Join(h.dir, "agents.json")), h.profiles, old, h.dir); err != nil {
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
	ctx := context.Background()
	old := filepath.Join(h.dir, "browsers")
	writeFile(t, filepath.Join(old, "agent-a", "1", "Default", "Cookies"), "kept sign-in")
	agents := NewAgents(h.m, filepath.Join(h.dir, "agents.json"))
	ws, err := agents.Workspace(ctx, "agent-a")
	if err != nil {
		t.Fatal(err)
	}
	if err := writeRecord(h.dir, legacyPendingFile, map[string]string{"agent-a": filepath.Join(old, "agent-a", "1")}); err != nil {
		t.Fatal(err)
	}
	if err := MigrateLegacyProfiles(ctx, NewAgents(h.m, filepath.Join(h.dir, "agents.json")), h.profiles, old, h.dir); err != nil {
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
	ctx := context.Background()
	old := filepath.Join(h.dir, "browsers")
	writeFile(t, filepath.Join(old, "agent-a", "1", "Default", "Cookies"), "old")
	agents := NewAgents(h.m, filepath.Join(h.dir, "agents.json"))
	ws, err := agents.Workspace(ctx, "agent-a")
	if err != nil {
		t.Fatal(err)
	}
	dir, _ := h.profiles.Dir(ws)
	writeFile(t, filepath.Join(dir, "Default", "Cookies"), "in use")
	if err := MigrateLegacyProfiles(ctx, agents, h.profiles, old, h.dir); err != nil {
		t.Fatalf("an agent with a workspace is left alone: %v", err)
	}
	if err := writeRecord(h.dir, legacyPendingFile, map[string]string{"agent-a": filepath.Join(old, "agent-a", "1")}); err != nil {
		t.Fatal(err)
	}
	if err := MigrateLegacyProfiles(ctx, agents, h.profiles, old, h.dir); err == nil {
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
	ws, err := agents.Workspace(context.Background(), agent)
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
	ctx := context.Background()
	old := filepath.Join(h.dir, "browsers")
	writeFile(t, filepath.Join(old, "agent-a", "1", "Default", "Cookies"), "a")
	writeFile(t, filepath.Join(old, "agent-a", legacySitesFile), "{not json")
	writeFile(t, filepath.Join(old, "agent-b", "1", "Default", "Cookies"), "b")
	agents := NewAgents(h.m, filepath.Join(h.dir, "agents.json"))
	err := MigrateLegacyProfiles(ctx, agents, h.profiles, old, h.dir)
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
	agents = NewAgents(h.m, filepath.Join(h.dir, "agents.json"))
	if err := MigrateLegacyProfiles(ctx, agents, h.profiles, old, h.dir); err != nil {
		t.Fatal(err)
	}
	if got := legacyCookies(t, h, agents, "agent-a"); got != "a" {
		t.Fatalf("agent-a is migrated at the next start: %q", got)
	}
}

func TestLegacyMovesIntoAnEmptyWorkspaceTheHelperAlreadyMade(t *testing.T) {
	h := newTree(t, "unused")
	ctx := context.Background()
	old := filepath.Join(h.dir, "browsers")
	writeFile(t, filepath.Join(old, "agent-a", "1", "Default", "Cookies"), "sign-in")
	agents := NewAgents(h.m, filepath.Join(h.dir, "agents.json"))
	made, err := agents.Workspace(ctx, "agent-a")
	if err != nil {
		t.Fatal(err)
	}
	if err := MigrateLegacyProfiles(ctx, agents, h.profiles, old, h.dir); err != nil {
		t.Fatal(err)
	}
	if got := legacyCookies(t, h, agents, "agent-a"); got != "sign-in" {
		t.Fatalf("%q", got)
	}
	if ws, _ := agents.Workspace(ctx, "agent-a"); ws != made || len(h.store.Tree().Workspaces) != 1 {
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
			ctx := context.Background()
			old := filepath.Join(h.dir, "browsers")
			from := filepath.Join(old, "agent-a", "1")
			writeFile(t, filepath.Join(from, "Default", "Cookies"), "sign-in")
			agents := NewAgents(h.m, filepath.Join(h.dir, "agents.json"))
			ws, err := agents.Workspace(ctx, "agent-a")
			if err != nil {
				t.Fatal(err)
			}
			dest, _ := h.profiles.Dir(ws)
			if err := writeRecord(h.dir, legacyPendingFile, map[string]string{"agent-a": from}); err != nil {
				t.Fatal(err)
			}
			crash(t, dest, from)
			agents = NewAgents(h.m, filepath.Join(h.dir, "agents.json"))
			if err := MigrateLegacyProfiles(ctx, agents, h.profiles, old, h.dir); err != nil {
				t.Fatal(err)
			}
			if got := legacyCookies(t, h, agents, "agent-a"); got != "sign-in" {
				t.Fatalf("%q", got)
			}
			before := h.store.Tree().Rev
			if err := MigrateLegacyProfiles(ctx, NewAgents(h.m, filepath.Join(h.dir, "agents.json")), h.profiles, old, h.dir); err != nil || h.store.Tree().Rev != before {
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
	ctx := context.Background()
	old := filepath.Join(h.dir, "browsers")
	writeFile(t, filepath.Join(old, "agent-a", "1", "Default", "Cookies"), "old")
	writeFile(t, filepath.Join(old, "agent-b", "1", "Default", "Cookies"), "b")
	agents := NewAgents(h.m, filepath.Join(h.dir, "agents.json"))
	ws, _ := agents.Workspace(ctx, "agent-a")
	dir, _ := h.profiles.Dir(ws)
	writeFile(t, filepath.Join(dir, "Default", "Cookies"), "in use")
	if err := writeRecord(h.dir, legacyPendingFile, map[string]string{"agent-a": filepath.Join(old, "agent-a", "1")}); err != nil {
		t.Fatal(err)
	}
	err := MigrateLegacyProfiles(ctx, agents, h.profiles, old, h.dir)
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
