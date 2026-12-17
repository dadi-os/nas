package web

import "time"

// The ladder has three tiers below a viewer's ceiling. A step costs an encoder restart, so it
// moves slowly up and quickly down.
const (
	ladderTiers = 3
	// ladderFit is the share of the bandwidth estimate a tier's bitrate may use.
	ladderFit = 0.9
	// ladderHeadroom is how far above the next tier's bitrate the estimate must sit to step up.
	ladderHeadroom = 1.3
	// ladderDownHold is the least time between a change and a step down, ladderUpHold the time
	// the estimate must stay high before a step up.
	ladderDownHold = time.Second
	ladderUpHold   = 6 * time.Second
	ladderGap      = 3 * time.Second
)

// ladder maps a bandwidth estimate to one of three bitrate and width tiers of a viewer's ceiling:
// the whole ceiling, half the bitrate at three quarters of the width, a quarter at half.
type ladder struct {
	ceil    StreamParams
	tier    int
	changed time.Time
	upSince time.Time
}

func newLadder(ceil StreamParams, now time.Time) *ladder {
	return &ladder{ceil: ceil, changed: now}
}

// params are the stream parameters of tier t.
func (l *ladder) params(t int) StreamParams {
	kbps := [ladderTiers]int{l.ceil.Kbps, l.ceil.Kbps / 2, l.ceil.Kbps / 4}
	width := [ladderTiers]int{l.ceil.Width, l.ceil.Width * 3 / 4, l.ceil.Width / 2}
	return StreamParams{FPS: l.ceil.FPS, Width: max(width[t], StreamMinWidth), Kbps: max(kbps[t], StreamMinKbps)}
}

func (l *ladder) fits(t, estimateKbps int) bool {
	return float64(l.params(t).Kbps) <= float64(estimateKbps)*ladderFit
}

// observe takes the latest estimate in kbit/s and reports the tier to run at and whether it
// changed. It steps down at once, to the best tier the estimate carries, when the current one
// no longer fits, and up one tier when the estimate has stayed well above the next tier's
// bitrate for ladderUpHold.
func (l *ladder) observe(estimateKbps int, now time.Time) (tier int, changed bool) {
	if !l.fits(l.tier, estimateKbps) && l.tier < ladderTiers-1 {
		l.upSince = time.Time{}
		if now.Sub(l.changed) < ladderDownHold {
			return l.tier, false
		}
		next := l.tier + 1
		for next < ladderTiers-1 && !l.fits(next, estimateKbps) {
			next++
		}
		return l.move(next, now), true
	}
	if l.tier > 0 && float64(estimateKbps) >= float64(l.params(l.tier-1).Kbps)*ladderHeadroom {
		if l.upSince.IsZero() {
			l.upSince = now
		}
		if now.Sub(l.upSince) >= ladderUpHold && now.Sub(l.changed) >= ladderGap {
			l.upSince = time.Time{}
			return l.move(l.tier-1, now), true
		}
		return l.tier, false
	}
	l.upSince = time.Time{}
	return l.tier, false
}

func (l *ladder) move(tier int, now time.Time) int {
	l.tier, l.changed = tier, now
	return tier
}
