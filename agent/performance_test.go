package main

import (
	"bytes"
	"testing"
	"time"

	"github.com/pion/rtcp"
)

func TestInputFrameScopeAndEncoding(t *testing.T) {
	var frame bytes.Buffer
	for _, tt := range []struct {
		args []string
		want string
	}{
		{[]string{"pointer", "human", "g1", "move", "1,2"}, "\x01\x00\x04move\x00\x031,2"},
		{[]string{"scroll", "human", "g1", "1,2,0,3"}, "\x02\x00\x071,2,0,3"},
		{[]string{"key", "human", "back", "0", "g1"}, "\x03\x00\x04back\x00\x010"},
		{[]string{"insert", "human", "中", "g1"}, "\x04\x00\x03中"},
		{[]string{"insert", "human", "\x00😀", "g1"}, "\x04\x00\x08\xc0\x80\xed\xa0\xbd\xed\xb8\x80"},
	} {
		if err := inputFrame(&frame, tt.args, "human", "g1"); err != nil || frame.String() != tt.want {
			t.Errorf("%s: %v, got %x want %x", tt.args[0], err, frame.Bytes(), tt.want)
		}
	}
	for _, args := range [][]string{
		{"pointer", "ai", "g1", "down", "1,2"},
		{"key", "human", "back", "0", "g0"},
		{"insert", "human", "text", "g0"},
		{"scroll", "human", "g0", "1,2,0,3"},
		{"launch-app", "human", "g1", "x"},
		{"key", "human", "back"},
	} {
		if inputFrame(&frame, args, "human", "g1") == nil {
			t.Errorf("unexpectedly accepted %v", args)
		}
	}
}

func TestAdaptiveRateHysteresis(t *testing.T) {
	c := rateController{ssrc: 7, ceiling: 2_000_000, current: 2_000_000}
	start := time.Unix(1_000, 0)
	for _, tt := range []struct {
		sec       int
		ssrc, seq uint32
		lost      uint8
		want      int
	}{
		{0, 8, 42, 80, 2_000_000}, // another source
		{1, 7, 10, 8, 2_000_000},
		{2, 7, 10, 8, 2_000_000}, // repeated report
		{3, 7, 20, 8, 1_600_000},
		{4, 7, 30, 30, 1_600_000}, // cooldown
		{5, 7, 40, 30, 1_000_000},
		{6, 7, 50, 0, 1_000_000},
		{7, 7, 60, 0, 1_000_000},
		{8, 7, 70, 0, 1_000_000},
		{9, 7, 80, 0, 1_000_000}, // recovery waits five seconds
		{10, 7, 90, 0, 1_200_000},
		{12, 7, 100, 40, 750_000},
		{14, 7, 110, 40, 500_000},
		{16, 7, 120, 40, 500_000},
	} {
		now := start.Add(time.Duration(tt.sec) * time.Second)
		got := c.target(now, rtcp.ReceptionReport{SSRC: tt.ssrc, LastSequenceNumber: tt.seq, FractionLost: tt.lost})
		if got != tt.want {
			t.Fatalf("at %ds got %d want %d", tt.sec, got, tt.want)
		}
		if got != c.current {
			c.recordChange(now, got, true)
		}
	}
}

func TestAdaptiveRateLostAcknowledgement(t *testing.T) {
	c := rateController{ssrc: 7, ceiling: 2_000_000, current: 2_000_000}
	at := time.Unix(1000, 0)
	report := func(sec int, seq uint32, lost uint8) int {
		return c.target(at.Add(time.Duration(sec)*time.Second),
			rtcp.ReceptionReport{SSRC: 7, LastSequenceNumber: seq, FractionLost: lost})
	}
	target := report(0, 10, 40)
	if target != 1_300_000 {
		t.Fatalf("initial reduction = %d", target)
	}
	c.recordChange(at, target, false)
	if report(1, 20, 40) != c.current || report(2, 20, 0) != c.current {
		t.Fatal("retry ignored cooldown or duplicate report")
	}
	if report(3, 30, 0) != target {
		t.Fatal("lost reply left the encoder and controller out of sync")
	}
	c.recordChange(at.Add(3*time.Second), target, true)
	for sec := 4; sec <= 7; sec++ {
		if report(sec, uint32(sec*10), 0) != target {
			t.Fatal("early recovery after missing reply")
		}
	}
	if report(8, 80, 0) != 1_500_000 {
		t.Fatal("rate failed to recover after reconciliation")
	}
}

func TestAdaptiveRateIdleAndCeiling(t *testing.T) {
	c := rateController{ssrc: 7, ceiling: 2_000_000, current: 1_950_000}
	for i, sec := range []int64{0, 1, 2, 15, 16, 17, 18} {
		got := c.target(time.Unix(1_000+sec, 0), rtcp.ReceptionReport{SSRC: 7, LastSequenceNumber: uint32(i + 1)})
		want := c.current
		if sec == 18 {
			want = c.ceiling
		}
		if got != want {
			t.Fatalf("at %ds got %d want %d", sec, got, want)
		}
	}
}
