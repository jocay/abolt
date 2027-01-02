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
	bridgeQueue, packetize, send, input, waiting timingWindow
	mu                                           sync.Mutex
	slow, highRTT                                int
	lastRTT, minRTT                              int
	lastSample, blockedUntil                     time.Time
	connectedAt                                  time.Time
	connectFirstMs                               int64
	hasFirstFrame                                bool
	keyframesSent                                uint64
	rtpGapResets                                 uint64
	rtpMaxGapMs                                  int64
}

func (m *streamMetrics) markConnected(now time.Time) {
	m.mu.Lock()
	m.connectedAt = now
	m.hasFirstFrame = false
	m.connectFirstMs = 0
	m.mu.Unlock()
}

func (m *streamMetrics) sent(packetize, send time.Duration, fps int, queueUs uint32, isKey bool, gapResets uint64, maxGapMs int64) {
	m.bridgeQueue.add(time.Duration(queueUs) * time.Microsecond)
	m.packetize.add(packetize)
	m.send.add(send)
	m.mu.Lock()
	defer m.mu.Unlock()
	if isKey {
		m.keyframesSent++
	}
	if !m.hasFirstFrame && !m.connectedAt.IsZero() {
		m.hasFirstFrame = true
		m.connectFirstMs = max(int64(0), time.Since(m.connectedAt).Milliseconds())
	}
	m.rtpGapResets = gapResets
	m.rtpMaxGapMs = maxGapMs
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
		"read_only": p.readOnly, "bridge_queue": m.bridgeQueue.snapshot(),
		"packetize": m.packetize.snapshot(), "send": m.send.snapshot(), "input": m.input.snapshot(),
		"input_queue": m.waiting.snapshot(), "congested": m.congested(time.Now()),
		"input_connections": p.input.connections.Load(), "confirmed": p.input.confirmed.Load(),
		"fallbacks": p.input.fallbacks.Load(),
	}
	m.mu.Lock()
	if time.Since(m.lastSample) < 10*time.Second {
		out["rtt_ms"] = m.lastRTT
	}
	if m.hasFirstFrame {
		out["connect_first_frame_ms"] = m.connectFirstMs
	}
	out["keyframes_sent"] = m.keyframesSent
	out["rtp_gap_resets"] = m.rtpGapResets
	out["rtp_max_gap_ms"] = m.rtpMaxGapMs
	m.mu.Unlock()
	return out
}

type diagnosticsArgs struct {
	WorkspaceArgs
	Verbose bool `json:"verbose,omitempty" jsonschema:"Include Go process metrics and the timing window description (default false)"`
}

func (s *console) diagnosticsTool(ctx context.Context, in diagnosticsArgs) (*mcp.CallToolResult, error) {
	ws := in.target()
	data, err := s.bridge.call(ctx, "status", ws)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return mcpText(map[string]any{
			"workspace_id": ws, "bridge_reachable": false,
			"can_act": false, "can_act_reason": "bridge_unreachable",
			"unavailable_reasons": []string{"bridge_unreachable"},
			"hints":               []string{"bridge_unreachable"},
			"hint":                "Check the local bridge and module service. Do not replay pending actions.",
		})
	}
	return s.diagnosticsReport(ws, data, in.Verbose)
}

func (s *console) diagnosticsReport(ws string, data []byte, verbose bool) (*mcp.CallToolResult, error) {
	var report struct {
		Workspace           string            `json:"workspace_id"`
		Bridge              string            `json:"bridge_version"`
		Geometry            string            `json:"geometry_id"`
		User                int               `json:"user_id"`
		Unlocked            bool              `json:"credential_storage_unlocked"`
		Keyguard            bool              `json:"keyguard_locked"`
		Locked              bool              `json:"device_locked"`
		Access              bool              `json:"workspace_access"`
		Interactive         *bool             `json:"interactive,omitempty"`
		DisplayValid        *bool             `json:"display_valid,omitempty"`
		VirtualDisplayState *int              `json:"virtual_display_state,omitempty"`
		DisplayActive       *bool             `json:"display_active,omitempty"`
		BridgeActionable    *bool             `json:"actionable,omitempty"`
		BridgeReason        string            `json:"unavailable_reason,omitempty"`
		Mode                string            `json:"capture_mode"`
		LiveReadOnly        bool              `json:"live_read_only,omitempty"`
		Top                 *string           `json:"visible_top_activity"`
		ScreenState         string            `json:"screen_state,omitempty"`
		Panel               string            `json:"startup_black"`
		Unattended          *unattendedStatus `json:"unattended,omitempty"`
		Age                 *int64            `json:"frame_age_ms"`
		Video               map[string]any    `json:"video"`
		Health              map[string]any    `json:"health,omitempty"`
	}
	if json.Unmarshal(data, &report) != nil || report.Workspace != ws {
		return nil, errors.New("invalid workspace diagnostics")
	}
	delete(report.Video, "last_error")
	s.mu.Lock()
	owner := s.owner(ws)
	mode := owner.Mode
	help := owner.Help != ""
	p := s.stream
	if p != nil && (p.workspace != ws || !s.owns(p.streamRef) || p.source.ID != report.Geometry) {
		p = nil
	}
	s.mu.Unlock()
	readiness := evaluateReadiness(readinessInput{
		UserID:              report.User,
		CredentialUnlocked:  report.Unlocked,
		DeviceLocked:        report.Locked,
		KeyguardLocked:      report.Keyguard,
		WorkspaceAccess:     report.Access,
		Interactive:         report.Interactive,
		DisplayValid:        report.DisplayValid,
		VirtualDisplayState: report.VirtualDisplayState,
		BridgeActionable:    report.BridgeActionable,
		BridgeReason:        report.BridgeReason,
		ControlMode:         mode,
		HelpRequested:       help,
	})
	hints := append([]string{}, readiness.Hints...)
	if report.Access && report.Top == nil {
		hints = append(hints, "workspace_idle_no_foreground_app")
	}
	if report.LiveReadOnly {
		hints = append(hints, "web_spectator_live_watching")
	}
	if (readiness.Reason == "device_asleep" || readiness.Reason == "display_inactive") &&
		report.Unattended != nil && report.Unattended.Enabled && report.Access && mode == "managed" && !help {
		hints = append(hints, "unattended_standby_will_wake_on_task")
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
	if temp, ok := report.Health["battery_temp_c"].(float64); ok && temp >= 45.0 {
		hints = append(hints, "battery_temperature_high")
	}
	resp := map[string]any{
		"bridge_reachable": true, "workspace_id": ws, "control_mode": mode,
		"can_act":   readiness.CanAct,
		"workspace": report, "transport": transport, "hints": hints,
	}
	if verbose {
		samples := []metrics.Sample{{Name: "/gc/cycles/total:gc-cycles"}, {Name: "/memory/classes/heap/objects:bytes"}, {Name: "/gc/heap/allocs:bytes"}}
		metrics.Read(samples)
		runtime := map[string]uint64{}
		for _, sample := range samples {
			if sample.Value.Kind() == metrics.KindUint64 {
				runtime[sample.Name] = sample.Value.Uint64()
			}
		}
		resp["process"] = runtime
		resp["timing_window"] = "up to 128 most recent operations per stage, in microseconds, not end-to-end"
	}
	if readiness.Reason != "" {
		resp["can_act_reason"] = readiness.Reason
		resp["unavailable_reasons"] = readiness.Reasons
	}
	return mcpText(resp)
}
