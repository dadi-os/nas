package web

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/gorilla/websocket"
)

// fakeChromium speaks enough DevTools to drive the hub, lifecycle and governor without a
// browser: targets, flattened sessions, navigation history, dialogs and auto-attach.
type fakeChromium struct {
	t      *testing.T
	srv    *httptest.Server
	mu     sync.Mutex
	ws     *websocket.Conn
	wmu    sync.Mutex
	nextID int
	// targets is every page by id; order is creation order.
	targets map[string]*fakeTarget
	calls   []fakeCall
	auto    bool
	// beforeUnload makes Page.close on these targets raise a beforeunload dialog.
	beforeUnload map[string]bool
	// failMethods fails these commands with a protocol error.
	failMethods map[string]bool
	// hangClose makes Target.closeTarget never answer.
	hangClose bool
	// dialogOnPress makes a mouse press raise a dialog of this type and never be answered, as a
	// page does whose click handler calls alert: Chromium answers the command only after the
	// dialog closes.
	dialogOnPress string
	// metrics is each page's emulated size, as Emulation.setDeviceMetricsOverride last set it;
	// a page without one is 1920x1080.
	metrics map[string][2]float64
	// cookies is what Storage.getCookies answers.
	cookies []map[string]any
	dialog  map[string]string
	closing map[string]bool
	// frameJPEG, when set, is what a started screencast sends first and what a screenshot returns.
	frameJPEG []byte
	nextFrame int
	// iconBytes is what Network.loadNetworkResource serves by URL; iconStatus overrides the HTTP
	// status of a URL, and iconNetErrors fails that many loads with a network error first.
	iconBytes     map[string][]byte
	iconStatus    map[string]int
	iconNetErrors int
	iconLoads     []string
	// declaredIcon is the icon the page's link element names; the zero value is the default.
	// innerScrolls is what the page's scrolled containers read as.
	innerScrolls   []map[string]any
	declaredIcon   string
	noDeclaredIcon bool
	iconStreams    map[string][]byte
	// children are the sessions of frames in other processes that answer any command.
	children map[string]bool
}

type fakeTarget struct {
	id, sid, opener string
	url, title      string
	history         []string
	index           int
	// resumed and held model Chromium's hold on a page opened by another page: it answers no
	// command until Runtime.runIfWaitingForDebugger, then answers the ones sent meanwhile in order.
	resumed bool
	held    []cdpMessage
}

type fakeCall struct {
	Session, Method string
	Params          json.RawMessage
}

func newFakeChromium(t *testing.T) *fakeChromium {
	f := &fakeChromium{t: t, targets: map[string]*fakeTarget{}, beforeUnload: map[string]bool{},
		failMethods: map[string]bool{}, iconBytes: map[string][]byte{"https://icons.example/favicon.ico": tinyPNG},
		iconStatus: map[string]int{}, iconStreams: map[string][]byte{}, dialog: map[string]string{}, closing: map[string]bool{}}
	mux := http.NewServeMux()
	up := websocket.Upgrader{}
	mux.HandleFunc("/json/version", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{"webSocketDebuggerUrl": "ws" + strings.TrimPrefix(f.srv.URL, "http") + "/devtools/browser/fake"})
	})
	mux.HandleFunc("/devtools/browser/fake", func(w http.ResponseWriter, r *http.Request) {
		ws, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		f.mu.Lock()
		f.ws = ws
		f.mu.Unlock()
		for {
			var msg cdpMessage
			if err := ws.ReadJSON(&msg); err != nil {
				return
			}
			f.record(msg)
			go f.handle(msg)
		}
	})
	f.srv = httptest.NewServer(mux)
	return f
}

func (f *fakeChromium) url() string {
	return "ws" + strings.TrimPrefix(f.srv.URL, "http") + "/devtools/browser/fake"
}

// kill ends the browser: the websocket drops and the server stops.
func (f *fakeChromium) kill() {
	f.mu.Lock()
	ws := f.ws
	f.mu.Unlock()
	if ws != nil {
		_ = ws.Close()
	}
	f.srv.CloseClientConnections()
	f.srv.Close()
}

func (f *fakeChromium) write(v any) {
	f.wmu.Lock()
	defer f.wmu.Unlock()
	f.mu.Lock()
	ws := f.ws
	f.mu.Unlock()
	if ws != nil {
		_ = ws.WriteJSON(v)
	}
}

