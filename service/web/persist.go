package web

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
)

// schemaVersion is the version of the tree file.
const schemaVersion = 4

// legacySchemaVersion is the tree file that still had workspace groups; agentTabSchemaVersion is
// the one whose tabs carried helper attachments and last_active_at; webOnlySchemaVersion is the
// one before folders and tab kinds.
const (
	legacySchemaVersion   = 1
	agentTabSchemaVersion = 2
	webOnlySchemaVersion  = 3
)

var idPattern = regexp.MustCompile(`^[wtf]-[0-9a-f]{8}$`)

// treeFile is $DADI_STATE_DIR/web/tree.json.
type treeFile struct {
	Schema int `json:"schema"`
	Tree
}

// groupsDropped says a tree file with workspace groups was converted to flat workspaces.
type groupsDropped struct {
	// From is the schema the file had.
	From   int
	Groups int
	// Grouped is the ids of the workspaces that sat in a group.
	Grouped []string
}

// readTree loads and validates the tree at path. A missing file is an empty tree at rev 0; a
// file that does not parse or breaks a rule is an error. A file of the legacy schema is converted
// and reported through the second result, which is nil otherwise. The third result says the file
// still held favorites, which are dropped on the way in (see dropFavorites).
func readTree(path string) (Tree, *groupsDropped, bool, error) {
	raw, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return Tree{Workspaces: []Workspace{}, Folders: []Folder{}, Tabs: []Tab{}}, nil, false, nil
	}
	if err != nil {
		return Tree{}, nil, false, fmt.Errorf("read %s: %w", path, err)
	}
	var head struct {
		Schema int `json:"schema"`
	}
	if err := json.Unmarshal(raw, &head); err != nil {
		return Tree{}, nil, false, fmt.Errorf("parse %s: %w", path, err)
	}
	raw, hadFavorites := dropFavorites(raw)
	var tree Tree
	var dropped *groupsDropped
	switch head.Schema {
	case schemaVersion:
		var f treeFile
		if err := decodeStrict(raw, &f); err != nil {
			return Tree{}, nil, false, fmt.Errorf("parse %s: %w", path, err)
		}
		tree = f.Tree
	case webOnlySchemaVersion:
		// BRIDGE: schema 3 had no folders and no tab kinds; both are additive, so the file decodes
		// as it is and Open keeps tree.schema3.json beside it before writing schema 4. Remove once
		// every box has run the schema 4 Nas.
		var f treeFile
		if err := decodeStrict(raw, &f); err != nil {
			return Tree{}, nil, false, fmt.Errorf("parse %s: %w", path, err)
		}
		tree, dropped = f.Tree, &groupsDropped{From: webOnlySchemaVersion}
	case agentTabSchemaVersion:
		var f treeFile
		if err := decodeStrict(upgradeAgentTabs(raw), &f); err != nil {
			return Tree{}, nil, false, fmt.Errorf("parse %s: %w", path, err)
		}
		tree, dropped = f.Tree, &groupsDropped{From: agentTabSchemaVersion}
	case legacySchemaVersion:
		if tree, dropped, err = flattenLegacy(raw); err != nil {
			return Tree{}, nil, false, fmt.Errorf("parse %s: %w", path, err)
		}
	default:
		return Tree{}, nil, false, fmt.Errorf("%s has schema %d, want %d", path, head.Schema, schemaVersion)
	}
	if tree.Folders == nil {
		tree.Folders = []Folder{}
	}
	if err := validateTree(tree); err != nil {
		return Tree{}, nil, false, fmt.Errorf("%s: %w", path, err)
	}
	return tree, dropped, hadFavorites, nil
}

// legacyBackupName is the copy of the tree.json of schema from kept beside it, which the previous
// Nas image reads after a rollback.
func legacyBackupName(from int) string { return fmt.Sprintf("tree.schema%d.json", from) }

