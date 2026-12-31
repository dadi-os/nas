package main

import (
	"bytes"
	"container/heap"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	findLimitDefault = 50
	findLimitMax     = 500
	// findShort is how few matches make a search also offer names that only spell the query out.
	findShort = 10
)

// Costs of one word of a query against one name, the lowest first.
const (
	costWhole = iota
	costStem
	costPrefix
	costWordStart
	costInside
	costFolder
)

// Groups of matches, each listed after the whole of the one before.
const (
	groupName = iota
	groupFolders
	groupSpelled
)

// findFlat is the index laid out for searching: every folded path one after another, in the order
// of a walk, so what a folder holds is one range.
type findFlat struct {
	entries []flatEntry
	text    []byte
	// starts says for each byte of text whether it begins a word.
	starts []bool
}

type flatEntry struct {
	node *findNode
	// at and name are where the path, relative to the index's root, and its last segment begin in
	// text; end is where it ends.
	at, name, end uint32
	// below is the index after the last entry inside this one.
	below uint32
	depth uint16
	dir   bool
	// chars has a bit set for each character of the folded path (charBit).
	chars uint64
	mtime int64
}

// layout returns the index laid out for searching, made again when it changed. The caller holds mu.
func (ix *findIndex) layout() *findFlat {
	if ix.flat != nil {
		return ix.flat
	}
	flat := &findFlat{entries: make([]flatEntry, 0, ix.size.entries), text: make([]byte, 0, ix.size.text), starts: make([]bool, 0, ix.size.text)}
	var add func(n *findNode, from, to uint32, chars uint64, depth uint16)
	add = func(n *findNode, from, to uint32, chars uint64, depth uint16) {
		for _, child := range n.children {
			e := flatEntry{node: child, at: uint32(len(flat.text)), depth: depth, dir: child.dir, mtime: child.mtime}
			if depth > 0 {
				flat.text = append(flat.text, flat.text[from:to]...)
				flat.starts = append(flat.starts, flat.starts[from:to]...)
				flat.put('/', false)
			}
			e.name = uint32(len(flat.text))
			prev := '/'
			for _, r := range child.name {
				start := wordStart(prev, r)
				prev = r
				if r < utf8.RuneSelf {
					flat.put(lower(byte(r)), start)
					continue
				}
				for _, b := range fold(r) {
					flat.put(b, start)
					start = false
				}
			}
			e.end = uint32(len(flat.text))
			e.chars = chars | charBits(flat.text[e.name:e.end])
			i := len(flat.entries)
			flat.entries = append(flat.entries, e)
			add(child, e.at, e.end, e.chars, depth+1)
			flat.entries[i].below = uint32(len(flat.entries))
		}
	}
	add(ix.top, 0, 0, 0, 0)
	ix.flat = flat
	ix.size.entries, ix.size.text = len(flat.entries)+64, len(flat.text)+4096
	return flat
}

// path is the entry's path relative to the index's root.
func (e *flatEntry) path() string { return e.node.path() }

func (f *findFlat) put(b byte, start bool) {
	f.text = append(f.text, b)
	f.starts = append(f.starts, start)
}

// wordStart reports whether r begins a word after prev: past a separator, at a capital after a small
// letter, or at a digit or letter after the other.
func wordStart(prev, r rune) bool {
	letter, digit := unicode.IsLetter(r), unicode.IsDigit(r)
	if !letter && !digit {
		return false
	}
	if !unicode.IsLetter(prev) && !unicode.IsDigit(prev) {
		return !unicode.Is(unicode.Mn, prev)
	}
	return unicode.IsUpper(r) && !unicode.IsUpper(prev) || digit != unicode.IsDigit(prev)
}