func (f *fakeChromium) event(sid, method string, params any) {
	f.write(map[string]any{"sessionId": sid, "method": method, "params": params})
}

func (f *fakeChromium) reply(id int64, sid string, result any, errMsg string) {
	m := map[string]any{"id": id}
	if sid != "" {
		m["sessionId"] = sid
	}
	if errMsg != "" {
		m["error"] = map[string]any{"code": -32000, "message": errMsg}
	} else {
		m["result"] = result
	}
	f.write(m)
}

func (f *fakeChromium) info(tg *fakeTarget) map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.infoLocked(tg)
}

func (f *fakeChromium) infoLocked(tg *fakeTarget) map[string]any {
	return map[string]any{"targetId": tg.id, "type": "page", "url": tg.url, "title": tg.title, "openerId": tg.opener}
}

func (f *fakeChromium) newTarget(url, opener string) *fakeTarget {
	f.mu.Lock()
	f.nextID++
	n := f.nextID
	tg := &fakeTarget{id: fmt.Sprintf("TARGET%d", n), sid: fmt.Sprintf("SESSION%d", n), url: url, title: url, opener: opener, history: []string{url}}
	f.targets[tg.id] = tg
	auto := f.auto
	f.mu.Unlock()
	f.event("", "Target.targetCreated", map[string]any{"targetInfo": f.info(tg)})
	if auto {
		f.event("", "Target.attachedToTarget", map[string]any{"sessionId": tg.sid, "targetInfo": f.info(tg), "waitingForDebugger": true})
	}
	return tg
}

// openPopup makes the page opener open a window, as window.open does.
func (f *fakeChromium) openPopup(opener, url string) string { return f.newTarget(url, opener).id }

func (f *fakeChromium) destroy(id string) {
	f.mu.Lock()
	delete(f.targets, id)
	f.mu.Unlock()
	f.event("", "Target.targetDestroyed", map[string]any{"targetId": id})
}

func (f *fakeChromium) pages() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.targets)
}

func (f *fakeChromium) targetBySession(sid string) *fakeTarget {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, tg := range f.targets {
		if tg.sid == sid {
			return tg
		}
	}
	return nil
}

func (f *fakeChromium) allCalls() []fakeCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]fakeCall{}, f.calls...)
}

// called returns the calls to method, in order.
func (f *fakeChromium) called(method string) []fakeCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []fakeCall
	for _, c := range f.calls {
		if c.Method == method {
			out = append(out, c)
		}
	}
	return out
}

func (f *fakeChromium) page(tg *fakeTarget) (url, title string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return tg.url, tg.title
}

func (f *fakeChromium) navigate(tg *fakeTarget, url string, push bool) {
	f.mu.Lock()
	if push && len(tg.history) == 1 && tg.history[0] == "about:blank" {
		tg.history[0] = url
	} else if push {
		tg.history = append(append([]string{}, tg.history[:tg.index+1]...), url)
		tg.index++
	}
	tg.url, tg.title = url, "title of "+url
	f.mu.Unlock()
	f.event(tg.sid, "Page.frameStartedLoading", map[string]any{"frameId": tg.id})
	f.event("", "Target.targetInfoChanged", map[string]any{"targetInfo": f.info(tg)})
	f.event(tg.sid, "Page.frameNavigated", map[string]any{"frame": map[string]any{"id": tg.id}})
	f.event(tg.sid, "Page.frameStoppedLoading", map[string]any{"frameId": tg.id})
}

// record notes a command in the order Chromium received it; handling then runs concurrently.
func (f *fakeChromium) record(msg cdpMessage) {
	f.mu.Lock()
	f.calls = append(f.calls, fakeCall{Session: msg.SessionID, Method: msg.Method, Params: msg.Params})
	f.mu.Unlock()
}

