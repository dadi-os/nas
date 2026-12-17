package web

import (
	"encoding/binary"
	"errors"
)

// Media paths of an RTC session: video carries the picture as an RTP H.264 track for the
// browser's own decoder, datachannel as access units on the unreliable video channel for the
// client's WebCodecs decoder.
const (
	PathVideo       = "video"
	PathDataChannel = "datachannel"
)

// RTCOfferRequest is the body of POST /web/tabs/{id}/rtc/offer. Path is video (the default) or
// datachannel and picks how media travels. KbpsMax, FpsMax and WidthMax are the viewer's
// ceilings, in kbit/s, frames per second and pixels; absent they are the RTC defaults, and a
// value outside the server's range is brought into it.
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
// move (unreliable, client to server) and meta (reliable, server to client), and for the
// datachannel path video (ordered, maxRetransmits 0, server to client). Limits are the ceilings
// the session runs under after the server brought the offer's into its range.
type RTCOfferResponse struct {
	Session      string        `json:"session"`
	Path         string        `json:"path"`
	SDP          string        `json:"sdp"`
	ICE          ICE           `json:"ice"`
	DataChannels []DataChannel `json:"data_channels"`
	Limits       RTCLimits     `json:"limits"`
}

// RTCLimits are the ceilings of a session.
type RTCLimits struct {
	KbpsMax  int `json:"kbps_max"`
	FpsMax   int `json:"fps_max"`
	WidthMax int `json:"width_max"`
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
	// InputKeyframe asks, on the input channel of a datachannel-path session, for a keyframe
	// after the client lost part of a picture. It is not an input event.
	InputKeyframe = "keyframe"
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
	// MetaClosed is the last message of a session the server ends.
	MetaClosed = "closed"
	// MetaError answers an input message the server refused.
	MetaError = "error"
)

// Reasons a session ends, in ClosedMeta.Reason.
const (
	ClosedFrozen    = "frozen"
	ClosedCrashed   = "crashed"
	ClosedTabClosed = "tab_closed"
	ClosedTooSlow   = "too_slow"
	ClosedFailed    = "stream_failed"
	ClosedShutdown  = "server_stopped"
	// ClosedICEFailed and ClosedClient end a session without a meta message: the connection
	// is already gone.
	ClosedICEFailed = "ice_failed"
	ClosedClient    = "client_closed"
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

// ClosedMeta says why the server ended the session: the tab froze, crashed or closed, the
// client could not keep up, or the stream failed (Message has the detail).
type ClosedMeta struct {
	T       string `json:"t"`
	Reason  string `json:"reason"`
	Message string `json:"message,omitempty"`
}

// ErrorMeta says an input message was refused, by the Seq it carried when it had one.
type ErrorMeta struct {
	T       string `json:"t"`
	Seq     int64  `json:"seq"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

// KeyframeMessage is keyframe on the input channel.
type KeyframeMessage struct {
	T string `json:"t"`
}

// VideoHeader is the 18 bytes, big endian, that begin every message of the video channel. A
// picture is cut into Count messages of one Seq only when it is larger than the channel's
// message limit; Len is the whole picture's size in bytes, Ts its time in milliseconds since the
// session began, and Flags bit 0 marks a keyframe, which carries its SPS and PPS. The rest of the
// message is the Annex B payload fragment. Lost fragments lose the picture: the client asks for
// a keyframe (KeyframeMessage) when a Seq is missing or incomplete.
//
//	0      u8   version, 1
//	1      u8   flags
//	2..5   u32  seq
//	6..9   u32  ts_ms
//	10..11 u16  index
//	12..13 u16  count
//	14..17 u32  len
type VideoHeader struct {
	Flags uint8
	Seq   uint32
	TsMs  uint32
	Index uint16
	Count uint16
	Len   uint32
}

// Video channel framing.
const (
	VideoHeaderSize = 18
	videoVersion    = 1
	// VideoFlagKey marks a keyframe in VideoHeader.Flags.
	VideoFlagKey = 1
)

// videoMessages frames one access unit into messages of at most max bytes, header included.
func videoMessages(seq, tsMs uint32, key bool, au []byte, max int) [][]byte {
	room := max - VideoHeaderSize
	count := (len(au) + room - 1) / room
	if count == 0 {
		count = 1
	}
	var flags uint8
	if key {
		flags = VideoFlagKey
	}
	out := make([][]byte, 0, count)
	for i := 0; i < count; i++ {
		part := au[i*room : min(len(au), (i+1)*room)]
		msg := make([]byte, VideoHeaderSize, VideoHeaderSize+len(part))
		msg[0], msg[1] = videoVersion, flags
		binary.BigEndian.PutUint32(msg[2:], seq)
		binary.BigEndian.PutUint32(msg[6:], tsMs)
		binary.BigEndian.PutUint16(msg[10:], uint16(i))
		binary.BigEndian.PutUint16(msg[12:], uint16(count))
		binary.BigEndian.PutUint32(msg[14:], uint32(len(au)))
		out = append(out, append(msg, part...))
	}
	return out
}

// ParseVideoHeader reads the header of a video channel message and returns it with the
// payload fragment.
func ParseVideoHeader(msg []byte) (VideoHeader, []byte, error) {
	if len(msg) < VideoHeaderSize || msg[0] != videoVersion {
		return VideoHeader{}, nil, errors.New("not a video channel message")
	}
	return VideoHeader{Flags: msg[1], Seq: binary.BigEndian.Uint32(msg[2:]), TsMs: binary.BigEndian.Uint32(msg[6:]),
		Index: binary.BigEndian.Uint16(msg[10:]), Count: binary.BigEndian.Uint16(msg[12:]), Len: binary.BigEndian.Uint32(msg[14:])}, msg[VideoHeaderSize:], nil
}

// RTCSessionStats is GET /web/tabs/{id}/rtc/{session}: where the session stands and where the
// time went for its last discrete inputs, newest last.
type RTCSessionStats struct {
	Session      string        `json:"session"`
	Tab          string        `json:"tab"`
	Path         string        `json:"path"`
	State        string        `json:"state"`
	Tier         int           `json:"tier"`
	Params       StreamParams  `json:"params"`
	EstimateKbps int           `json:"estimate_kbps"`
	Pictures     int64         `json:"pictures_sent"`
	Dropped      int64         `json:"pictures_dropped"`
	Keyframes    int64         `json:"keyframes_sent"`
	Bytes        int64         `json:"bytes_sent"`
	Inputs       []InputStages `json:"inputs"`
}

// InputStages is where one input's time went on the server. ReceivedAt is the server clock in
// milliseconds when the message arrived and ClientTs the client's stamp on it; the other fields
// are milliseconds since ReceivedAt, zero for a stage the input never reached: written to
// Chromium, the first screencast frame after it, fed to the encoder, first output of the
// encoder, and the first RTP packet or video message out.
type InputStages struct {
	Seq          int64   `json:"seq"`
	T            string  `json:"t"`
	ClientTs     float64 `json:"client_ts"`
	ReceivedAt   float64 `json:"received_at"`
	DispatchedMs float64 `json:"dispatched_ms"`
	FrameMs      float64 `json:"frame_ms"`
	FedMs        float64 `json:"fed_ms"`
	EncodedMs    float64 `json:"encoded_ms"`
	OutMs        float64 `json:"out_ms"`
}