// folds maps accented Latin letters to their plain ones.
var folds = func() map[rune]string {
	m := map[rune]string{'ß': "ss", 'æ': "ae", 'œ': "oe"}
	for plain, accented := range map[string]string{
		"a": "àáâãäåāăąǎ", "c": "çćĉċč", "d": "ďđð", "e": "èéêëēĕėęě", "g": "ĝğġģ", "h": "ĥħ", "i": "ìíîïĩīĭįıǐ", "j": "ĵ", "k": "ķ", "l": "ĺļľŀł",
		"n": "ñńņňŉ", "o": "òóôõöøōŏőǒ", "r": "ŕŗř", "s": "śŝşšș", "t": "ţťŧț", "u": "ùúûüũūŭůűųǔ", "w": "ŵ", "y": "ýÿŷ", "z": "źżž",
	} {
		for _, r := range accented {
			m[r] = plain
		}
	}
	return m
}()

// fold is r without case and accents; a combining accent is nothing.
func fold(r rune) []byte {
	if r >= 0x300 && r <= 0x36f {
		return nil
	}
	r = unicode.ToLower(r)
	if plain, ok := folds[r]; ok {
		return []byte(plain)
	}
	return utf8.AppendRune(nil, r)
}

func lower(b byte) byte {
	if b >= 'A' && b <= 'Z' {
		return b + 'a' - 'A'
	}
	return b
}

func foldText(s string) []byte {
	var out []byte
	for _, r := range s {
		out = append(out, fold(r)...)
	}
	return out
}

// charBits is the set of characters in text, letters and digits exactly and the rest sharing bits.
// Spaces and slashes are left out.
func charBits(text []byte) uint64 {
	var bits uint64
	for _, b := range text {
		switch {
		case b >= 'a' && b <= 'z':
			bits |= 1 << (b - 'a')
		case b >= '0' && b <= '9':
			bits |= 1 << (26 + b - '0')
		case b != ' ' && b != '/':
			bits |= 1 << (36 + b%28)
		}
	}
	return bits
}

// findQuery is one search of the index.
type findQuery struct {
	text string
	// cwd is the folder searched and near the one whose contents come first, relative to the
	// index's root; near may be empty.
	cwd, near string
	// kind is file, folder or empty for both.
	kind          string
	offset, limit int
}

// findTerm is one part of a query: a word, or a path as its segments.
type findTerm struct {
	word []byte
	path [][]byte
}

func newFindTerm(text []byte) findTerm {
	if !bytes.Contains(text, []byte("/")) {
		return findTerm{word: text}
	}
	var t findTerm
	for _, segment := range bytes.Split(text, []byte("/")) {
		if len(segment) > 0 {
			t.path = append(t.path, segment)
		}
	}
	if text[len(text)-1] == '/' {
		t.path = append(t.path, nil)
	}
	return t
}

// findHit is a match with what orders it.
type findHit struct {
	entry *flatEntry
	group int
	far   bool
	cost  int
}

// before reports whether a is listed before b.
func (a findHit) before(b findHit) bool {
	switch {
	case a.group != b.group:
		return a.group < b.group
	case a.far != b.far:
		return b.far
	case a.cost != b.cost:
		return a.cost < b.cost
	case a.entry.dir != b.entry.dir:
		return a.entry.dir
	}
	if x, y := a.entry.end-a.entry.name, b.entry.end-b.entry.name; x != y {
		return x < y
	}
	if a.entry.depth != b.entry.depth {
		return a.entry.depth < b.entry.depth
	}
	return a.newer(b)
}

func (a findHit) newer(b findHit) bool {
	if a.entry.mtime != b.entry.mtime {
		return a.entry.mtime > b.entry.mtime
	}
	return a.entry.at < b.entry.at
}

// findHeap keeps the best hits seen, the worst of them on top.
type findHeap struct {
	hits   []findHit
	before func(a, b findHit) bool
}