func (f *fakeChromium) handle(msg cdpMessage) {
	f.mu.Lock()
	fail := f.failMethods[msg.Method]
	f.mu.Unlock()
	if fail {
		f.reply(msg.ID, msg.SessionID, nil, "scripted failure of "+msg.Method)
		return
	}
	var p map[string]any
	_ = json.Unmarshal(msg.Params, &p)
	str := func(k string) string { s, _ := p[k].(string); return s }
	tg := f.targetBySession(msg.SessionID)
	f.mu.Lock()
	child := f.children[msg.SessionID]
	f.mu.Unlock()
	if child {
		f.reply(msg.ID, msg.SessionID, map[string]any{}, "")
		return
	}
	if tg != nil && tg.opener != "" {
		f.mu.Lock()
		if !tg.resumed {
			if msg.Method != "Runtime.runIfWaitingForDebugger" {
				tg.held = append(tg.held, msg)
				f.mu.Unlock()
				return
			}
			tg.resumed = true
			held := tg.held
			tg.held = nil
			f.mu.Unlock()
			for _, m := range held {
				f.handle(m)
			}
		} else {
			f.mu.Unlock()
		}
	}
	if msg.SessionID != "" && tg == nil {
		f.reply(msg.ID, msg.SessionID, nil, "Session with given id not found.")
		return
	}
	if msg.Method == "Input.dispatchMouseEvent" && p["type"] == "mousePressed" {
		f.mu.Lock()
		typ := f.dialogOnPress
		f.mu.Unlock()
		if typ != "" && tg != nil {
			f.raiseDialog(tg, typ, "clicked")
			return
		}
	}
	switch msg.Method {
	case "Storage.getCookies":
		f.mu.Lock()
		list := append([]map[string]any{}, f.cookies...)
		f.mu.Unlock()
		f.reply(msg.ID, msg.SessionID, map[string]any{"cookies": list}, "")
	case "Emulation.setDeviceMetricsOverride":
		if tg != nil {
			w, _ := p["width"].(float64)
			h, _ := p["height"].(float64)
			f.mu.Lock()
			if f.metrics == nil {
				f.metrics = map[string][2]float64{}
			}
			f.metrics[tg.id] = [2]float64{w, h}
			f.mu.Unlock()
		}
		f.reply(msg.ID, msg.SessionID, map[string]any{}, "")
	case "Page.getLayoutMetrics":
		size := [2]float64{1920, 1080}
		f.mu.Lock()
		if m, ok := f.metrics[tg.id]; ok {
			size = m
		}
		f.mu.Unlock()
		f.reply(msg.ID, msg.SessionID, map[string]any{"cssVisualViewport": map[string]any{"clientWidth": size[0], "clientHeight": size[1]}}, "")
	case "Browser.getVersion":
		f.reply(msg.ID, "", map[string]any{"product": "HeadlessChrome/159.0.8154.58",
			"userAgent": "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) HeadlessChrome/159.0.0.0 Safari/537.36"}, "")
	case "Browser.close":
		f.reply(msg.ID, "", map[string]any{}, "")
		f.mu.Lock()
		ws := f.ws
		f.mu.Unlock()
		if ws != nil {
			_ = ws.Close()
		}
	case "Target.setAutoAttach":
		f.mu.Lock()
		f.auto = true
		var existing []*fakeTarget
		for _, tg := range f.targets {
			existing = append(existing, tg)
		}
		f.mu.Unlock()
		for _, tg := range existing {
			f.event("", "Target.attachedToTarget", map[string]any{"sessionId": tg.sid, "targetInfo": f.info(tg), "waitingForDebugger": true})
		}
		f.reply(msg.ID, "", map[string]any{}, "")
	case "Target.getTargets":
		f.mu.Lock()
		var infos []map[string]any
		for _, tg := range f.targets {
			infos = append(infos, f.infoLocked(tg))
		}
		f.mu.Unlock()
		f.reply(msg.ID, "", map[string]any{"targetInfos": infos}, "")
	case "Target.setDiscoverTargets":
		f.reply(msg.ID, "", map[string]any{}, "")
	case "Target.createTarget":
		created := f.newTarget(str("url"), "")
		f.reply(msg.ID, "", map[string]any{"targetId": created.id}, "")
	case "Target.closeTarget":
		f.mu.Lock()
		hang := f.hangClose
		f.mu.Unlock()
		if hang {
			return
		}
		f.destroy(str("targetId"))
		f.reply(msg.ID, "", map[string]any{"success": true}, "")
	case "Page.navigate":
		f.reply(msg.ID, msg.SessionID, map[string]any{"frameId": tg.id}, "")
		f.navigate(tg, str("url"), true)
	case "Page.reload":
		f.reply(msg.ID, msg.SessionID, map[string]any{}, "")
		url, _ := f.page(tg)
		f.navigate(tg, url, false)
	case "Page.getNavigationHistory":
		f.mu.Lock()
		entries := make([]map[string]any, len(tg.history))
		for i, u := range tg.history {
			entries[i] = map[string]any{"id": i + 1, "url": u}
		}
		idx := tg.index
		f.mu.Unlock()
		f.reply(msg.ID, msg.SessionID, map[string]any{"currentIndex": idx, "entries": entries}, "")
	case "Page.navigateToHistoryEntry":
		f.reply(msg.ID, msg.SessionID, map[string]any{}, "")
		id := int(p["entryId"].(float64))
		f.mu.Lock()
		tg.index = id - 1
		url := tg.history[tg.index]
		f.mu.Unlock()
		f.navigate(tg, url, false)
	case "Page.captureScreenshot":
		url, _ := f.page(tg)
		shot := []byte("jpeg:" + url)
		f.mu.Lock()
		if f.frameJPEG != nil {
			shot = f.frameJPEG
		}
		f.mu.Unlock()
		f.reply(msg.ID, msg.SessionID, map[string]any{"data": base64.StdEncoding.EncodeToString(shot)}, "")
	case "Page.startScreencast":
		f.reply(msg.ID, msg.SessionID, map[string]any{}, "")
		f.mu.Lock()
		jpg := f.frameJPEG
		f.nextFrame++
		id := 1000 + f.nextFrame
		f.mu.Unlock()
		if jpg != nil {
			f.screencastFrame(tg, id, jpg)
		}
	case "Runtime.evaluate":
		expr := str("expression")
		switch {
		case strings.Contains(expr, "scrollX"):
			f.reply(msg.ID, msg.SessionID, map[string]any{"result": map[string]any{"value": []float64{10, 200}}}, "")
		case strings.Contains(expr, "createTreeWalker"):
			f.mu.Lock()
			inner := append([]map[string]any{}, f.innerScrolls...)
			f.mu.Unlock()
			f.reply(msg.ID, msg.SessionID, map[string]any{"result": map[string]any{"value": inner}}, "")
		case strings.Contains(expr, "link[rel"):
			url, title := f.page(tg)
			f.mu.Lock()
			icon := "https://icons.example/favicon.ico"
			if f.declaredIcon != "" {
				icon = f.declaredIcon
			}
			if f.noDeclaredIcon {
				icon = ""
			}
			f.mu.Unlock()
			raw, _ := json.Marshal(map[string]string{"url": url, "title": title, "icon": icon})
			f.reply(msg.ID, msg.SessionID, map[string]any{"result": map[string]any{"value": string(raw)}}, "")
		default:
			f.reply(msg.ID, msg.SessionID, map[string]any{"result": map[string]any{}}, "")
		}
	case "Page.getFrameTree":
		f.reply(msg.ID, msg.SessionID, map[string]any{"frameTree": map[string]any{"frame": map[string]any{"id": "frame-" + tg.id}}}, "")
	case "Network.loadNetworkResource":
		f.loadResource(msg, str("url"))
	case "IO.read":
		f.mu.Lock()
		data := f.iconStreams[str("handle")]
		delete(f.iconStreams, str("handle"))
		f.mu.Unlock()
		f.reply(msg.ID, msg.SessionID, map[string]any{"data": base64.StdEncoding.EncodeToString(data), "base64Encoded": true, "eof": true}, "")
	case "Page.close":
		f.reply(msg.ID, msg.SessionID, map[string]any{}, "")
		_ = tg
		f.mu.Lock()
		raise := f.beforeUnload[tg.id]
		if raise {
			f.dialog[tg.id] = "beforeunload"
			f.closing[tg.id] = true
		}
		f.mu.Unlock()
		if raise {
			f.event(tg.sid, "Page.javascriptDialogOpening", map[string]any{"type": "beforeunload", "message": "Leave site?"})
		} else {
			f.destroy(tg.id)
		}
	case "Page.handleJavaScriptDialog":
		f.mu.Lock()
		_, open := f.dialog[tg.id]
		kind := f.dialog[tg.id]
		delete(f.dialog, tg.id)
		closing := f.closing[tg.id]
		f.mu.Unlock()
		if !open {
			f.reply(msg.ID, msg.SessionID, nil, "No dialog is showing")
			return
		}
		f.reply(msg.ID, msg.SessionID, map[string]any{}, "")
		f.event(tg.sid, "Page.javascriptDialogClosed", map[string]any{"result": p["accept"], "userInput": str("promptText")})
		if kind == "beforeunload" && closing && p["accept"] == true {
			f.destroy(tg.id)
		}
	default:
		f.reply(msg.ID, msg.SessionID, map[string]any{}, "")
	}
}