// backupLegacyTree copies the tree file at path, of schema from, to legacyBackupName in the same
// directory, once: an existing copy is never replaced. The copy is complete on disk before it
// appears.
//
// BRIDGE: goes with flattenLegacy.
func backupLegacyTree(path string, from int) (string, error) {
	return backupTreeAs(path, legacyBackupName(from))
}

// localBackupName is the copy of tree.json made before the first local tab is committed: the
// last file an older Nas, which cannot read local tabs, can still read.
const localBackupName = "tree.pre-local-tabs.json"

// backupTreeAs copies the tree file at path to name beside it, once and durably.
func backupTreeAs(path, name string) (string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, "tree-backup-*.tmp")
	if err != nil {
		return "", err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(raw); err != nil {
		tmp.Close()
		return "", err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return "", err
	}
	if err := tmp.Close(); err != nil {
		return "", err
	}
	backup := filepath.Join(dir, name)
	if err := os.Link(tmp.Name(), backup); err != nil && !os.IsExist(err) {
		return "", err
	}
	return backup, nil
}

func decodeStrict(raw []byte, into any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	return dec.Decode(into)
}

// favoritesBackupName is the copy of tree.json made when its favorites are dropped. An older Nas
// reads the new tree as it is (no favorites listed, none flagged), so this is for a hand rollback
// that wants the favorites back.
const favoritesBackupName = "tree.pre-no-favorites.json"

// dropFavorites removes the keys of the retired favorites feature, Tree.favorites and each tab's
// favorite, and says whether the file had any. A favorite was a pinned tab, so every tab stays
// where it was and stays pinned. A file it cannot read is returned as it is, for the strict
// decode to report.
//
// BRIDGE: remove once every box has run this Nas and so holds a tree without the keys; then
// delete favoritesBackupName and the third result of readTree with it.
func dropFavorites(raw []byte) ([]byte, bool) {
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(raw, &doc); err != nil {
		return raw, false
	}
	_, found := doc["favorites"]
	delete(doc, "favorites")
	var tabs []map[string]json.RawMessage
	if err := json.Unmarshal(doc["tabs"], &tabs); err == nil {
		for _, tab := range tabs {
			if _, has := tab["favorite"]; has {
				found = true
				delete(tab, "favorite")
			}
		}
		doc["tabs"], _ = json.Marshal(tabs)
	}
	if !found {
		return raw, false
	}
	out, err := json.Marshal(doc)
	if err != nil {
		return raw, false
	}
	return out, true
}

// upgradeAgentTabs rewrites the tabs of a schema 2 file for schema 3: helper attachments and
// user_touched_at go, last_active_at becomes last_used_at. A file it cannot read is returned as
// it is, for the strict decode to report.
//
// BRIDGE: remove with flattenLegacy once every box has run the schema 3 Nas.
func upgradeAgentTabs(raw []byte) []byte {
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return raw
	}
	tabs, _ := doc["tabs"].([]any)
	for _, t := range tabs {
		tab, ok := t.(map[string]any)
		if !ok {
			continue
		}
		delete(tab, "attached")
		delete(tab, "user_touched_at")
		if at, found := tab["last_active_at"]; found {
			tab["last_used_at"] = at
			delete(tab, "last_active_at")
		}
	}
	doc["schema"] = schemaVersion
	out, err := json.Marshal(doc)
	if err != nil {
		return raw
	}
	return out
}

// legacyTree is the tree file of schema 1, in which workspaces sat in groups.
type legacyTree struct {
	Schema int   `json:"schema"`
	Rev    int64 `json:"rev"`
	Groups []struct {
		ID    string `json:"id"`
		Name  string `json:"name"`
		Order int    `json:"order"`
	} `json:"groups"`
	Workspaces []struct {
		Workspace
		GroupID *string `json:"group_id"`
	} `json:"workspaces"`
	Tabs []Tab `json:"tabs"`
}