func (h *findHeap) Len() int           { return len(h.hits) }
func (h *findHeap) Less(i, j int) bool { return h.before(h.hits[j], h.hits[i]) }
func (h *findHeap) Swap(i, j int)      { h.hits[i], h.hits[j] = h.hits[j], h.hits[i] }
func (h *findHeap) Push(x any)         { h.hits = append(h.hits, x.(findHit)) }
func (h *findHeap) Pop() any {
	last := h.hits[len(h.hits)-1]
	h.hits = h.hits[:len(h.hits)-1]
	return last
}

func (h *findHeap) offer(hit findHit, size int) {
	if len(h.hits) < size {
		heap.Push(h, hit)
	} else if h.before(hit, h.hits[0]) {
		h.hits[0] = hit
		heap.Fix(h, 0)
	}
}

// search returns the matches of q from its offset on, best first, at most its limit, and whether
// there are more. An empty text lists everything, newest first. A hidden name matches only a word
// that starts with a dot. ok is false when q.cwd is not in
// the index.
func (f *findFlat) search(ctx context.Context, q findQuery) (hits []findHit, more, ok bool, err error) {
	from, to, skip := 0, len(f.entries), 0
	if q.cwd != "" {
		i := f.index(q.cwd)
		if i < 0 {
			return nil, false, false, nil
		}
		from, to = i+1, int(f.entries[i].below)
		skip = int(f.entries[i].end-f.entries[i].at) + 1
	}
	nearFrom, nearTo, nearSkip := 0, 0, 0
	if i := f.index(q.near); q.near != "" && i >= 0 {
		nearFrom, nearTo = i+1, int(f.entries[i].below)
		nearSkip = int(f.entries[i].end-f.entries[i].at) + 1
	}
	text := foldText(q.text)
	var terms []findTerm
	for _, word := range bytes.Fields(text) {
		terms = append(terms, newFindTerm(word))
	}
	whole := newFindTerm(text)
	want := charBits(text)
	hidden := false
	for _, term := range terms {
		word := term.word
		if term.path != nil {
			word = term.path[len(term.path)-1]
		}
		hidden = hidden || bytes.HasPrefix(word, []byte("."))
	}
	size := q.offset + q.limit + 1
	h := &findHeap{before: findHit.before}
	if len(terms) == 0 {
		h.before = func(a, b findHit) bool {
			if a.far != b.far {
				return b.far
			}
			return a.newer(b)
		}
	}
	scan := func(match func(e *flatEntry, at uint32) (group, cost int, ok bool)) (int, error) {
		found := 0
		for i := from; i < to; i++ {
			if i%4096 == 0 && ctx.Err() != nil {
				return 0, ctx.Err()
			}
			e := &f.entries[i]
			if e.chars&want != want || q.kind == "file" && e.dir || q.kind == "folder" && !e.dir || !hidden && f.text[e.name] == '.' {
				continue
			}
			near := i >= nearFrom && i < nearTo
			at := e.at + uint32(skip)
			if near && nearSkip > skip {
				at = e.at + uint32(nearSkip)
			}
			group, cost, ok := match(e, at)
			if !ok && near && nearSkip > skip {
				group, cost, ok = match(e, e.at+uint32(skip))
			}
			if ok {
				found++
				h.offer(findHit{entry: e, group: group, far: nearTo > 0 && !near, cost: cost}, size)
			}
		}
		return found, nil
	}
	found, err := scan(func(e *flatEntry, at uint32) (int, int, bool) { return f.match(e, at, terms, whole) })
	if err == nil && found < findShort && len(terms) > 0 && whole.path == nil {
		letters := bytes.ReplaceAll(text, []byte(" "), nil)
		_, err = scan(func(e *flatEntry, at uint32) (int, int, bool) {
			cost, ok := f.spelled(e.name, e.end, letters)
			if ok {
				_, _, listed := f.match(e, at, terms, whole)
				ok = !listed
			}
			return groupSpelled, cost, ok
		})
	}
	if err != nil {
		return nil, false, true, err
	}
	hits = make([]findHit, len(h.hits))
	for i := len(hits) - 1; i >= 0; i-- {
		hits[i] = heap.Pop(h).(findHit)
	}
	more = len(hits) == size
	if more {
		hits = hits[:size-1]
	}
	return hits[min(q.offset, len(hits)):], more, true, nil
}

