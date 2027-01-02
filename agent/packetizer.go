package main

import (
	"time"

	"github.com/pion/rtp"
	"github.com/pion/rtp/codecs"
)

const videoClockRate = 90_000
const maxRTPGapUs = 60_000_000 // Preserve true RTP elapsed time across long static intervals up to 60s.

func annexBIDR(data []byte) bool {
	for i := 2; i+1 < len(data); i++ {
		if data[i-2] == 0 && data[i-1] == 0 && data[i] == 1 && data[i+1]&31 == 5 {
			return true
		}
	}
	return false
}

// Pion applies Packetize's sample count after producing the current packets.
// Advance the clock first so a change of cadence takes effect on this frame.
// Preserving real elapsed intervals across idle screens keeps WebRTC's
// jitter estimator aligned with wall-clock arrival times.
type videoPacketizer struct {
	rtp       rtp.Packetizer
	fps       int
	minUs     int64
	havePTS   bool
	lastPTS   int64
	lastSent  time.Time
	remainder int64
	nowFn     func() time.Time
	gapResets uint64
	maxGapUs  int64
}

func newVideoPacketizer(fps int) *videoPacketizer {
	return newVideoPacketizerWithClock(fps, time.Now)
}

func newVideoPacketizerWithClock(fps int, nowFn func() time.Time) *videoPacketizer {
	if fps <= 0 {
		fps = 30
	}
	if nowFn == nil {
		nowFn = time.Now
	}
	return &videoPacketizer{
		// The STAP-A path may retain slices of parameter sets between calls.
		// Separate NAL packets own their payload, so the source buffer can be reused.
		rtp:       rtp.NewPacketizerWithOptions(1200, &codecs.H264Payloader{DisableStapA: true}, rtp.NewRandomSequencer(), videoClockRate),
		fps:       fps,
		minUs:     1_000_000 / int64(fps),
		remainder: 500_000, // Round the cumulative microsecond conversion to the nearest tick.
		nowFn:     nowFn,
	}
}

func (v *videoPacketizer) packetize(pts int64, data []byte) []*rtp.Packet {
	now := v.nowFn()
	if v.havePTS {
		var deltaUs int64
		ptsDelta := pts - v.lastPTS
		if pts > v.lastPTS && ptsDelta > 0 && ptsDelta <= maxRTPGapUs {
			deltaUs = ptsDelta
		} else {
			// A repeated cached IDR, an encoder clock reset, or an outlier gap
			// advances RTP by wall-clock elapsed time so jitter stays near zero.
			v.gapResets++
			v.remainder = 500_000
			wallUs := now.Sub(v.lastSent).Microseconds()
			if wallUs < v.minUs {
				wallUs = v.minUs
			} else if wallUs > maxRTPGapUs {
				wallUs = maxRTPGapUs
			}
			deltaUs = wallUs
		}
		if deltaUs > v.maxGapUs {
			v.maxGapUs = deltaUs
		}
		scaled := deltaUs*videoClockRate + v.remainder
		ticks := max(uint32(1), uint32(scaled/1_000_000))
		v.remainder = scaled % 1_000_000
		v.rtp.SkipSamples(ticks)
	}
	v.havePTS, v.lastPTS, v.lastSent = true, pts, now
	return v.rtp.Packetize(data, 0)
}
