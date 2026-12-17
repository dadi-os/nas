package web

// RTCOfferRequest is the body of POST /web/tabs/{id}/rtc/offer. Path is video or datachannel
// and picks how media travels; the limits are the viewer's ceilings.
type RTCOfferRequest struct {
	SDP      string   `json:"sdp"`
	KbpsMax  int      `json:"kbps_max,omitempty"`
	FpsMax   int      `json:"fps_max,omitempty"`
	WidthMax int      `json:"width_max,omitempty"`
	Codecs   []string `json:"codecs,omitempty"`
	Path     string   `json:"path,omitempty"`
}

// ICE lists the server's fixed candidates; the server is ICE-lite, so there is no trickle.
type ICE struct {
	Candidates []string `json:"candidates"`
}

// DataChannel describes one pre-negotiated channel: both sides create it with this Label and
// ID, negotiated, so neither waits for the other.
type DataChannel struct {
	Label          string `json:"label"`
	ID             int    `json:"id"`
	Ordered        bool   `json:"ordered"`
	MaxRetransmits *int   `json:"max_retransmits,omitempty"`
}

// RTCOfferResponse answers an offer. The channels are input (reliable, client to server),
// move (unreliable, client to server) and meta (reliable, server to client).
type RTCOfferResponse struct {
	Session      string        `json:"session"`
	SDP          string        `json:"sdp"`
	ICE          ICE           `json:"ice"`
	DataChannels []DataChannel `json:"data_channels"`
}

// Input message types on the input and move channels.
const (
	InputMove     = "move"
	InputDown     = "down"
	InputUp       = "up"
	InputWheel    = "wheel"
	InputKeyDown  = "key_down"
	InputKeyUp    = "key_up"
	InputText     = "text"
	InputViewport = "viewport"
	// InputComposition is an IME composition in progress; a text message commits it.
	InputComposition = "composition"
)

// PointerMessage is move (on the move channel) or down, up and wheel (on input). X and Y are
// fractions of the tab viewport, 0 to 1, and are present on every pointer message so a message
// arriving out of order between channels cannot misplace a click. Seq counts messages per
// channel; Ts is the client clock in milliseconds. Field names are the input events of Thaali's live view.
type PointerMessage struct {
	T          string  `json:"t"`
	Seq        int64   `json:"seq"`
	Ts         float64 `json:"ts"`
	X          float64 `json:"x"`
	Y          float64 `json:"y"`
	Button     string  `json:"button"`
	Buttons    int     `json:"buttons"`
	ClickCount int     `json:"click_count"`
	DeltaX     float64 `json:"delta_x"`
	DeltaY     float64 `json:"delta_y"`
	Modifiers  int     `json:"modifiers"`
}

// KeyMessage is key_down or key_up on the input channel. Text is set only for keys that type a
// character.
type KeyMessage struct {
	T         string  `json:"t"`
	Seq       int64   `json:"seq"`
	Ts        float64 `json:"ts"`
	Key       string  `json:"key"`
	Code      string  `json:"code"`
	KeyCode   int     `json:"key_code"`
	Text      string  `json:"text"`
	Modifiers int     `json:"modifiers"`
}

// TextMessage inserts text (IME commit, paste) on the input channel.
type TextMessage struct {
	T    string  `json:"t"`
	Seq  int64   `json:"seq"`
	Ts   float64 `json:"ts"`
	Text string  `json:"text"`
}

// CompositionMessage is composition on the input channel: Text is the uncommitted text of an
// input method and SelectionStart and SelectionEnd the caret within it; empty Text clears it.
type CompositionMessage struct {
	T              string  `json:"t"`
	Seq            int64   `json:"seq"`
	Ts             float64 `json:"ts"`
	Text           string  `json:"text"`
	SelectionStart int     `json:"selection_start"`
	SelectionEnd   int     `json:"selection_end"`
}

// Viewport is the size the viewer shows a tab at.
type Viewport struct {
	Width  int     `json:"width"`
	Height int     `json:"height"`
	DPR    float64 `json:"dpr"`
}

// ViewportMessage is viewport on the input channel.
type ViewportMessage struct {
	T   string  `json:"t"`
	Seq int64   `json:"seq"`
	Ts  float64 `json:"ts"`
	Viewport
}

// Meta message types on the meta channel.
const (
	MetaFrame  = "frame"
	MetaCursor = "cursor"
	MetaReady  = "ready"
)

// FrameMeta describes the frame just sent: AckSeq is the last input Seq applied, Scroll* the
// page scroll, Scale the page scale factor and ServerTs the server clock in milliseconds.
type FrameMeta struct {
	T        string   `json:"t"`
	Seq      int64    `json:"seq"`
	AckSeq   int64    `json:"ack_seq"`
	ScrollX  float64  `json:"scroll_x"`
	ScrollY  float64  `json:"scroll_y"`
	Scale    float64  `json:"scale"`
	Viewport Viewport `json:"viewport"`
	ServerTs float64  `json:"server_ts"`
}

// CursorMeta is the CSS cursor name under the pointer; cursor: url(...) values arrive as auto.
type CursorMeta struct {
	T      string `json:"t"`
	Cursor string `json:"cursor"`
}

// ReadyMeta says the tab's stream is up and input is accepted.
type ReadyMeta struct {
	T string `json:"t"`
}
