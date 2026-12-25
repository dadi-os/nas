//go:build linux

package main

import (
	"encoding/binary"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"sync"
	"syscall"
)

// inotifyNames is every change of a name in a watched folder, and no change of a file's contents.
const inotifyNames = syscall.IN_CREATE | syscall.IN_DELETE | syscall.IN_MOVED_FROM | syscall.IN_MOVED_TO | syscall.IN_ONLYDIR | syscall.IN_DONT_FOLLOW

// inotifyWatch is a findWatch on one inotify instance.
type inotifyWatch struct {
	file *os.File
	out  chan findEvent
	done chan struct{}

	mu sync.Mutex
	// fd is -1 once closed.
	fd      int
	handles map[int]struct{}
	// limit is how many folders may be watched: three quarters of fs.inotify.max_user_watches,
	// which the git watchers and the rest of the box share.
	limit int
}

// newFindWatch opens the folder watch the file name index follows the disk with.
func newFindWatch() (findWatch, error) {
	raw, err := os.ReadFile("/proc/sys/fs/inotify/max_user_watches")
	if err != nil {
		return nil, err
	}
	most, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil {
		return nil, fmt.Errorf("max_user_watches: %w", err)
	}
	fd, err := syscall.InotifyInit1(syscall.IN_CLOEXEC | syscall.IN_NONBLOCK)
	if err != nil {
		return nil, os.NewSyscallError("inotify_init1", err)
	}
	w := &inotifyWatch{file: os.NewFile(uintptr(fd), "inotify"), out: make(chan findEvent, 256), done: make(chan struct{}), fd: fd, handles: map[int]struct{}{}, limit: most / 4 * 3}
	go w.read()
	return w, nil
}

func (w *inotifyWatch) add(path string) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.fd < 0 {
		return 0, os.ErrClosed
	}
	if len(w.handles) >= w.limit {
		return 0, errWatchLimit
	}
	handle, err := syscall.InotifyAddWatch(w.fd, path, inotifyNames)
	if err == syscall.ENOSPC {
		return 0, errWatchLimit
	}
	if err != nil {
		return 0, &os.PathError{Op: "inotify_add_watch", Path: path, Err: err}
	}
	w.handles[handle] = struct{}{}
	return handle, nil
}

// remove stops watching handle. A folder that was deleted has lost its watch already.
func (w *inotifyWatch) remove(handle int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	delete(w.handles, handle)
	if w.fd < 0 {
		return
	}
	if _, err := syscall.InotifyRmWatch(w.fd, uint32(handle)); err != nil && err != syscall.EINVAL {
		slog.Warn("folder watch not removed", "code", LogFindFolderUnread, "err", err)
	}
}

func (w *inotifyWatch) events() <-chan findEvent { return w.out }

func (w *inotifyWatch) close() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.fd < 0 {
		return
	}
	w.fd = -1
	close(w.done)
	w.file.Close()
}

// read turns the kernel's records into events until the instance closes. While nobody takes them
// they wait in the kernel's queue, which says so when it overflows.
func (w *inotifyWatch) read() {
	defer close(w.out)
	buf := make([]byte, 64<<10)
	for {
		n, err := w.file.Read(buf)
		if err != nil {
			return
		}
		for rest := buf[:n]; len(rest) >= syscall.SizeofInotifyEvent; {
			mask := binary.NativeEndian.Uint32(rest[4:])
			size := syscall.SizeofInotifyEvent + int(binary.NativeEndian.Uint32(rest[12:]))
			ev := findEvent{
				handle: int(int32(binary.NativeEndian.Uint32(rest))),
				name:   strings.TrimRight(string(rest[syscall.SizeofInotifyEvent:size]), "\x00"),
				lost:   mask&syscall.IN_Q_OVERFLOW != 0,
			}
			rest = rest[size:]
			if ev.name == "" && !ev.lost {
				continue
			}
			select {
			case w.out <- ev:
			case <-w.done:
				return
			}
		}
	}
}
