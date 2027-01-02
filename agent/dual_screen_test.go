//go:build linux

package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestIndependentScreenAdmission(t *testing.T) {
	token := strings.Repeat("e", 64)
	digest := sha256.Sum256([]byte(token))
	s := &console{screens: &workspaces{
		digest: digest[:], ai: workspaceState{revision: 1, snapshot: "a"},
		human: workspaceState{revision: 1, manual: true},
	}}
	req := &mcp.CallToolRequest{Extra: &mcp.RequestExtra{Header: make(http.Header)}}
	req.Extra.Header.Set("Authorization", "Bearer "+token)
	for _, name := range []string{"ai", "human"} {
		req.Extra.Header.Set(admissionHeader(name), "1")
	}
	called := 0
	run := func(ctx context.Context) (*mcp.CallToolResult, error) { called++; return nil, nil }
	// A long browser input must not exclude read-only MCP or AI on the other screen.
	s.screens.human.webOps.Lock()
	defer s.screens.human.webOps.Unlock()
	if _, err := s.withAI(context.Background(), req, "human", true, run); err != nil {
		t.Fatal(err)
	}
	if _, err := s.withAI(context.Background(), req, "human", false, run); !errors.Is(err, errHeld) {
		t.Fatal("manual write accepted")
	}
	if _, err := s.withAI(context.Background(), req, "ai", false, run); err != nil {
		t.Fatal(err)
	}
	if called != 2 || s.screens.ai.snapshot != "a" {
		t.Fatal("wrong screen affected")
	}
	s.screens.ai.switching = true
	s.screens.ai.revision++
	s.screens.ai.invalidate()
	if _, err := s.withAI(context.Background(), req, "human", true, run); err != nil {
		t.Fatal(err)
	}
	if _, err := s.withAI(context.Background(), req, "ai", true, run); !errors.Is(err, errHeld) {
		t.Fatal("old screen revision admitted")
	}
	if s.mayStream("ai", 2) || !s.mayStream("human", 1) {
		t.Fatal("cross-screen stream fence")
	}
}

func TestHelpIsScopedAndSurvivesRestartAsManual(t *testing.T) {
	dir := t.TempDir()
	first, err := openWorkspace(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer first.close()
	s := &console{screens: first}
	if err := first.human.persist("human", false); err != nil {
		t.Fatal(err)
	}
	first.human.manual = false
	first.ai.snapshot, first.human.snapshot = "ai-snap", "human-snap"
	if !errors.Is(s.consumeSnapshot("human", "ai-snap"), errStale) {
		t.Fatal("cross-screen snapshot accepted")
	}
	if _, err := s.helpTool(context.Background(), helpArgs{Reason: "Please complete this step."}); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(s.consumeSnapshot("ai", "ai-snap"), errHeld) || s.consumeSnapshot("human", "human-snap") != nil {
		t.Fatal("help must pause only the selected screen")
	}
	restarted, err := openWorkspace(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer restarted.close()
	if !restarted.ai.manual || restarted.human.manual || restarted.ai.help != "" {
		t.Fatal("incorrect state after restart")
	}
}

func TestWaitForHandbackWakesOnHandbackAndTimesOut(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		token := strings.Repeat("b", 64)
		digest := sha256.Sum256([]byte(token))
		s := &console{ctx: context.Background(), address: "127.0.0.1:8443", screens: &workspaces{
			digest: digest[:], ai: workspaceState{revision: 1, help: "Confirm the page"},
		}}
		a := &s.screens.ai
		req := &mcp.CallToolRequest{Extra: &mcp.RequestExtra{Header: make(http.Header)}}
		req.Extra.Header.Set("Authorization", "Bearer "+token)
		req.Extra.Header.Set(admissionHeader("ai"), "1")
		status := func(_ context.Context, ws string) (*workspaceStatusPayload, error) {
			top := "test/.Updated"
			return &workspaceStatusPayload{ID: ws, Access: true, Unlocked: true, Top: &top}, nil
		}
		type result struct {
			body map[string]any
			err  error
		}
		done := make(chan result, 2)
		wait := func(ctx context.Context, in handbackArgs) {
			res, err := s.waitForHandback(ctx, req, in, status)
			var body map[string]any
			if err == nil {
				err = json.Unmarshal([]byte(res.Content[0].(*mcp.TextContent).Text), &body)
			}
			done <- result{body, err}
		}

		// Both callers must stay subscribed through takeover and wake on release.
		start := time.Now()
		go wait(s.ctx, handbackArgs{})
		go wait(s.ctx, handbackArgs{})
		synctest.Wait()
		if len(done) != 0 || !a.ops.TryLock() {
			t.Fatal("pending help must block waiters without locking workspace operations")
		}
		s.mu.Lock()
		a.manual = true
		a.revision++
		a.notifyLocked()
		s.mu.Unlock()
		a.ops.Unlock()
		synctest.Wait()
		if len(done) != 0 || !a.ops.TryLock() {
			t.Fatal("takeover must leave handback possible")
		}
		s.mu.Lock()
		a.manual, a.help = false, ""
		a.revision++
		a.notifyLocked()
		s.mu.Unlock()
		a.ops.Unlock()
		for range 2 {
			got := <-done
			if got.err != nil || got.body["handed_back"] != true || got.body["can_act"] != true ||
				got.body["ownership_revision"] != float64(3) || got.body["visible_top_activity"] != "test/.Updated" ||
				got.body["observe_again"] != true || time.Since(start) != 0 {
				t.Fatalf("expected immediate handback with fresh status, got %+v", got)
			}
		}

		s.mu.Lock()
		a.manual = true
		a.revision++
		s.mu.Unlock()
		seconds := 1
		wait(s.ctx, handbackArgs{TimeoutSec: &seconds})
		got := <-done
		if got.err != nil || got.body["handed_back"] != false || got.body["status"] != "human_operating" ||
			got.body["can_act"] != false || time.Since(start) != time.Second {
			t.Fatalf("expected normal timeout during manual control, got %+v", got)
		}

		ctx, cancel := context.WithCancel(s.ctx)
		go wait(ctx, handbackArgs{})
		synctest.Wait()
		cancel()
		got = <-done
		if got.err == nil || !strings.Contains(got.err.Error(), "wait cancelled") || time.Since(start) != time.Second {
			t.Fatalf("expected immediate cancellation, got %+v", got)
		}
	})
}

