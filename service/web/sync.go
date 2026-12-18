package web

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// MaxSyncBytes caps a workspace's sync blob.
const MaxSyncBytes = 8 << 20

const maxDeviceBytes = 64

// syncMagic starts every blob file; the header is magic, version, unix nanoseconds of the write,
// the device name's length and the name, then the blob.
var syncMagic = []byte("DSY1")

// SyncBlob is a workspace's stored sync blob: opaque bytes Nas never reads, with the version,
// writer and time it carries.
type SyncBlob struct {
	SyncVersion
	Data []byte
}

// syncStore keeps one blob per user workspace under dir, each a single file replaced atomically
// (temporary file, fsync, rename, fsync of the directory) so a reader sees the old blob or the
// new one with its version. Files are 0600 and the content is never logged.
type syncStore struct {
	dir string
	now func() time.Time
	mu  sync.Mutex
	// check says whether the workspace may hold a blob; it runs under mu, so a write cannot land
	// after the workspace's delete has removed the blob.
	check func(workspace string) error
}

func (s *syncStore) path(workspace string) (string, error) {
	if !idPattern.MatchString(workspace) || workspace[0] != 'w' {
		return "", invalid("workspace id %q is not valid", workspace)
	}
	return filepath.Join(s.dir, workspace+".blob"), nil
}

func decodeSync(raw []byte) (SyncBlob, error) {
	if len(raw) < len(syncMagic)+18 || !bytes.Equal(raw[:len(syncMagic)], syncMagic) {
		return SyncBlob{}, fmt.Errorf("not a sync blob file")
	}
	h := raw[len(syncMagic):]
	version := int64(binary.BigEndian.Uint64(h))
	at := int64(binary.BigEndian.Uint64(h[8:]))
	n := int(binary.BigEndian.Uint16(h[16:]))
	if len(h) < 18+n {
		return SyncBlob{}, fmt.Errorf("sync blob file is cut short")
	}
	return SyncBlob{SyncVersion: SyncVersion{Version: version, Device: string(h[18 : 18+n]), UpdatedAt: time.Unix(0, at).UTC()}, Data: h[18+n:]}, nil
}

func encodeSync(b SyncBlob) []byte {
	head := make([]byte, 18)
	binary.BigEndian.PutUint64(head, uint64(b.Version))
	binary.BigEndian.PutUint64(head[8:], uint64(b.UpdatedAt.UnixNano()))
	binary.BigEndian.PutUint16(head[16:], uint16(len(b.Device)))
	out := append(append(append([]byte{}, syncMagic...), head...), b.Device...)
	return append(out, b.Data...)
}