// raiseDialog opens an alert-style dialog on a page.
func (f *fakeChromium) raiseDialog(tg *fakeTarget, typ, message string) {
	f.mu.Lock()
	f.dialog[tg.id] = typ
	f.mu.Unlock()
	f.event(tg.sid, "Page.javascriptDialogOpening", map[string]any{"type": typ, "message": message, "defaultPrompt": "dflt"})
}

// fakeProcesses starts a fakeChromium per workspace and records the order of what happens.
type fakeProcesses struct {
	t       *testing.T
	mu      sync.Mutex
	running map[string]*fakeChromium
	started map[string]int
	stopErr map[string]error
	failure error
	order   *orderLog
}

type orderLog struct {
	mu     sync.Mutex
	events []string
}

func (o *orderLog) add(e string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.events = append(o.events, e)
}

func (o *orderLog) list() []string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]string{}, o.events...)
}

func newFakeProcesses(t *testing.T, order *orderLog) *fakeProcesses {
	return &fakeProcesses{t: t, running: map[string]*fakeChromium{}, started: map[string]int{}, stopErr: map[string]error{}, order: order}
}

func (p *fakeProcesses) Start(_ context.Context, ws, _ string) (Process, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.failure != nil {
		return Process{}, p.failure
	}
	if f := p.running[ws]; f != nil {
		return Process{Workspace: ws, CDPURL: f.url()}, nil
	}
	f := newFakeChromium(p.t)
	f.newTarget("about:blank", "")
	p.running[ws] = f
	p.started[ws]++
	p.order.add("start " + ws)
	return Process{Workspace: ws, Slot: 10, Port: 9410, CDPURL: f.url()}, nil
}

