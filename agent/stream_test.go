//go:build linux

package main

import "testing"

func TestVideoPacketizerTimestamps(t *testing.T) {
	for _, fps := range []int{30, 60} {
		v := newVideoPacketizer(fps)
		step := uint32(videoClockRate / fps)
		var previous uint32
		for i, sample := range []struct {
			pts  int64
			want uint32
		}{
			{0, 0},
			{100_000, 9_000}, // static screen
			{116_667, 1_500}, // the first interactive frame must already use the new cadence
			{133_333, 1_500},
			{283_333, 13_500},
			{283_333, step}, // cached IDR
			{50_000, step},  // encoder clock reset
			{200_001, step}, // long pause
			{233_334, 3_000},
		} {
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
