package web

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/gorilla/websocket"
)

// Limits of a terminal stream.
const (
	// PtyDefaultCols and PtyDefaultRows are the size of a viewer that names none.
	PtyDefaultCols = 80
	PtyDefaultRows = 24
	ptyMaxDim      = 1000
	// ptyViewerBuffer is how many output chunks a viewer may fall behind by before it is dropped.
	ptyViewerBuffer = 256
	ptyMaxInput     = 64 << 10
	ptyWriteWait    = 10 * time.Second
)

// ptyMessage is a text frame from a viewer: {"type":"resize","cols":N,"rows":M}.
type ptyMessage struct {
	Type string `json:"type"`
	Cols int    `json:"cols"`
	Rows int    `json:"rows"`
}

// ptyNotice is a text frame to a viewer; Type is closed once the terminal ends.
type ptyNotice struct {
	Type   string `json:"type"`
	Reason string `json:"reason,omitempty"`
}

// ptyHub is the one connection a terminal tab holds to its tmux session, and the viewers that
// share it. A hub exists only while a viewer is attached.
type ptyHub struct {
	tab     string
	conn    TerminalConn
	viewers map[*ptyViewer]struct{}
}

type ptyViewer struct {
	frames     chan ptyFrame
	cols, rows int
}

// ptyFrame is one WebSocket message to a viewer.
type ptyFrame struct {
	text bool
	data []byte
}

var ptyUpgrader = websocket.Upgrader{ReadBufferSize: 4096, WriteBufferSize: 32 << 10}

// ServePTY upgrades the request to a WebSocket on terminal tab id. Binary frames to the client are
// the terminal's output, the first being a replay of its recent scrollback and screen; binary
// frames from the client are typed input; text frames from the client are {"type":"resize",
// "cols":N,"rows":M}. A text frame {"type":"closed"} precedes the end of a stream whose terminal
// ended. Every viewer of the tab sees the same output; the window is as large as the smallest
// viewer's. A viewer that falls behind is disconnected.
func (m *Manager) ServePTY(w http.ResponseWriter, r *http.Request, id string, cols, rows int) error {
	sh, err := m.shellOf()
	if err != nil {
		return err
	}
	d, err := m.store.Tab(id)
	if err != nil {
		return err
	}
	if d.Kind != KindTerminal {
		return Error{409, CodeTabNotTerminal, "tab " + id + " is not a terminal tab"}
	}
	if d.State == TabGone {
		return Error{409, CodeTerminalGone, "tab " + id + "'s terminal session no longer exists"}
	}
	v, hub, err := m.joinPTY(sh, d.Tab, cols, rows)
	if err != nil {
		return err
	}
	defer m.leavePTY(sh, hub, v)
	replay, err := hub.conn.Replay()
	if err != nil {
		return internal("replay terminal %s: %v", d.TerminalID, err)
	}
	ws, err := ptyUpgrader.Upgrade(w, r, nil)
	if err != nil {
		return nil
	}
	defer ws.Close()
	go m.readPTY(sh, ws, hub, v)
	if len(replay) > 0 {
		if !writeFrame(ws, websocket.BinaryMessage, replay) {
			return nil
		}
	}
	for frame := range v.frames {
		kind := websocket.BinaryMessage
		if frame.text {
			kind = websocket.TextMessage
		}
		if !writeFrame(ws, kind, frame.data) {
			return nil
		}
	}
	_ = ws.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), time.Now().Add(ptyWriteWait))
	return nil
}

func writeFrame(ws *websocket.Conn, kind int, data []byte) bool {
	_ = ws.SetWriteDeadline(time.Now().Add(ptyWriteWait))
	return ws.WriteMessage(kind, data) == nil
}

// readPTY applies a viewer's input and resizes until its socket closes, then removes the viewer.
func (m *Manager) readPTY(sh *shellState, ws *websocket.Conn, hub *ptyHub, v *ptyViewer) {
	defer m.leavePTY(sh, hub, v)
	ws.SetReadLimit(ptyMaxInput)
	for {
		kind, data, err := ws.ReadMessage()
		if err != nil {
			return
		}
		switch kind {
		case websocket.BinaryMessage:
			if err := hub.conn.Write(data); err != nil {
				slog.Warn("terminal input failed", "code", LogPtyEnded, "tab", hub.tab, "err", err)
				return
			}
			if bytes.ContainsAny(data, "\r\n") {
				m.enterPressed(sh)
			}
		case websocket.TextMessage:
			var msg ptyMessage
			if json.Unmarshal(data, &msg) != nil || msg.Type != "resize" || !validDims(msg.Cols, msg.Rows) {
				_ = ws.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseUnsupportedData, "bad text frame"), time.Now().Add(ptyWriteWait))
				return
			}
			sh.mu.Lock()
			v.cols, v.rows = msg.Cols, msg.Rows
			err := hub.resizeLocked()
			sh.mu.Unlock()
			if err != nil {
				slog.Warn("terminal resize failed", "code", LogPtyEnded, "tab", hub.tab, "err", err)
			}
		}
	}
}

func validDims(cols, rows int) bool {
	return cols >= 1 && cols <= ptyMaxDim && rows >= 1 && rows <= ptyMaxDim
}

// resizeLocked sizes the window to the smallest viewer. The shell's mutex is held.
func (h *ptyHub) resizeLocked() error {
	cols, rows := ptyMaxDim, ptyMaxDim
	for v := range h.viewers {
		cols, rows = min(cols, v.cols), min(rows, v.rows)
	}
	if len(h.viewers) == 0 {
		return nil
	}
	return h.conn.Resize(cols, rows)
}

