package main

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	// findFoldersDebounce is how long folder changes gather before they are published as one rev.
	findFoldersDebounce = 250 * time.Millisecond
	// findFoldersEventMax is how many paths an fs_folders event lists; a larger batch is announced
	// without its lists.
	findFoldersEventMax = 500
	// findFoldersJournalMax is how many changed paths are kept for GET /fs/folders?since=.
	findFoldersJournalMax = 4096
)

// folderChange is one folder that entered the index, or left it.
type folderChange struct {
	path  string
	added bool
}

// folderBatch is the folder changes published together as rev.
type folderBatch struct {
	rev     int
	changes []folderChange
}

// folderNet is what happened to one path over a run of changes: the first and the last of them,
// true for entering. A path that entered first and left last, or the other way round, did not change.
type folderNet struct{ first, last bool }

// folderNets gathers changes by path.
type folderNets map[string]folderNet

func (n folderNets) put(path string, added bool) {
	net, seen := n[path]
	if !seen {
		net.first = added
	}
	net.last = added
	n[path] = net
}

// lists is the net of the changes, each side in path order and never nil.
func (n folderNets) lists() FSFolderLists {
	lists := FSFolderLists{Added: []string{}, Removed: []string{}}
	for path, net := range n {
		switch {
		case net.first != net.last:
		case net.last:
			lists.Added = append(lists.Added, path)
		default:
			lists.Removed = append(lists.Removed, path)
		}
	}
	sort.Strings(lists.Added)
	sort.Strings(lists.Removed)
	return lists
}

// folderLog is the history of the set of folders in a findIndex: the folders whose name does not
// begin with a dot, the same ones POST /fs/find offers for an empty query. Changes gather in
// pending and are published together as the next rev. Nothing is recorded before the index is
// built. Its fields are guarded by findIndex.mu.
type folderLog struct {
	// epoch names this index; one made after a restart has another.
	epoch string
	rev   int
	// floor is the oldest rev the journal can tell the changes since.
	floor   int
	journal []folderBatch
	// held is how many changes the journal keeps.
	held    int
	pending folderNets
	// delay is how long pending gathers before it is published.
	delay time.Duration
	// publish receives the event of each new rev, with findIndex.mu held; nil publishes nothing.
	publish func(FSFoldersEvent)
}

func newFolderLog() folderLog {
	raw := make([]byte, 8)
	if _, err := rand.Read(raw); err != nil {
		panic("no random bytes for the folder epoch: " + err.Error())
	}
	return folderLog{epoch: hex.EncodeToString(raw), pending: folderNets{}, delay: findFoldersDebounce}
}

// folderChanged records that n entered the index, or left it. The first change after a rev starts
// the wait for the next. The caller holds mu.
func (ix *findIndex) folderChanged(n *findNode, added bool) {
	if !ix.built || !n.dir || n.parent == nil || strings.HasPrefix(n.name, ".") {
		return
	}
	if len(ix.folders.pending) == 0 {
		time.AfterFunc(ix.folders.delay, func() {
			ix.mu.Lock()
			defer ix.mu.Unlock()
			ix.publishFolders(false)
		})
	}
	ix.folders.pending.put(n.path(), added)
}

// publishFolders makes what is pending the next rev and announces it. With rebuilt the set is
// declared new as a whole: there is a rev though nothing is pending, the journal starts over, and
// the event lists nothing. The caller holds mu.
func (ix *findIndex) publishFolders(rebuilt bool) {
	log := &ix.folders
	if len(log.pending) == 0 && !rebuilt {
		return
	}
	lists := log.pending.lists()
	log.pending = folderNets{}
	if len(lists.Added)+len(lists.Removed) == 0 && !rebuilt {
		return
	}
	ev := FSFoldersEvent{Type: "fs_folders", Epoch: log.epoch, From: log.rev, Rev: log.rev + 1}
	log.rev++
	batch := folderBatch{rev: log.rev}
	for _, path := range lists.Removed {
		batch.changes = append(batch.changes, folderChange{path: path})
	}
	for _, path := range lists.Added {
		batch.changes = append(batch.changes, folderChange{path: path, added: true})
	}
	log.journal, log.held = append(log.journal, batch), log.held+len(batch.changes)
	for log.held > findFoldersJournalMax || rebuilt && len(log.journal) > 0 {
		log.floor, log.held = log.journal[0].rev, log.held-len(log.journal[0].changes)
		log.journal = log.journal[1:]
	}
	if rebuilt {
		log.floor = log.rev
	} else if len(batch.changes) <= findFoldersEventMax {
		ev.FSFolderLists = &lists
	}
	if log.publish != nil {
		log.publish(ev)
	}
}