// index is the place of the entry whose path is path, or -1.
func (f *findFlat) index(path string) int {
	at, end := 0, len(f.entries)
	names := strings.Split(path, "/")
	for i, name := range names {
		for at < end && f.entries[at].node.name != name {
			at = int(f.entries[at].below)
		}
		if at >= end {
			return -1
		}
		if i < len(names)-1 {
			at, end = at+1, int(f.entries[at].below)
		}
	}
	return at
}

// match scores e, whose path is looked at from at on: every term has to match somewhere, in any
// order. The whole query may do better than its terms, as in a name with spaces.
func (f *findFlat) match(e *flatEntry, at uint32, terms []findTerm, whole findTerm) (group, cost int, ok bool) {
	group = groupFolders
	for _, term := range terms {
		c, named := f.termCost(e, at, term)
		if c < 0 {
			group = -1
			break
		}
		cost += c
		if named {
			group = groupName
		}
	}
	// Only a path with a space in it can match whole where one of its terms does not.
	if len(terms) > 1 && (group >= 0 || whole.path != nil) {
		if c, named := f.termCost(e, at, whole); c >= 0 && named && (group != groupName || c < cost) {
			return groupName, c, true
		}
	}
	return group, cost, group >= 0
}

// termCost is what term costs against e and whether it matched e's own name; the cost is negative
// when it does not match. A path matches folder by folder, upwards from the name, and each folder
// passed over costs one.
func (f *findFlat) termCost(e *flatEntry, at uint32, term findTerm) (cost int, named bool) {
	if term.path == nil {
		if c := f.nameCost(e.name, e.end, term.word, !e.dir); c >= 0 {
			return c, true
		}
		if at < e.name && bytes.Contains(f.text[at:e.name], term.word) {
			return costFolder, false
		}
		return -1, false
	}
	last := term.path[len(term.path)-1]
	cost = costInside
	if last != nil {
		if cost = f.nameCost(e.name, e.end, last, !e.dir); cost < 0 {
			return -1, false
		}
	}
	end := e.name
	for i := len(term.path) - 2; i >= 0; i-- {
		for {
			if end <= at {
				return -1, false
			}
			start := at + uint32(bytes.LastIndexByte(f.text[at:end-1], '/')+1)
			c := f.nameCost(start, end-1, term.path[i], false)
			end = start
			if c >= 0 {
				cost += c
				break
			}
			cost++
		}
	}
	return cost, true
}

// nameCost is what word costs against the path segment at text[from:to], a file's name or a
// folder's, or -1.
func (f *findFlat) nameCost(from, to uint32, word []byte, file bool) int {
	name := f.text[from:to]
	i := bytes.Index(name, word)
	switch {
	case i < 0:
		return -1
	case len(word) == len(name):
		return costWhole
	case file && i == 0 && name[len(word)] == '.' && bytes.LastIndexByte(name, '.') == len(word):
		return costStem
	case i == 0:
		return costPrefix
	}
	for {
		if f.starts[int(from)+i] {
			return costWordStart
		}
		next := bytes.Index(name[i+1:], word)
		if next < 0 {
			return costInside
		}
		i += 1 + next
	}
}

// spelled reports whether letters occur in the name at text[from:to] in order. The cost is how many
// other characters lie between them, and more when the first does not begin a word.
func (f *findFlat) spelled(from, to uint32, letters []byte) (cost int, ok bool) {
	n := 0
	var first uint32
	for i := from; i < to; i++ {
		if f.text[i] != letters[n] {
			continue
		}
		if n == 0 {
			first = i
			if !f.starts[i] {
				cost = findShort
			}
		}
		if n++; n == len(letters) {
			return cost + int(i-first) + 1 - n, true
		}
	}
	return 0, false
}

