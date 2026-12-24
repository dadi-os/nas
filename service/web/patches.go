package web

import "reflect"

// Patch event types published on GET /events?v=4, one per entity a structural commit changed.
const (
	EventTabUpsert       = "tab_upsert"
	EventTabRemove       = "tab_remove"
	EventFolderUpsert    = "folder_upsert"
	EventFolderRemove    = "folder_remove"
	EventWorkspaceUpsert = "workspace_upsert"
	EventWorkspaceRemove = "workspace_remove"

	// maxPatchEvents is the most entities one commit may change and still be sent as patches.
	maxPatchEvents = 32
)

// PatchHeader opens every patch event. Rev is the tree revision the commit produced. A commit
// publishes Parts events numbered Part 1..Parts in the order a client applies them: workspace
// upserts, folder upserts, tab upserts, tab removals, folder removals, workspace removals.
//
// A client holding Rev r applies a patch only when it continues the sequence: Part 1 with
// Rev == r+1, then each following Part of the same Rev; its revision becomes Rev after the last
// part. Any other patch, or a web_changed with a Rev above its own, means a patch was dropped or
// never sent (a commit that changes more than 32 entities sends none): the client refetches
// GET /web/tree?v=4.
type PatchHeader struct {
	Type  string `json:"type"`
	Rev   int64  `json:"rev"`
	Part  int    `json:"part"`
	Parts int    `json:"parts"`
}

func (h *PatchHeader) header() *PatchHeader { return h }

// patchEvent is any of the patch event types.
type patchEvent interface{ header() *PatchHeader }

// TabUpsertEvent carries a tab that was added or changed, in its GET /web/tree?v=4 shape.
type TabUpsertEvent struct {
	PatchHeader
	Tab Tab `json:"tab"`
}

// FolderUpsertEvent carries a folder that was added or changed.
type FolderUpsertEvent struct {
	PatchHeader
	Folder Folder `json:"folder"`
}

// WorkspaceUpsertEvent carries a workspace that was added or changed.
type WorkspaceUpsertEvent struct {
	PatchHeader
	Workspace Workspace `json:"workspace"`
}

// RemoveEvent says the tab, folder or workspace ID, by Type, is gone.
type RemoveEvent struct {
	PatchHeader
	ID string `json:"id"`
}

// diffByID returns the items of next that are new or differ from prev, and the ids of prev that
// next lacks.
func diffByID[T any](prev, next []T, id func(T) string) (changed []T, gone []string) {
	old := make(map[string]T, len(prev))
	for _, p := range prev {
		old[id(p)] = p
	}
	for _, n := range next {
		if p, ok := old[id(n)]; !ok || !reflect.DeepEqual(p, n) {
			changed = append(changed, n)
		}
		delete(old, id(n))
	}
	for _, p := range prev {
		if _, left := old[id(p)]; left {
			gone = append(gone, id(p))
		}
	}
	return changed, gone
}

// patchEvents lists what changed between prev and next as numbered events for next.Rev, or nil
// when more than maxPatchEvents entities changed: a client then refetches the tree.
func patchEvents(prev, next Tree) []patchEvent {
	head := func(typ string) PatchHeader { return PatchHeader{Type: typ, Rev: next.Rev} }
	var out []patchEvent
	workspaces, goneWorkspaces := diffByID(prev.Workspaces, next.Workspaces, func(w Workspace) string { return w.ID })
	folders, goneFolders := diffByID(prev.Folders, next.Folders, func(f Folder) string { return f.ID })
	tabs, goneTabs := diffByID(prev.Tabs, next.Tabs, func(t Tab) string { return t.ID })
	for _, w := range workspaces {
		out = append(out, &WorkspaceUpsertEvent{head(EventWorkspaceUpsert), w})
	}
	for _, f := range folders {
		out = append(out, &FolderUpsertEvent{head(EventFolderUpsert), f})
	}
	for _, t := range tabs {
		out = append(out, &TabUpsertEvent{head(EventTabUpsert), exposeTab(t)})
	}
	for _, id := range goneTabs {
		out = append(out, &RemoveEvent{head(EventTabRemove), id})
	}
	for _, id := range goneFolders {
		out = append(out, &RemoveEvent{head(EventFolderRemove), id})
	}
	for _, id := range goneWorkspaces {
		out = append(out, &RemoveEvent{head(EventWorkspaceRemove), id})
	}
	if len(out) > maxPatchEvents {
		return nil
	}
	for i, e := range out {
		e.header().Part, e.header().Parts = i+1, len(out)
	}
	return out
}