// foldersSince publishes what is pending and returns the rev reached with either the net changes
// since rev since of epoch, or, when the journal does not reach back to it (since is negative, the
// epoch is another's, the index is not built), the index laid out to list every folder from.
func (ix *findIndex) foldersSince(epoch string, since int) (head foldersHead, delta *FSFolderLists, flat *findFlat) {
	ix.mu.Lock()
	defer ix.mu.Unlock()
	ix.publishFolders(false)
	log := &ix.folders
	head = foldersHead{Epoch: log.epoch, Rev: log.rev, Indexing: !ix.built}
	if !ix.built || epoch != log.epoch || since < log.floor || since > log.rev {
		return head, nil, ix.layout()
	}
	nets := folderNets{}
	for _, batch := range log.journal {
		if batch.rev <= since {
			continue
		}
		for _, c := range batch.changes {
			nets.put(c.path, c.added)
		}
	}
	lists := nets.lists()
	return head, &lists, nil
}

// folders is the path of every folder whose name does not begin with a dot, the newest first.
func (f *findFlat) folders() []string {
	var at []int
	for i := range f.entries {
		if e := &f.entries[i]; e.dir && !strings.HasPrefix(e.node.name, ".") {
			at = append(at, i)
		}
	}
	sort.SliceStable(at, func(i, j int) bool { return f.entries[at[i]].mtime > f.entries[at[j]].mtime })
	paths := make([]string, len(at))
	for i, n := range at {
		paths[i] = f.entries[n].path()
	}
	return paths
}

// foldersHead is what every answer of GET /fs/folders begins with.
type foldersHead struct {
	// Epoch names the index the revs count in; it is another after every start of the service.
	Epoch string `json:"epoch"`
	Rev   int    `json:"rev"`
	// Indexing is true until the home has been read once: folders are missing, and an fs_folders
	// event says when to ask again.
	Indexing bool `json:"indexing"`
}

// foldersFull is the whole answer of GET /fs/folders: every folder under the owner's home, relative
// to it, the newest first.
type foldersFull struct {
	foldersHead
	Folders []string `json:"folders"`
}

// foldersDelta is the answer of GET /fs/folders?epoch=&since= when the journal reaches back to since.
type foldersDelta struct {
	foldersHead
	FSFolderLists
}

// handleFolders is GET /fs/folders: every folder under the owner's home that POST /fs/find offers
// for an empty query, as paths relative to the home, the newest first; or, for ?epoch=&since= that
// name a rev of this index the journal still reaches, only the folders added and removed since. It
// offers no folder that is gone or that the caller may not see.
func (f *fsHost) handleFolders(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	since := -1
	if query.Has("since") {
		n, err := strconv.Atoi(query.Get("since"))
		if err != nil || n < 0 {
			writeError(w, r, http.StatusBadRequest, CodeInvalidRequest, "since must be a rev, a whole number not below 0")
			return
		}
		since = n
	}
	head, delta, flat := f.index.foldersSince(query.Get("epoch"), since)
	seen := func(paths []string) []string {
		kept := make([]string, 0, len(paths))
		for _, rel := range paths {
			path := filepath.Join(f.host.ownerHome, rel)
			if _, err := os.Lstat(path); err == nil {
				kept = append(kept, rel)
			} else if errors.Is(err, fs.ErrNotExist) {
				f.index.touch(path)
			}
		}
		return kept
	}
	if delta != nil {
		delta.Added = seen(delta.Added)
		writeJSON(w, http.StatusOK, foldersDelta{head, *delta})
		return
	}
	writeJSON(w, http.StatusOK, foldersFull{head, seen(flat.folders())})
}