// get returns the blob, or sync_not_found.
func (s *syncStore) get(workspace string) (SyncBlob, error) {
	p, err := s.path(workspace)
	if err != nil {
		return SyncBlob{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.read(p, workspace)
}

func (s *syncStore) read(p, workspace string) (SyncBlob, error) {
	raw, err := os.ReadFile(p)
	if os.IsNotExist(err) {
		return SyncBlob{}, Error{404, CodeSyncNotFound, "workspace " + workspace + " has no sync blob"}
	}
	if err != nil {
		return SyncBlob{}, internal("read sync blob of %s: %v", workspace, err)
	}
	b, err := decodeSync(raw)
	if err != nil {
		return SyncBlob{}, internal("sync blob of %s: %v", workspace, err)
	}
	return b, nil
}

// put replaces the blob. expect is the version the writer saw, or 0 for "none exists". A blob that
// moved on is sync_conflict naming the current version (0 when there is none).
func (s *syncStore) put(workspace, device string, expect int64, data []byte) (SyncVersion, error) {
	p, err := s.path(workspace)
	if err != nil {
		return SyncVersion{}, err
	}
	if len(data) == 0 {
		return SyncVersion{}, invalid("the sync blob is empty")
	}
	if len(data) > MaxSyncBytes {
		return SyncVersion{}, Error{413, CodeSyncTooLarge, fmt.Sprintf("the sync blob is over %d bytes", MaxSyncBytes)}
	}
	if len(device) > maxDeviceBytes || strings.ContainsFunc(device, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
		return SyncVersion{}, invalid("device must be at most %d characters without control characters", maxDeviceBytes)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.check(workspace); err != nil {
		return SyncVersion{}, err
	}
	var current int64
	if old, err := s.read(p, workspace); err == nil {
		current = old.Version
	} else if e, ok := err.(Error); !ok || e.Code != CodeSyncNotFound {
		return SyncVersion{}, err
	}
	if current != expect {
		return SyncVersion{}, SyncConflict{Current: current}
	}
	now := s.now().UTC()
	// The version is the write's time in milliseconds, or one more than the last: it only grows,
	// also across a delete, so no device can mistake a new blob for one it already holds.
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return SyncVersion{}, internal("create %s: %v", s.dir, err)
	}
	// The high-water mark outlives a delete of the blob, so a version is never issued twice even
	// if the clock moved back.
	version := max(now.UnixMilli(), current+1, s.highWater(p)+1)
	if err := writeFileDurable(p+".ver", []byte(strconv.FormatInt(version, 10))); err != nil {
		return SyncVersion{}, internal("write sync version of %s: %v", workspace, err)
	}
	blob := SyncBlob{SyncVersion: SyncVersion{Version: version, Device: device, UpdatedAt: now}, Data: data}
	if err := writeFileDurable(p, encodeSync(blob)); err != nil {
		return SyncVersion{}, internal("write sync blob of %s: %v", workspace, err)
	}
	slog.Info("web sync blob written", "code", LogSyncWritten, "workspace", workspace, "version", version, "bytes", len(data), "device", device)
	return blob.SyncVersion, nil
}

func (s *syncStore) highWater(blobPath string) int64 {
	raw, err := os.ReadFile(blobPath + ".ver")
	if err != nil {
		return 0
	}
	v, _ := strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 64)
	return v
}

// del deletes the blob of a workspace that exists when the version on disk is expect, keeping
// the version high-water mark. sync_not_found when there is none, sync_conflict when it moved on.
func (s *syncStore) del(workspace string, expect int64) (current int64, err error) {
	p, err := s.path(workspace)
	if err != nil {
		return 0, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.check(workspace); err != nil {
		return 0, err
	}
	b, err := s.read(p, workspace)
	if err != nil {
		return 0, err
	}
	if b.Version != expect {
		return b.Version, SyncConflict{Current: b.Version}
	}
	if err := os.Remove(p); err != nil {
		return 0, internal("remove sync blob of %s: %v", workspace, err)
	}
	syncDir(s.dir)
	return 0, nil
}

// remove deletes everything kept for the workspace (blob and version mark) and reports whether
// there was a blob. It is for a workspace that is going away.
func (s *syncStore) remove(workspace string) (bool, error) {
	p, err := s.path(workspace)
	if err != nil {
		return false, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_ = os.Remove(p + ".ver")
	if err := os.Remove(p); err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	syncDir(s.dir)
	return true, nil
}

// removeTemporaries deletes the temporary files a crash left in the directory.
func (s *syncStore) removeTemporaries() {
	s.mu.Lock()
	defer s.mu.Unlock()
	tmp, _ := filepath.Glob(filepath.Join(s.dir, "sync-*.tmp"))
	for _, f := range tmp {
		_ = os.Remove(f)
	}
}

// list returns the workspace ids that have a blob file.
func (s *syncStore) list() []string {
	entries, _ := os.ReadDir(s.dir)
	var out []string
	for _, e := range entries {
		name := strings.TrimSuffix(e.Name(), ".ver")
		if id, ok := strings.CutSuffix(name, ".blob"); ok && idPattern.MatchString(id) && id[0] == 'w' {
			out = append(out, id)
		}
	}
	return slices.Compact(out)
}

// SyncConflict is the error of a write whose precondition no longer holds.
type SyncConflict struct{ Current int64 }

// Error names the current version.
func (c SyncConflict) Error() string {
	return fmt.Sprintf("the sync blob is at version %d; read it, merge and write again", c.Current)
}

// writeFileDurable writes data to path with mode 0600 through a temporary file in the same
// directory, an fsync and a rename, then syncs the directory.
func writeFileDurable(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), "sync-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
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
	if err := os.Rename(tmp.Name(), path); err != nil {
		return err
	}
	syncDir(filepath.Dir(path))
	return nil
}

func syncDir(dir string) {
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
}
