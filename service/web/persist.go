package web

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// schemaVersion is the version of the tree file.
const schemaVersion = 1

var idPattern = regexp.MustCompile(`^[gwt]-[0-9a-f]{8}$`)

// treeFile is $DADI_STATE_DIR/web/tree.json.
type treeFile struct {
	Schema int `json:"schema"`
	Tree
}

// readTree loads and validates the tree at path. A missing file is an empty tree at rev 0; a
// file that does not parse or breaks a rule is an error.
func readTree(path string) (Tree, error) {
	raw, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return Tree{Groups: []Group{}, Workspaces: []Workspace{}, Favorites: []string{}, Tabs: []Tab{}}, nil
	}
	if err != nil {
		return Tree{}, fmt.Errorf("read %s: %w", path, err)
	}
	var f treeFile
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&f); err != nil {
		return Tree{}, fmt.Errorf("parse %s: %w", path, err)
	}
	if f.Schema != schemaVersion {
		return Tree{}, fmt.Errorf("%s has schema %d, want %d", path, f.Schema, schemaVersion)
	}
	if err := validateTree(f.Tree); err != nil {
		return Tree{}, fmt.Errorf("%s: %w", path, err)
	}
	return f.Tree, nil
}

// writeTree writes t to path through a temporary file and a rename, so a crash leaves the old
// file or the new one.
func writeTree(path string, t Tree) error {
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
	groups := map[string]bool{}
	for _, g := range t.Groups {
		if err := claim("group", "g", g.ID); err != nil {
			return err
		}
		if err := validateName(g.Name); err != nil {
			return fmt.Errorf("group %s: %w", g.ID, err)
		}
		if err := place("groups", g.Order); err != nil {
			return err
		}
		groups[g.ID] = true
	}
	workspaces := map[string]bool{}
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
		partition := "workspaces:"
		if w.GroupID != nil {
			if !groups[*w.GroupID] {
				return fmt.Errorf("workspace %s is in unknown group %q", w.ID, *w.GroupID)
			}
			partition += *w.GroupID
		}
		if err := place(partition, w.Order); err != nil {
			return err
		}
		workspaces[w.ID] = true
	}
	for _, tab := range t.Tabs {
		if err := claim("tab", "t", tab.ID); err != nil {
			return err
		}
		if !workspaces[tab.WorkspaceID] {
			return fmt.Errorf("tab %s is in unknown workspace %q", tab.ID, tab.WorkspaceID)
		}
		switch tab.State {
		case TabLive, TabFrozen, TabWaking, TabCrashed:
		default:
			return fmt.Errorf("tab %s has state %q", tab.ID, tab.State)
		}
		if tab.Where != "" && tab.Where != WhereBox {
			return fmt.Errorf("tab %s has where %q", tab.ID, tab.Where)
		}
		if tab.Favorite && !tab.Pinned {
			return fmt.Errorf("tab %s is a favorite but not pinned", tab.ID)
		}
		if tab.CreatedBy == "" {
			return fmt.Errorf("tab %s has no created_by", tab.ID)
		}
		if err := place(fmt.Sprintf("tabs:%s:%t", tab.WorkspaceID, tab.Pinned), tab.Order); err != nil {
			return err
		}
	}
	listed := map[string]bool{}
	for _, id := range t.Favorites {
		if listed[id] {
			return fmt.Errorf("favorite %q is listed twice", id)
		}
		listed[id] = true
	}
	for _, tab := range t.Tabs {
		if tab.Favorite != listed[tab.ID] {
			return fmt.Errorf("tab %s favorite flag and the favorites list disagree", tab.ID)
		}
		delete(listed, tab.ID)
	}
	for id := range listed {
		return fmt.Errorf("favorite %q is not a tab", id)
	}
	return nil
}