// flattenLegacy converts a schema 1 tree: groups go and their workspaces follow the top-level
// ones in the order the tree showed them.
//
// BRIDGE: remove with Agents.AdoptLegacyOwners once every box has run the schema 2 Nas.
func flattenLegacy(raw []byte) (Tree, *groupsDropped, error) {
	var old legacyTree
	if err := decodeStrict(raw, &old); err != nil {
		return Tree{}, nil, err
	}
	groupOrder := map[string]int{}
	for _, g := range old.Groups {
		groupOrder[g.ID] = g.Order
	}
	type placed struct {
		w     Workspace
		group int
	}
	var all []placed
	var grouped []string
	for _, w := range old.Workspaces {
		group := -1
		if w.GroupID != nil {
			order, ok := groupOrder[*w.GroupID]
			if !ok {
				return Tree{}, nil, fmt.Errorf("workspace %s is in unknown group %q", w.ID, *w.GroupID)
			}
			group = order
		}
		if w.GroupID != nil {
			grouped = append(grouped, w.ID)
		}
		all = append(all, placed{w.Workspace, group})
	}
	sort.SliceStable(all, func(i, j int) bool {
		if all[i].group != all[j].group {
			return all[i].group < all[j].group
		}
		return all[i].w.Order < all[j].w.Order
	})
	tree := Tree{Rev: old.Rev + 1, Workspaces: []Workspace{}, Tabs: old.Tabs}
	for i, p := range all {
		p.w.Order = i
		tree.Workspaces = append(tree.Workspaces, p.w)
	}
	return tree, &groupsDropped{From: legacySchemaVersion, Groups: len(old.Groups), Grouped: grouped}, nil
}

