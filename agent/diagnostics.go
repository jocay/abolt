//go:build linux

package main

import (
	"context"
	"encoding/json"
	"errors"
	"runtime/metrics"
	"slices"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Hot paths record a single integer. Sort a bounded copy only when requested.
type timingWindow struct {
	mu     sync.Mutex
	values [128]int64
	count  uint64
}

func (w *timingWindow) add(elapsed time.Duration) {
	w.mu.Lock()
	w.values[w.count%uint64(len(w.values))] = elapsed.Microseconds()
	w.count++
	w.mu.Unlock()
}

type timings struct {
	Samples int   `json:"samples"`
	P50     int64 `json:"p50_us"`
	P95     int64 `json:"p95_us"`
	P99     int64 `json:"p99_us"`
}

func (w *timingWindow) snapshot() *timings {
	w.mu.Lock()
	n := min(w.count, uint64(len(w.values)))
	values := w.values
	w.mu.Unlock()
	if n == 0 {
		return nil
	}
	slices.Sort(values[:n])
	at := func(p uint64) int64 { return values[(p*n+99)/100-1] }
	return &timings{int(n), at(50), at(95), at(99)}
}

type streamMetrics struct {
	packetize, send, input, waiting timingWindow
	mu                              sync.Mutex
	slow, highRTT                   int
	lastRTT, minRTT                 int
	lastSample, blockedUntil        time.Time
}

func (m *streamMetrics) sent(packetize, send time.Duration, fps int, queueUs uint32) {
	m.packetize.add(packetize)
	m.send.add(send)
	m.mu.Lock()
	defer m.mu.Unlock()
	if send > time.Second/time.Duration(fps) || queueUs > 35_000 {
		m.slow++
		if m.slow >= 3 {
			m.blockedUntil = time.Now().Add(3 * time.Second)
		}
	} else {
		m.slow = 0
	}
}

func (m *streamMetrics) rttSample(ms int, now time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.lastSample.IsZero() || now.Sub(m.lastSample) > 12*time.Second {
		m.minRTT, m.highRTT = ms, 0
	}
	m.minRTT = min(ms, m.minRTT)
	m.lastRTT, m.lastSample = ms, now
	if ms > max(60, m.minRTT+40) {
		m.highRTT++
	} else {
		m.highRTT = 0
	}
}

func (m *streamMetrics) congested(now time.Time) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return now.Before(m.blockedUntil) || (m.highRTT >= 2 && now.Sub(m.lastSample) < 10*time.Second)
}

func (p *stream) diagnostics() map[string]any {
	m := &p.metrics
	out := map[string]any{
		"geometry_id": p.source.ID, "connected": p.connected.Load(), "latency": p.settings.Latency,
		"packetize": m.packetize.snapshot(), "send": m.send.snapshot(), "input": m.input.snapshot(),
		"input_queue": m.waiting.snapshot(), "congested": m.congested(time.Now()),
		"input_connections": p.input.connections.Load(), "confirmed": p.input.confirmed.Load(),
		"fallbacks": p.input.fallbacks.Load(),
	}
	m.mu.Lock()
	if time.Since(m.lastSample) < 10*time.Second {
		out["rtt_ms"] = m.lastRTT
	}
	m.mu.Unlock()
	return out
}

func (s *console) diagnosticsTool(ctx context.Context, in WorkspaceArgs) (*mcp.CallToolResult, error) {
	ws := in.target()
	var report struct {
		Workspace    string         `json:"workspace_id"`
		Bridge       string         `json:"bridge_version"`
		Geometry     string         `json:"geometry_id"`
		Access       bool           `json:"workspace_access"`
		DisplayValid bool           `json:"display_valid"`
		Mode         string         `json:"capture_mode"`
		Panel        string         `json:"startup_black"`
		Age          *int64         `json:"frame_age_ms"`
		Video        map[string]any `json:"video"`
	}
	data, err := s.bridge.call(ctx, "status", ws)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return mcpText(map[string]any{"workspace_id": ws, "bridge_reachable": false,
			"hint": "Check the local bridge and module service. Do not replay pending actions."})
	}
	if json.Unmarshal(data, &report) != nil || report.Workspace != ws {
		return nil, errors.New("invalid workspace diagnostics")
	}
	delete(report.Video, "last_error")
	s.mu.Lock()
	mode := s.owner(ws).Mode
	help := s.screen(ws).help != ""
	p := s.stream
	if p != nil && (p.workspace != ws || !s.owns(p.streamRef) || p.source.ID != report.Geometry) {
		p = nil
	}
	s.mu.Unlock()
	samples := []metrics.Sample{{Name: "/gc/cycles/total:gc-cycles"}, {Name: "/memory/classes/heap/objects:bytes"}, {Name: "/gc/heap/allocs:bytes"}}
	metrics.Read(samples)
	runtime := map[string]uint64{}
	for _, sample := range samples {
		if sample.Value.Kind() == metrics.KindUint64 {
			runtime[sample.Name] = sample.Value.Uint64()
		}
	}
	hints := []string{}
	if !report.Access {
		hints = append(hints, "unlock_locally")
	}
	if !report.DisplayValid {
		hints = append(hints, "display_unavailable")
	}
	if mode != "managed" {
		hints = append(hints, "observe_only_until_handback")
	}
	if help {
		hints = append(hints, "awaiting_human")
	}
	var transport map[string]any
	if p != nil {
		transport = p.diagnostics()
		if transport["congested"] == true {
			hints = append(hints, "network_or_sender_pressure")
		}
		if p.input.fallbacks.Load() > 0 {
			hints = append(hints, "input_rpc_fallback_seen")
		}
	}
	if n, _ := report.Video["queue_drops"].(float64); n > 0 {
		hints = append(hints, "video_queue_drops_seen")
	}
	if report.Video["bitrate_rejected"] == true {
		hints = append(hints, "encoder_rejected_bitrate_change")
	}
	return mcpText(map[string]any{
		"bridge_reachable": true, "workspace_id": ws, "control_mode": mode,
		"can_act":   mode == "managed" && !help && report.Access && report.DisplayValid,
		"workspace": report, "transport": transport, "process": runtime, "hints": hints,
		"timing_window": "up to 128 most recent operations per stage, in microseconds, not end-to-end",
	})
}