func TestReadOnlyStreamOwnershipFence(t *testing.T) {
	ref := streamRef{Tab: "tab", ID: "stream"}
	s := &console{
		screens: &workspaces{ai: workspaceState{revision: 1}},
		token:   "paired", tokenExpiry: time.Now().Add(loginDuration),
		stream: &stream{streamRef: ref, workspace: "ai", revision: 1, readOnly: true, expires: time.Now().Add(streamLease)},
	}
	if !s.mayStream("ai", 1) || !s.owns(ref) || s.mayStream("ai", 0) {
		t.Fatal("managed screen must allow a current spectator stream")
	}
	r := httptest.NewRequest("POST", "/api/control", strings.NewReader(`{"tab":"tab","stream_id":"stream","workspace":"ai","action":"key","value":"back"}`))
	r.AddCookie(&http.Cookie{Name: cookieName, Value: s.token})
	w := httptest.NewRecorder()
	s.control(w, r)
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "Read-only stream") {
		t.Fatalf("unexpected response to spectator input: %d %s", w.Code, w.Body.String())
	}
	// Keep the revision fixed to exercise the ownership check independently.
	s.screens.ai.manual = true
	if s.owns(ref) {
		t.Fatal("spectator stream survived takeover")
	}
	s.stream.readOnly = false
	if !s.owns(ref) {
		t.Fatal("manual screen rejected a writable stream")
	}
	s.screens.ai.manual = false
	if s.owns(ref) {
		t.Fatal("writable stream survived handback")
	}
}

func TestCompactMotionRoundtrip(t *testing.T) {
	raw := []byte{0, 0, 0, 7, 9, 0, 6, 1, 2, 0xff, 0xf9, 0, 8}
	e, seq, ok := decodeMotion(raw, "g")
	if !ok || seq != 7 || e.Geometry != "g" || e.Points[2] != -7 {
		t.Fatal("invalid motion roundtrip")
	}
	var pipe inputPipe
	pipe.motion(e)
	if !bytes.Equal(pipe.frame.Bytes(), raw[4:]) {
		t.Fatal("different Android frame")
	}
	if _, _, ok := decodeMotion(raw[:9], "g"); ok {
		t.Fatal("truncated wheel")
	}
	raw[4] = 8
	if _, _, ok := decodeMotion(raw, "g"); ok {
		t.Fatal("oversized cancel")
	}
	if e, _, ok := decodeMotion(raw[:9], "g"); !ok || e.Value != "cancel" {
		t.Fatal("cancel was dropped")
	}
}

func TestFrameStorageAndPressure(t *testing.T) {
	var s videoSource
	first := s.frameBuffer(32)
	if &first[0] != &s.frameBuffer(16)[0] {
		t.Fatal("buffer not reused")
	}
	_ = s.frameBuffer(600 << 10)
	if cap(s.scratch) > 512<<10 || &first[0] != &s.frameBuffer(16)[0] {
		t.Fatal("outlier retained")
	}
	var m streamMetrics
	now := time.Unix(100, 0)
	m.rttSample(10, now)
	m.rttSample(80, now.Add(5*time.Second))
	if m.congested(now.Add(6 * time.Second)) {
		t.Fatal("single spike marked congested")
	}
	m.rttSample(85, now.Add(10*time.Second))
	if !m.congested(now.Add(11*time.Second)) || m.congested(now.Add(22*time.Second)) {
		t.Fatal("bad congestion expiry")
	}
}