// joinPTY adds a viewer of tab, attaching to its session when it is the first.
func (m *Manager) joinPTY(sh *shellState, tab Tab, cols, rows int) (*ptyViewer, *ptyHub, error) {
	sh.mu.Lock()
	defer sh.mu.Unlock()
	hub := sh.ptys[tab.ID]
	if hub == nil {
		conn, err := sh.terminals.Attach(tab.TerminalID, cols, rows)
		if errors.Is(err, ErrTerminalGone) {
			return nil, nil, Error{409, CodeTerminalGone, "tab " + tab.ID + "'s terminal session no longer exists"}
		}
		if err != nil {
			return nil, nil, internal("attach terminal %s: %v", tab.TerminalID, err)
		}
		hub = &ptyHub{tab: tab.ID, conn: conn, viewers: map[*ptyViewer]struct{}{}}
		sh.ptys[tab.ID] = hub
		go m.pumpPTY(sh, hub)
		slog.Info("terminal stream started", "code", LogPtyStarted, "tab", tab.ID, "terminal", tab.TerminalID)
	}
	v := &ptyViewer{frames: make(chan ptyFrame, ptyViewerBuffer), cols: cols, rows: rows}
	hub.viewers[v] = struct{}{}
	if err := hub.resizeLocked(); err != nil {
		delete(hub.viewers, v)
		if len(hub.viewers) == 0 {
			m.dropHubLocked(sh, hub)
		}
		return nil, nil, internal("resize terminal %s: %v", tab.TerminalID, err)
	}
	return v, hub, nil
}

// leavePTY removes a viewer; the last one out closes the connection. It is safe to call twice.
func (m *Manager) leavePTY(sh *shellState, hub *ptyHub, v *ptyViewer) {
	sh.mu.Lock()
	defer sh.mu.Unlock()
	if _, ok := hub.viewers[v]; !ok {
		return
	}
	delete(hub.viewers, v)
	close(v.frames)
	if len(hub.viewers) == 0 {
		m.dropHubLocked(sh, hub)
		return
	}
	if err := hub.resizeLocked(); err != nil {
		slog.Warn("terminal resize failed", "code", LogPtyEnded, "tab", hub.tab, "err", err)
	}
}

// dropHubLocked closes hub's connection and forgets it.
func (m *Manager) dropHubLocked(sh *shellState, hub *ptyHub) {
	if sh.ptys[hub.tab] == hub {
		delete(sh.ptys, hub.tab)
	}
	if err := hub.conn.Close(); err != nil {
		slog.Warn("close terminal connection failed", "code", LogPtyEnded, "tab", hub.tab, "err", err)
	}
}

// pumpPTY copies the connection's output to every viewer without ever blocking on one: a viewer
// whose buffer is full is dropped.
func (m *Manager) pumpPTY(sh *shellState, hub *ptyHub) {
	for data := range hub.conn.Output() {
		sh.mu.Lock()
		for v := range hub.viewers {
			select {
			case v.frames <- ptyFrame{data: data}:
			default:
				slog.Warn("terminal viewer too slow; dropped", "code", LogPtySlow, "tab", hub.tab)
				delete(hub.viewers, v)
				close(v.frames)
			}
		}
		if len(hub.viewers) == 0 {
			m.dropHubLocked(sh, hub)
		}
		sh.mu.Unlock()
	}
	sh.mu.Lock()
	defer sh.mu.Unlock()
	endViewersLocked(hub)
	if sh.ptys[hub.tab] == hub {
		delete(sh.ptys, hub.tab)
	}
	slog.Info("terminal stream ended", "code", LogPtyEnded, "tab", hub.tab)
}

// endViewersLocked tells every viewer of hub that its terminal ended and lets them go.
func endViewersLocked(hub *ptyHub) {
	notice, _ := json.Marshal(ptyNotice{Type: "closed", Reason: "terminal_ended"})
	for v := range hub.viewers {
		select {
		case v.frames <- ptyFrame{text: true, data: notice}:
		default:
		}
		delete(hub.viewers, v)
		close(v.frames)
	}
}

// closePTY ends the terminal stream of tab for its viewers, who are told the terminal ended, and
// closes its connection; a tab nobody watches has none. It is for a tab that stops being a terminal:
// the stream of one that is deleted ends with its session.
func (m *Manager) closePTY(sh *shellState, tab string) {
	sh.mu.Lock()
	defer sh.mu.Unlock()
	if hub := sh.ptys[tab]; hub != nil {
		endViewersLocked(hub)
		m.dropHubLocked(sh, hub)
	}
}

// PTYSize parses the cols and rows query values of a stream request.
func PTYSize(r *http.Request) (cols, rows int, err error) {
	cols, rows = PtyDefaultCols, PtyDefaultRows
	if raw := r.URL.Query().Get("cols"); raw != "" {
		if cols, err = strconv.Atoi(raw); err != nil {
			return 0, 0, invalid("cols must be 1 to %d", ptyMaxDim)
		}
	}
	if raw := r.URL.Query().Get("rows"); raw != "" {
		if rows, err = strconv.Atoi(raw); err != nil {
			return 0, 0, invalid("rows must be 1 to %d", ptyMaxDim)
		}
	}
	if !validDims(cols, rows) {
		return 0, 0, invalid("cols and rows must be 1 to %d", ptyMaxDim)
	}
	return cols, rows, nil
}