// writeTree writes t to path through a temporary file and a rename, so a crash leaves the old
// file or the new one.
func writeTree(path string, t Tree) error {
	t.Tabs = slices.DeleteFunc(slices.Clone(t.Tabs), func(tab Tab) bool { return tab.Kind == KindTerminal && isAgentTab(tab) })
	if t.Folders == nil {
		t.Folders = []Folder{}
	}
	for i := range t.Tabs {
		t.Tabs[i].Driving, t.Tabs[i].Terminal = nil, nil
	}
	raw, err := json.MarshalIndent(treeFile{Schema: schemaVersion, Tree: t}, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), "tree-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(raw); err != nil {
		tmp.Close()
		return err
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

func validateName(name string) error {
	if n := len([]rune(name)); n < 1 || n > 80 || name != strings.TrimSpace(name) {
		return fmt.Errorf("name %q must be 1 to 80 characters without surrounding space", name)
	}
	return nil
}

// validateTree checks the references and orderings a tree must keep.
func validateTree(t Tree) error {
	if t.Rev < 0 {
		return fmt.Errorf("rev %d is negative", t.Rev)
	}
	ids := map[string]bool{}
	claim := func(kind, prefix, id string) error {
		if !idPattern.MatchString(id) || id[:1] != prefix {
			return fmt.Errorf("%s id %q is not valid", kind, id)
		}
		if ids[id] {
			return fmt.Errorf("id %q appears twice", id)
		}
		ids[id] = true
		return nil
	}
	orders := map[string]map[int]bool{}
	place := func(partition string, order int) error {
		if order < 0 {
			return fmt.Errorf("order %d in %s is negative", order, partition)
		}
		if orders[partition] == nil {
			orders[partition] = map[int]bool{}
		}
		if orders[partition][order] {
			return fmt.Errorf("order %d is used twice in %s", order, partition)
		}
		orders[partition][order] = true
		return nil
	}
	agents := map[string]bool{}
	workspaces := map[string]bool{}
	workspaceOwned := map[string]bool{}
	for _, w := range t.Workspaces {
		if err := claim("workspace", "w", w.ID); err != nil {
			return err
		}
		if err := validateName(w.Name); err != nil {
			return fmt.Errorf("workspace %s: %w", w.ID, err)
		}
		if err := validatePermissions(w.Permissions); err != nil {
			return fmt.Errorf("workspace %s: %w", w.ID, err)
		}
		if _, err := cleanIcon(w.Icon); err != nil {
			return fmt.Errorf("workspace %s: %w", w.ID, err)
		}
		if _, err := cleanColor(w.Color); err != nil {
			return fmt.Errorf("workspace %s: %w", w.ID, err)
		}
		partition := "workspaces:user"
		switch {
		case w.Owner == nil && w.Live != nil:
			return fmt.Errorf("workspace %s has live but no owner", w.ID)
		case w.Owner != nil:
			if w.Owner.Kind != OwnerAgent || w.Owner.AgentID == "" {
				return fmt.Errorf("workspace %s has owner %+v", w.ID, *w.Owner)
			}
			if agents[w.Owner.AgentID] {
				return fmt.Errorf("agent %q owns two workspaces", w.Owner.AgentID)
			}
			agents[w.Owner.AgentID] = true
			partition = "workspaces:agents"
		}
		if err := place(partition, w.Order); err != nil {
			return err
		}
		workspaces[w.ID] = true
		workspaceOwned[w.ID] = w.Owner != nil
	}
	folderWorkspace := map[string]string{}
	for _, f := range t.Folders {
		if err := claim("folder", "f", f.ID); err != nil {
			return err
		}
		if !workspaces[f.WorkspaceID] {
			return fmt.Errorf("folder %s is in unknown workspace %q", f.ID, f.WorkspaceID)
		}
		if workspaceOwned[f.WorkspaceID] {
			return fmt.Errorf("folder %s is in an agent workspace", f.ID)
		}
		if err := validateName(f.Name); err != nil {
			return fmt.Errorf("folder %s: %w", f.ID, err)
		}
		if err := place(fmt.Sprintf("root:%s:true", f.WorkspaceID), f.Order); err != nil {
			return err
		}
		folderWorkspace[f.ID] = f.WorkspaceID
	}
	for _, tab := range t.Tabs {
		if err := claim("tab", "t", tab.ID); err != nil {
			return err
		}
		if !workspaces[tab.WorkspaceID] {
			return fmt.Errorf("tab %s is in unknown workspace %q", tab.ID, tab.WorkspaceID)
		}
		if tab.FolderID != "" && folderWorkspace[tab.FolderID] != tab.WorkspaceID {
			return fmt.Errorf("tab %s is in folder %q, which is not a folder of its workspace", tab.ID, tab.FolderID)
		}
		if err := validateKind(tab, workspaceOwned[tab.WorkspaceID]); err != nil {
			return err
		}
		switch tab.State {
		case TabLive, TabFrozen, TabWaking, TabCrashed:
		case TabGone:
			if tab.Kind != KindTerminal {
				return fmt.Errorf("tab %s is gone but is not a terminal tab", tab.ID)
			}
		default:
			return fmt.Errorf("tab %s has state %q", tab.ID, tab.State)
		}
		switch tab.Where {
		case "", WhereBox:
			if (tab.LastOpenedAt != nil && isWebTab(tab)) || tab.Scroll != nil || tab.History != nil || tab.HistoryIndex != nil {
				return fmt.Errorf("tab %s runs on the box but has local fields", tab.ID)
			}
		case WhereLocal:
			if isAgentTab(tab) || workspaceOwned[tab.WorkspaceID] {
				return fmt.Errorf("tab %s is local but belongs to an agent", tab.ID)
			}
			if tab.LastOpenedAt == nil {
				return fmt.Errorf("local tab %s has no last_opened_at", tab.ID)
			}
			if tab.History != nil {
				if _, _, err := cleanHistory(tab.History, tab.HistoryIndex); err != nil || tab.HistoryIndex == nil {
					return fmt.Errorf("local tab %s has a bad history", tab.ID)
				}
			}
		default:
			return fmt.Errorf("tab %s has where %q", tab.ID, tab.Where)
		}
		if tab.PinnedURL != "" && !tab.Pinned {
			return fmt.Errorf("tab %s has a pinned_url but is not pinned", tab.ID)
		}
		if tab.FolderID != "" && !tab.Pinned {
			return fmt.Errorf("tab %s is in a folder but is not pinned", tab.ID)
		}
		if tab.CreatedBy == "" {
			return fmt.Errorf("tab %s has no created_by", tab.ID)
		}
		partition := fmt.Sprintf("tabs:%s:%s", tab.WorkspaceID, tab.FolderID)
		if tab.FolderID == "" {
			partition = fmt.Sprintf("root:%s:%t", tab.WorkspaceID, tab.Pinned)
		}
		if err := place(partition, tab.Order); err != nil {
			return err
		}
	}
	return nil
}

// validateKind checks the fields a tab's kind owns: a web tab has none of the other kinds', and a
// file or terminal tab is box-owned, has no page and carries exactly its own fields. Only
// a terminal tab an agent's helper made may belong to an agent, in that agent's workspace.
func validateKind(tab Tab, agentWorkspace bool) error {
	other := tab.Path != "" || tab.ViewState != nil || tab.TerminalID != "" || tab.PinnedPath != "" || tab.PinnedCwd != "" || tab.PinnedView != ""
	switch tab.Kind {
	case "", KindWeb:
		if other {
			return fmt.Errorf("web tab %s has fields of another kind", tab.ID)
		}
		return nil
	case KindNew:
		if other || tab.URL != "" || tab.PinnedURL != "" || tab.Title != "" || tab.Pinned || tab.FolderID != "" {
			return fmt.Errorf("new tab %s is pinned, in a folder or shows something", tab.ID)
		}
		if agentWorkspace || isAgentTab(tab) || tab.Where == WhereLocal {
			return fmt.Errorf("new tab %s belongs to an agent or is local", tab.ID)
		}
		return nil
	case KindFile, KindTerminal:
	default:
		return fmt.Errorf("tab %s has kind %q", tab.ID, tab.Kind)
	}
	if (agentWorkspace || isAgentTab(tab)) && !(tab.Kind == KindTerminal && agentWorkspace && isAgentTab(tab)) {
		return fmt.Errorf("tab %s is a %s tab but belongs to an agent", tab.ID, tab.Kind)
	}
	if tab.Where != "" && tab.Where != WhereBox {
		return fmt.Errorf("%s tab %s has where %q", tab.Kind, tab.ID, tab.Where)
	}
	if tab.URL != "" || tab.PinnedURL != "" {
		return fmt.Errorf("%s tab %s has a url", tab.Kind, tab.ID)
	}
	if tab.Pinned != (*tab.bookmark() != "") || (tab.Kind == KindFile && tab.PinnedCwd != "") || (tab.Kind == KindTerminal && tab.PinnedPath != "") {
		return fmt.Errorf("%s tab %s must have exactly one bookmark of its own kind, and only while pinned", tab.Kind, tab.ID)
	}
	if v := tab.PinnedView; v != "" && (tab.Kind != KindFile || !tab.Pinned || (v != ModeView && v != ModeEdit)) {
		return fmt.Errorf("%s tab %s has pinned_view %q; only a pinned file tab has one, view or edit", tab.Kind, tab.ID, v)
	}
	own := map[string]bool{
		KindFile:     tab.Path != "" && tab.TerminalID == "",
		KindTerminal: tab.TerminalID != "" && tab.Path == "" && tab.ViewState == nil,
	}
	if !own[tab.Kind] {
		return fmt.Errorf("%s tab %s has missing or foreign kind fields", tab.Kind, tab.ID)
	}
	if tab.Kind == KindFile {
		if err := validateFilePath(tab.Path); err != nil {
			return fmt.Errorf("file tab %s: %w", tab.ID, err)
		}
		if tab.ViewState != nil {
			if err := validateViewState(tab.ViewState); err != nil {
				return fmt.Errorf("file tab %s: %w", tab.ID, err)
			}
		}
	}
	return nil
}
