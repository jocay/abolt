package main

import (
	"testing"
	"time"
)

func TestVideoPacketizerTimestamps(t *testing.T) {
	for _, fps := range []int{30, 60, 90, 120} {
		now := time.Unix(1000, 0)
		v := newVideoPacketizerWithClock(fps, func() time.Time { return now })
		step := uint32(videoClockRate / fps)
		var previous uint32
		for i, sample := range []struct {
			advance time.Duration
			pts     int64
			want    uint32
		}{
			{0, 0, 0},
			{100 * time.Millisecond, 100_000, 9_000},               // short static screen
			{16667 * time.Microsecond, 116_667, 1_500},             // interactive 60fps step
			{16666 * time.Microsecond, 133_333, 1_500},             // interactive 60fps step
			{150 * time.Millisecond, 283_333, 13_500},              // 150ms gap
			{1100 * time.Millisecond, 1_383_333, 99_000},           // 1.1s static calculator click preserves real RTP interval
			{5000 * time.Millisecond, 6_383_333, 450_000},          // 5s static gap preserves real RTP interval
			{300 * time.Millisecond, 6_383_333, 27_000},            // cached IDR resend uses wall-clock delta (300ms)
			{0, 50_000, step},                                      // immediate encoder clock reset clamps to min frame step
			{200 * time.Millisecond, 50_000, 18_000},               // another cached IDR after 200ms wall-clock
			{33333 * time.Microsecond, 83_333, 3_000},              // back to normal PTS delta
			{100 * time.Millisecond, 70_083_333, 9_000},            // >60s outlier PTS jump falls back to wall-clock (100ms)
		} {
			now = now.Add(sample.advance)
			packets := v.packetize(sample.pts, []byte{0, 0, 0, 1, 0x65, 1})
			if len(packets) != 1 {
				t.Fatalf("expected one packet, got %d", len(packets))
			}
			ts := packets[0].Timestamp
			if got := ts - previous; i > 0 && got != sample.want {
				t.Errorf("%d FPS, frame %d: got %d ticks, want %d", fps, i, got, sample.want)
			}
			previous = ts
		}
		if v.gapResets != 4 {
			t.Errorf("%d FPS: got %d gapResets, want 4", fps, v.gapResets)
		}
		if v.maxGapUs != 5_000_000 {
			t.Errorf("%d FPS: got maxGapUs=%d, want 5000000", fps, v.maxGapUs)
		}
	}
}

func TestVideoPacketizerFragments(t *testing.T) {
	v := newVideoPacketizer(60)
	data := append([]byte{0, 0, 1, 0x65}, make([]byte, 3500)...)
	packets := v.packetize(100_000, data)
	if len(packets) < 2 {
		t.Fatal("expected fragmented access unit")
	}
	for i, packet := range packets {
		if packet.Timestamp != packets[0].Timestamp || packet.SequenceNumber != packets[0].SequenceNumber+uint16(i) ||
			packet.Marker != (i == len(packets)-1) || packet.MarshalSize() > 1200 {
			t.Errorf("incorrect RTP header or size on fragment %d", i)
		}
	}
}