func (p *fakeProcesses) Stop(ws string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := p.stopErr[ws]; err != nil {
		return err
	}
	f := p.running[ws]
	delete(p.running, ws)
	if f != nil {
		p.order.add("stop " + ws)
		f.kill()
	}
	return nil
}

func (p *fakeProcesses) killAll() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for ws, f := range p.running {
		delete(p.running, ws)
		f.kill()
	}
}

func (p *fakeProcesses) Alive(ws string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.running[ws] != nil
}

func (p *fakeProcesses) Running() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []string
	for ws := range p.running {
		out = append(out, ws)
	}
	return out
}

func (p *fakeProcesses) chromium(ws string) *fakeChromium {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.running[ws]
}

// fakeMemory reports the browsers slice as the fake processes would fill it.
type fakeMemory struct {
	procs *fakeProcesses
	limit int64
	extra int64
}

func (m *fakeMemory) Read() (MemoryUsage, error) {
	cur := m.extra
	for _, ws := range m.procs.Running() {
		if f := m.procs.chromium(ws); f != nil {
			cur += profileBase + int64(f.pages())*tabReserve
		}
	}
	return MemoryUsage{Current: cur, Limit: m.limit, Unlimited: m.limit == 0}, nil
}

// tinyPNG is a valid 1x1 png.
var tinyPNG, _ = base64.StdEncoding.DecodeString("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNkYPhfDwAChwGA60e6kgAAAABJRU5ErkJggg==")

func (f *fakeChromium) loadResource(msg cdpMessage, url string) {
	f.mu.Lock()
	f.iconLoads = append(f.iconLoads, url)
	res := map[string]any{"success": true, "httpStatusCode": 200, "stream": "stream-" + fmt.Sprint(len(f.iconLoads))}
	switch data, found := f.iconBytes[url]; {
	case f.iconNetErrors > 0:
		f.iconNetErrors--
		res = map[string]any{"success": false, "netErrorName": "net::ERR_CONNECTION_RESET"}
	case f.iconStatus[url] != 0:
		res = map[string]any{"success": false, "httpStatusCode": f.iconStatus[url]}
	case !found:
		res = map[string]any{"success": false, "httpStatusCode": 404}
	default:
		f.iconStreams[res["stream"].(string)] = data
	}
	f.mu.Unlock()
	f.reply(msg.ID, msg.SessionID, map[string]any{"resource": res}, "")
}

func (f *fakeChromium) loads() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string{}, f.iconLoads...)
}