func TestWorkspaceStatusEvaluatesSleepConsistently(t *testing.T) {
	f := false
	tr := true
	off := 1
	on := 2
	asleep := workspaceStatusPayload{
		ID: "ai", User: 0, Unlocked: true, Access: true,
		Interactive: &f, DisplayValid: &tr, VirtualDisplayState: &off,
	}
	res := asleep.evaluate(ownership{Mode: "managed"})
	if res.CanAct || res.Reason != "device_asleep" {
		t.Fatalf("expected device_asleep, got %+v", res)
	}
	blackActive := workspaceStatusPayload{
		ID: "ai", User: 0, Unlocked: true, Access: true,
		Interactive: &tr, DisplayValid: &tr, VirtualDisplayState: &on,
		StartupBlack: "active",
	}
	res = blackActive.evaluate(ownership{Mode: "managed"})
	if !res.CanAct || res.Reason != "" {
		t.Fatalf("expected actionable during startup-black, got %+v", res)
	}
}

func TestDiagnosticsToolHealth(t *testing.T) {
	s := &console{screens: &workspaces{}}
	for _, tc := range []struct {
		name string
		temp any
		high bool
	}{
		{"normal", 34.2, false},
		{"below threshold", 44.9, false},
		{"threshold", 45.0, true},
		{"hot", 47.1, true},
		{"unavailable", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			health := map[string]any{
				"uptime_ms": 12345.0, "battery_temp_c": tc.temp, "battery_level": 82.0,
				"rss_kb": 54321.0, "panel_recoveries": 2.0,
			}
			data, err := json.Marshal(map[string]any{
				"workspace_id": "ai", "credential_storage_unlocked": true, "workspace_access": true,
				"health": health,
			})
			if err != nil {
				t.Fatal(err)
			}
			res, err := s.diagnosticsReport("ai", data)
			if err != nil {
				t.Fatal(err)
			}
			var got struct {
				Workspace struct{ Health map[string]any }
				Hints     []string
			}
			if err := json.Unmarshal([]byte(res.Content[0].(*mcp.TextContent).Text), &got); err != nil {
				t.Fatal(err)
			}
			if !maps.Equal(got.Workspace.Health, health) {
				t.Fatalf("workspace.health = %v, want %v", got.Workspace.Health, health)
			}
			if slices.Contains(got.Hints, "battery_temperature_high") != tc.high {
				t.Fatalf("unexpected hints for battery_temp_c=%v: %v", tc.temp, got.Hints)
			}
		})
	}
}

func TestWithAIPreservesLocalErrorsAndClassifiesTransportErrors(t *testing.T) {
	token := strings.Repeat("c", 64)
	digest := sha256.Sum256([]byte(token))
	s := &console{screens: &workspaces{
		digest: digest[:], ai: workspaceState{revision: 1, snapshot: "s1"},
		human: workspaceState{revision: 1, manual: true},
	}}
	req := &mcp.CallToolRequest{Extra: &mcp.RequestExtra{Header: make(http.Header)}}
	req.Extra.Header.Set("Authorization", "Bearer "+token)
	req.Extra.Header.Set(admissionHeader("ai"), "1")
	req.Extra.Header.Set(admissionHeader("human"), "1")

	// Local errStale must pass through unchanged, not be wrapped as write_result_uncertain.
	_, err := s.withAI(context.Background(), req, "ai", false, func(ctx context.Context) (*mcp.CallToolResult, error) {
		return nil, errStale
	})
	if !errors.Is(err, errStale) {
		t.Fatalf("expected errStale passthrough, got %v", err)
	}
	// Real bridge transport error on write must return write_result_uncertain and clear snapshot.
	_, err = s.withAI(context.Background(), req, "ai", false, func(ctx context.Context) (*mcp.CallToolResult, error) {
		return nil, bridgeTransportError{err: errors.New("EOF")}
	})
	if err == nil || !strings.Contains(err.Error(), "write_result_uncertain") || s.screens.ai.snapshot != "" {
		t.Fatalf("expected write_result_uncertain and cleared snapshot, got err=%v snap=%q", err, s.screens.ai.snapshot)
	}
	// Real bridge transport error on read-only must return bridge_unreachable.
	_, err = s.withAI(context.Background(), req, "ai", true, func(ctx context.Context) (*mcp.CallToolResult, error) {
		return nil, bridgeTransportError{err: errors.New("dial unix: connection refused")}
	})
	if err == nil || !strings.Contains(err.Error(), "bridge_unreachable") {
		t.Fatalf("expected bridge_unreachable, got %v", err)
	}
}
