package web

import (
	"encoding/json"
	"os"
	"path/filepath"
)

// frozenPage is what a frozen tab keeps besides its URL and title: where the page and its inner
// scroll containers were scrolled to.
type frozenPage struct {
	ScrollX float64       `json:"scroll_x"`
	ScrollY float64       `json:"scroll_y"`
	Inner   []innerScroll `json:"inner,omitempty"`
}

// innerScroll is a scrolled element other than the page: Path is its child index at each level
// from the document element down, so a page rebuilt the same way finds it again.
type innerScroll struct {
	Path []int   `json:"p"`
	X    float64 `json:"x"`
	Y    float64 `json:"y"`
}

func (p frozenPage) zero() bool { return p.ScrollX == 0 && p.ScrollY == 0 && len(p.Inner) == 0 }

// snapshotStore keeps a frozen tab's last picture (<tab>.jpg) and scroll position (<tab>.json)
// under dir.
type snapshotStore struct{ dir string }

func (s snapshotStore) path(tab, ext string) string { return filepath.Join(s.dir, tab+ext) }

// write replaces the tab's snapshot and scroll position through temporary files and renames.
func (s snapshotStore) write(tab string, jpeg []byte, page frozenPage) error {
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return err
	}
	meta, err := json.Marshal(page)
	if err != nil {
		return err
	}
	for _, f := range []struct {
		ext  string
		data []byte
	}{{".jpg", jpeg}, {".json", meta}} {
		if err := writeFileAtomic(s.path(tab, f.ext), f.data); err != nil {
			return err
		}
	}
	return nil
}

func writeFileAtomic(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), "snap-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// image returns the stored jpeg; a missing one is os.ErrNotExist.
func (s snapshotStore) image(tab string) ([]byte, error) { return os.ReadFile(s.path(tab, ".jpg")) }

// page returns the stored scroll position, zero when there is none.
func (s snapshotStore) page(tab string) frozenPage {
	var p frozenPage
	if raw, err := os.ReadFile(s.path(tab, ".json")); err == nil {
		_ = json.Unmarshal(raw, &p)
	}
	return p
}

func (s snapshotStore) remove(tab string) {
	_ = os.Remove(s.path(tab, ".jpg"))
	_ = os.Remove(s.path(tab, ".json"))
}
