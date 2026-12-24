package web

import "sort"

// TreeSchema3 is GET /web/tree without ?v=4: the tree as the clients that predate schema 4 decode
// it. Only web tabs, no folders, no kind and no folder_id; tab order is renumbered per workspace
// and pinned flag so it reads the same without folders. An agent workspace is live only while it
// has a web tab.
//
// BRIDGE: delete this type, Tree.Schema3 and the v parameter of GET /web/tree and GET /events
// when no Thaali older than the schema 4 release and no Khisso older than f28248e is in use.
type TreeSchema3 struct {
	Rev        int64       `json:"rev"`
	Workspaces []Workspace `json:"workspaces"`
	Tabs       []Tab       `json:"tabs"`
}

// Schema3 returns t, already in contract order, as TreeSchema3.
//
// BRIDGE: see TreeSchema3.
func (t Tree) Schema3() TreeSchema3 {
	wsPos := map[string]int{}
	for i, w := range t.Workspaces {
		wsPos[w.ID] = i
	}
	out := TreeSchema3{Rev: t.Rev, Workspaces: append([]Workspace{}, t.Workspaces...), Tabs: []Tab{}}
	hasTab := map[string]bool{}
	for _, tab := range t.Tabs {
		if isWebTab(tab) {
			hasTab[tab.WorkspaceID] = true
			out.Tabs = append(out.Tabs, tab)
		}
	}
	for i, w := range out.Workspaces {
		if w.Live != nil {
			live := hasTab[w.ID]
			out.Workspaces[i].Live = &live
		}
	}
	sort.SliceStable(out.Tabs, func(i, j int) bool {
		a, b := out.Tabs[i], out.Tabs[j]
		if a.WorkspaceID != b.WorkspaceID {
			return wsPos[a.WorkspaceID] < wsPos[b.WorkspaceID]
		}
		return a.Pinned && !b.Pinned
	})
	next := map[[2]any]int{}
	for i := range out.Tabs {
		tab := &out.Tabs[i]
		key := [2]any{tab.WorkspaceID, tab.Pinned}
		tab.Order = next[key]
		next[key]++
		tab.Kind, tab.FolderID = "", ""
	}
	return out
}