type findRequest struct {
	Query  string `json:"query"`
	Cwd    string `json:"cwd"`
	Near   string `json:"near"`
	Kind   string `json:"kind"`
	Offset int    `json:"offset"`
	Limit  *int   `json:"limit"`
}

type findResponse struct {
	Entries []globEntry `json:"entries"`
	// Next is the offset of the next page, absent on the last.
	Next int `json:"next,omitempty"`
	// Indexing is true until the home has been read once: a path that is missing may still come.
	Indexing bool `json:"indexing"`
	// IndexingRead and IndexingFound are sent while Indexing: how many folders that first read
	// has read, of how many it has found so far. More are found as it reads, so the share can
	// fall back before it reaches the whole.
	IndexingRead  int64 `json:"indexing_read,omitempty"`
	IndexingFound int64 `json:"indexing_found,omitempty"`
}

// handleFind is POST /fs/find: the files and folders under cwd (the owner's home when omitted) whose
// name or path matches query, best first, a page at a time; the newest ones for an empty query. It
// answers from the index and offers no path that is gone or that the caller may not see.
func (f *fsHost) handleFind(w http.ResponseWriter, r *http.Request) {
	var req findRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, r, http.StatusBadRequest, CodeInvalidRequest, "invalid json body")
		return
	}
	if req.Kind != "" && req.Kind != "file" && req.Kind != "folder" {
		writeError(w, r, http.StatusBadRequest, CodeInvalidRequest, "kind must be file or folder")
		return
	}
	limit := findLimitDefault
	if req.Limit != nil {
		limit = *req.Limit
	}
	if limit < 1 || limit > findLimitMax || req.Offset < 0 {
		writeError(w, r, http.StatusBadRequest, CodeInvalidRequest, "limit must be 1 to 500 and offset not negative")
		return
	}
	home := f.host.ownerHome
	folder := func(path string) (string, bool) {
		if path == "" {
			return "", true
		}
		resolved, err := f.host.resolveHomePath(path, true, false)
		if err != nil {
			writePathError(w, r, err)
			return "", false
		}
		return strings.TrimPrefix(strings.TrimPrefix(resolved, home), "/"), true
	}
	cwd, ok := folder(req.Cwd)
	if !ok {
		return
	}
	near, ok := folder(req.Near)
	if !ok {
		return
	}
	text := strings.TrimSpace(req.Query)
	if rest, ok := strings.CutPrefix(text, "~"); ok && (rest == "" || rest[0] == '/') {
		text = rest
	} else if rest, ok := strings.CutPrefix(text, home); ok && (rest == "" || rest[0] == '/') {
		text = rest
	}
	q := findQuery{text: strings.TrimLeft(text, "/"), cwd: cwd, near: near, kind: req.Kind, offset: req.Offset, limit: limit}
	f.index.mu.Lock()
	flat, built := f.index.layout(), f.index.built
	f.index.mu.Unlock()
	hits, more, ok, err := flat.search(r.Context(), q)
	if err != nil {
		return
	}
	if !ok && built {
		writeError(w, r, http.StatusConflict, CodeNotIndexed, "what "+req.Cwd+" holds is generated or hidden, so it is not searched")
		return
	}
	resp := findResponse{Entries: make([]globEntry, 0, len(hits)), Indexing: !built}
	if !built {
		resp.IndexingRead, resp.IndexingFound = f.index.walkRead.Load(), f.index.walkFound.Load()
	}
	for _, hit := range hits {
		path := filepath.Join(home, hit.entry.path())
		if _, err := os.Lstat(path); err == nil {
			resp.Entries = append(resp.Entries, globEntry{Path: path, IsDir: hit.entry.dir})
		} else if errors.Is(err, fs.ErrNotExist) {
			f.index.touch(path)
		}
	}
	if more {
		resp.Next = req.Offset + limit
	}
	writeJSON(w, http.StatusOK, resp)
}
