package web

import (
	"bytes"
	"time"
)

// auSettle is how long the encoder's output must be quiet before the bytes since the last
// access unit delimiter count as a whole picture. The next delimiter normally ends a picture,
// but a page that has stopped changing sends none for seconds.
const auSettle = 4 * time.Millisecond

// H.264 NAL unit types the stream cares about.
const (
	nalSlice = 1
	nalIDR   = 5
	nalSPS   = 7
	nalPPS   = 8
	nalAUD   = 9
)

var (
	startCode4 = []byte{0, 0, 0, 1}
	audPrefix  = []byte{0, 0, 1, nalAUD}
)

// accessUnit is one encoded picture in Annex B, an access unit delimiter first (serveStream moves
// it to the end). A keyframe
// always carries its SPS and PPS in band.
type accessUnit struct {
	data []byte
	key  bool
	// at is when its first byte left the encoder.
	at time.Time
}

// auAssembler cuts the encoder's byte stream into access units. It remembers the latest SPS and
// PPS and adds them to a keyframe that arrives without, so a viewer that joins on any keyframe
// can decode.
type auAssembler struct {
	buf      []byte
	started  time.Time
	sps, pps []byte
}

// feed adds bytes read at now and returns the pictures that a following delimiter completed.
func (a *auAssembler) feed(data []byte, now time.Time) []accessUnit {
	if len(a.buf) == 0 {
		a.started = now
	}
	from := max(len(a.buf)-len(audPrefix)+1, 1)
	a.buf = append(a.buf, data...)
	var out []accessUnit
	for {
		at := bytes.Index(a.buf[from:], audPrefix)
		if at < 0 {
			return out
		}
		idx := from + at
		cut := idx
		if a.buf[cut-1] == 0 {
			cut--
		}
		if cut > 0 {
			out = append(out, a.unit(a.buf[:cut], a.started))
			a.buf = append([]byte{}, a.buf[cut:]...)
			a.started = now
		}
		from = idx - cut + len(audPrefix)
	}
}

// settle returns the buffered picture once the encoder has been quiet for auSettle, or nothing
// while it holds no picture data yet.
func (a *auAssembler) settle() []accessUnit {
	if !hasPicture(a.buf) {
		return nil
	}
	u := a.unit(a.buf, a.started)
	a.buf = nil
	return []accessUnit{u}
}

// pending reports whether bytes wait for the delimiter that ends them.
func (a *auAssembler) pending() bool { return len(a.buf) > 0 }

func (a *auAssembler) unit(b []byte, at time.Time) accessUnit {
	nals := nalUnits(b)
	var hasSPS, hasPPS, key bool
	for _, n := range nals {
		switch n[0] & 0x1f {
		case nalSPS:
			hasSPS, a.sps = true, append([]byte{}, n...)
		case nalPPS:
			hasPPS, a.pps = true, append([]byte{}, n...)
		case nalIDR:
			key = true
		}
	}
	if key && !(hasSPS && hasPPS) && a.sps != nil && a.pps != nil {
		var out []byte
		placed := false
		for _, n := range nals {
			if n[0]&0x1f == nalIDR && !placed {
				placed = true
				out = append(append(append(append(out, startCode4...), a.sps...), startCode4...), a.pps...)
			}
			out = append(append(out, startCode4...), n...)
		}
		return accessUnit{data: out, key: true, at: at}
	}
	return accessUnit{data: append([]byte{}, b...), key: key, at: at}
}

// nalUnits splits an Annex B buffer into its NAL units without their start codes.
func nalUnits(b []byte) [][]byte {
	var out [][]byte
	start := -1
	for i := 0; i+3 <= len(b); i++ {
		if b[i] != 0 || b[i+1] != 0 || b[i+2] != 1 {
			continue
		}
		if start >= 0 {
			end := i
			for end > start && b[end-1] == 0 {
				end--
			}
			out = append(out, b[start:end])
		}
		start = i + 3
		i += 2
	}
	if start >= 0 && start < len(b) {
		out = append(out, b[start:])
	}
	return out
}

// trailingAUD is the access unit delimiter a viewer's stream ends each picture with.
var trailingAUD = []byte{0, 0, 0, 1, nalAUD, 0xf0}

// delimitAfter moves an access unit's leading delimiter to its end, so a viewer reading the
// bytes over a network knows the picture is whole the moment its last byte arrives: an AUD is
// always two bytes, so it is complete without waiting for the next start code, where a delimiter
// in front would leave the picture open until the next one is encoded.
func delimitAfter(b []byte) []byte {
	for _, sc := range [][]byte{startCode4, audPrefix[:3]} {
		if len(b) >= len(sc)+2 && bytes.HasPrefix(b, sc) && b[len(sc)]&0x1f == nalAUD {
			b = b[len(sc)+2:]
			break
		}
	}
	return append(append(make([]byte, 0, len(b)+len(trailingAUD)), b...), trailingAUD...)
}

func hasPicture(b []byte) bool {
	for _, n := range nalUnits(b) {
		if t := n[0] & 0x1f; t == nalSlice || t == nalIDR {
			return true
		}
	}
	return false
}
