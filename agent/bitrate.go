package main

import (
	"time"

	"github.com/pion/rtcp"
)

const minimumBitrate = 500_000

// RTCP fraction lost is in units of 1/256, per report interval. Ignore
// duplicate reports and avoid treating a static screen as a healthy link.
type rateController struct {
	ssrc                uint32
	ceiling, current    int
	pending             int // absolute target whose acknowledgement was lost
	seen                bool
	lastSeq             uint32
	lastReport, changed time.Time
	losses, healthy     int
}

func (c *rateController) target(now time.Time, report rtcp.ReceptionReport) int {
	return c.feedback(now, report, false)
}

func (c *rateController) feedback(now time.Time, report rtcp.ReceptionReport, pressure bool) int {
	if report.SSRC != c.ssrc {
		return c.current
	}
	if c.seen {
		if int32(report.LastSequenceNumber-c.lastSeq) <= 0 {
			return c.current
		}
		if now.Sub(c.lastReport) > 5*time.Second {
			c.losses, c.healthy = 0, 0
		}
	}
	c.seen, c.lastSeq, c.lastReport = true, report.LastSequenceNumber, now

	since := now.Sub(c.changed)
	if c.pending != 0 {
		// The encoder may have changed rate even though the reply timed out.
		// Reconcile once more before applying any relative changes.
		if since >= 2*time.Second {
			return c.pending
		}
		return c.current
	}
	switch {
	case report.FractionLost >= 8 || pressure:
		c.healthy = 0
		c.losses++
		severe := report.FractionLost >= 21
		if since >= 2*time.Second && (severe || c.losses >= 2) {
			percent := 80
			if severe {
				percent = 65
			}
			return max(minimumBitrate, (c.current*percent/100)/50_000*50_000)
		}
	case report.FractionLost <= 2:
		c.losses = 0
		c.healthy++
		if c.healthy >= 4 && since >= 5*time.Second {
			return min(c.ceiling, c.current+max(100_000, c.ceiling/10))
		}
	default:
		c.losses, c.healthy = 0, 0
	}
	return c.current
}

func (c *rateController) recordChange(now time.Time, target int, confirmed bool) {
	c.changed, c.losses, c.healthy = now, 0, 0
	if confirmed {
		c.current, c.pending = target, 0
	} else {
		c.pending = target
	}
}
