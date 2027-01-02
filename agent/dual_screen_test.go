//go:build linux

package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"encoding/pem"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestPublicOriginRoutes(t *testing.T) {
	dir := t.TempDir()
	read := func(raw string) (string, string, error) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, "public-origin"), []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
		return readPublicOrigin(dir)
	}
	if origin, host, err := readPublicOrigin(dir); err != nil || origin != "" || host != "" {
		t.Fatal("missing public-origin should leave the whitelist empty")
	}
	if origin, host, err := read(" \n"); err != nil || origin != "" || host != "" {
		t.Fatal("blank public-origin should leave the whitelist empty")
	}
	for _, raw := range []string{"http://example.org", "https://", "https://:443", "https://user@example.org",
		"https://example.org/", "https://example.org?a", "https://example.org#b", "https://example.org:",
		"https://example.org:0", "https://example.org:65536", "https://example.org:abc"} {
		if _, _, err := read(raw); err == nil {
			t.Errorf("accepted invalid public-origin %q", raw)
		}
	}
	origin, host, err := read("  https://Phone.Example.ORG:9443\n")
	if err != nil || origin != "https://phone.example.org:9443" || host != "phone.example.org:9443" {
		t.Fatalf("unexpected normalized public origin: %q %q %v", origin, host, err)
	}
	s := &console{
		address: "127.0.0.1:8443", publicOrigin: origin, publicHost: host, screens: &workspaces{},
		token: "paired", tokenExpiry: time.Now().Add(loginDuration), stopped: make(map[streamRef]time.Time),
	}
	handler := s.routes()
	for _, tc := range []struct {
		host, origin, kind string
		want               int
	}{
		{strings.ToUpper(host), strings.ToUpper(origin), "application/json", 204},
		{s.address, "https://" + s.address, "application/json", 204},
		{s.address, origin, "application/json", 204},
		{"evil.example.org", origin, "application/json", 421},
		{host, "https://evil.example.org", "application/json", 403},
		{host, "", "application/json", 403},
		{host, origin, "text/plain", 403},
	} {
		r := httptest.NewRequest("POST", "https://"+tc.host+"/api/stop", strings.NewReader(
			`{"tab":"0123456789abcdef0123456789abcdef","stream_id":"0123456789abcdef0123456789abcdef"}`))
		r.Header.Set("Origin", tc.origin)
		r.Header.Set("Content-Type", tc.kind)
		r.AddCookie(&http.Cookie{Name: cookieName, Value: s.token})
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != tc.want {
			t.Errorf("host %q origin %q type %q: got %d, want %d", tc.host, tc.origin, tc.kind, w.Code, tc.want)
		}
	}
}

func TestAdminMCPLifecycle(t *testing.T) {
	dir := t.TempDir()
	screens, err := openWorkspace(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer screens.close()
	s := &console{
		address: "127.0.0.1:8443", screens: screens, fingerprint: "sha256",
		publicHost: "phone.example.org", publicOrigin: "https://phone.example.org",
		publicCert: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: []byte("test")}),
		token:      "paired", tokenExpiry: time.Now().Add(loginDuration),
	}
	handler := s.routes()
	request := func(method, path, body string, paired bool, want int) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, s.publicOrigin+"/api/admin/"+path, strings.NewReader(body))
		if method == "POST" {
			r.Header.Set("Content-Type", "application/json")
			r.Header.Set("Origin", s.publicOrigin)
		}
		if paired {
			r.AddCookie(&http.Cookie{Name: cookieName, Value: s.token})
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s %s: got %d, want %d", method, path, w.Code, want)
		}
		return w
	}
	for _, path := range []string{"overview", "logs", "mcp/cert"} {
		request("GET", path, "", false, 401)
	}
	for _, path := range []string{"mcp/token", "mcp/revoke", "unattended", "startup-black", "lock-policy",
		"panel-restore", "panel-off", "logs/rotate", "web-restart"} {
		request("POST", path, "{}", false, 401)
	}
	request("POST", "mcp/token", "null", true, 400)
	request("POST", "mcp/token", `{"extra":1}`, true, 400)
	screens.ai.snapshot, screens.human.snapshot = "ai", "human"
	ai, human := screens.ai.signalLocked(), screens.human.signalLocked()
	w := request("POST", "mcp/token", "{}", true, 200)
	var result struct {
		Token     string
		Enabled   bool   `json:"mcp_enabled"`
		URL       string `json:"url"`
		PublicURL string `json:"public_url"`
		TLS       string `json:"tls_sha256"`
	}
	if json.Unmarshal(w.Body.Bytes(), &result) != nil || len(result.Token) != 64 || !result.Enabled ||
		result.URL != "https://"+s.address+"/mcp" || result.PublicURL != s.publicOrigin+"/mcp" || result.TLS != s.fingerprint {
		t.Fatal("incorrect MCP token response")
	}
	h := http.Header{"Authorization": {"Bearer " + result.Token}}
	if !screens.authorized(h) || screens.ai.snapshot != "" || screens.human.snapshot != "" {
		t.Fatal("token generation did not update authorization and clear snapshots")
	}
	for _, ch := range []<-chan struct{}{ai, human} {
		select {
		case <-ch:
		default:
			t.Fatal("token generation did not wake both workspace waiters")
		}
	}
	w = request("GET", "mcp/cert", "", true, 200)
	if w.Header().Get("Content-Type") != "application/x-pem-file" ||
		w.Header().Get("Content-Disposition") != `attachment; filename="abolt-cert.pem"` || !bytes.Equal(w.Body.Bytes(), s.publicCert) {
		t.Fatal("incorrect public PEM download")
	}
	w = request("POST", "mcp/revoke", "{}", true, 200)
	if strings.TrimSpace(w.Body.String()) != `{"mcp_enabled":false}` || screens.authorized(h) || screens.digest != nil {
		t.Fatal("MCP credential survived revocation")
	}
	if stat, err := screens.credential.Stat(); err != nil || stat.Size() != 0 || screens.ai.manual || !screens.human.manual {
		t.Fatal("revocation did not clear persisted credential or changed ownership")
	}
}

func TestAdminOverviewMerge(t *testing.T) {
	s := &console{
		address: "127.0.0.1:8443", fingerprint: "fingerprint", web: webLogin{record: make([]byte, verifierBytes)},
		screens: &workspaces{digest: make([]byte, sha256.Size), human: workspaceState{manual: true}},
	}
	w := httptest.NewRecorder()
	s.adminOverview(w, []byte(`{"public_origin":"https://pending.example.org","health":{"battery_level":0},"workspaces":{"ai":{}}}`))
	var info struct {
		Configured string `json:"configured_public_origin"`
		Public     string `json:"public_origin"`
		WebEnabled bool   `json:"web_token_enabled"`
		Health     map[string]int
		Workspaces map[string]json.RawMessage
		MCP        map[string]any
	}
	if err := json.Unmarshal(w.Body.Bytes(), &info); err != nil {
		t.Fatal(err)
	}
	if info.Public != "https://pending.example.org" || info.Configured != "" || !info.WebEnabled ||
		!maps.Equal(info.Health, map[string]int{"battery_level": 0}) || info.Workspaces["ai"] == nil {
		t.Fatal("overview lost bridge data or confused the pending and active public origins")
	}
	if !maps.Equal(info.MCP, map[string]any{
		"enabled": true, "ai_owner": "managed", "human_owner": "manual",
		"url": "https://" + s.address + "/mcp", "public_url": "", "tls_sha256": s.fingerprint,
	}) {
		t.Fatal("incorrect MCP overview fields")
	}
}

func TestAdminBridgeArguments(t *testing.T) {
	for _, tc := range []struct{ command, query, body, want string }{
		{"admin-unattended", "", `{"enabled":true,"idle_timeout_sec":0}`, "on 180"},
		{"admin-unattended", "", `{"enabled":true,"idle_timeout_sec":1800}`, "on 1800"},
		{"admin-unattended", "", `{"enabled":true,"idle_timeout_sec":29}`, ""},
		{"admin-unattended", "", `{"enabled":false}`, "off"},
		{"admin-startup-black", "", "{}", ""},
		{"admin-startup-black", "", `{"enabled":true}`, "on"},
		{"admin-lock-policy", "", `{"policy":"swipe"}`, "swipe"},
		{"admin-lock-policy", "", `{"policy":"off"}`, ""},
		{"admin-panel-off", "", `{"seconds":5}`, "5"},
		{"admin-panel-off", "", `{"seconds":121}`, ""},
		{"admin-logs", "", "", "all 80"},
		{"admin-logs", "?target=panel&lines=300", "", "panel 300"},
		{"admin-logs", "?target=other", "", ""},
		{"admin-logs", "?lines=0", "", ""},
		{"admin-logs", "?lines=301", "", ""},
	} {
		method := "POST"
		if tc.command == "admin-logs" {
			method = "GET"
		}
		r := httptest.NewRequest(method, "/"+tc.query, strings.NewReader(tc.body))
		w := httptest.NewRecorder()
		args, ok := adminArgs(w, r, tc.command)
		if tc.want == "" {
			if ok || w.Code != 400 {
				t.Errorf("accepted %v", tc)
			}
		} else if !ok || strings.Join(args, " ") != tc.command+" "+tc.want {
			t.Errorf("%v: got %v", tc, args)
		}
	}
}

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

func TestOpenURLValidation(t *testing.T) {
	const prefix = "https://115.com/"
	limit := prefix + strings.Repeat("页", 2048-len(prefix))
	for _, raw := range []string{"https://115.com", "http://example.com/path?q=a%20b", limit} {
		if !validOpenURL(raw) {
			t.Errorf("rejected valid URL %.60q", raw)
		}
	}
	for _, raw := range []string{
		"file:///etc/passwd", "javascript:alert(1)", "ftp://example.com",
		"https://115.com/\nnext", "https://115.com/a b", "https://115.com/\u00a0",
		"https://115.com/\u0080", "https:///missing-host", "https://:443", limit + "x",
	} {
		if validOpenURL(raw) {
			t.Errorf("accepted invalid URL %.60q", raw)
		}
	}
}

func TestDiagnosticsVerbosityAndHints(t *testing.T) {
	s := &console{screens: &workspaces{}}
	data := []byte(`{
		"workspace_id":"ai", "credential_storage_unlocked":true, "workspace_access":true,
		"visible_top_activity":null, "screen_state":"idle_empty", "live_read_only":true
	}`)
	for _, verbose := range []bool{false, true} {
		res, err := s.diagnosticsReport("ai", data, verbose)
		if err != nil {
			t.Fatal(err)
		}
		var got struct {
			Process      json.RawMessage `json:"process"`
			TimingWindow json.RawMessage `json:"timing_window"`
			Hints        []string        `json:"hints"`
		}
		if err := json.Unmarshal([]byte(res.Content[0].(*mcp.TextContent).Text), &got); err != nil {
			t.Fatal(err)
		}
		if (got.Process != nil) != verbose || (got.TimingWindow != nil) != verbose {
			t.Errorf("verbose=%t: process=%s timing_window=%s", verbose, got.Process, got.TimingWindow)
		}
		for _, hint := range []string{"workspace_idle_no_foreground_app", "web_spectator_live_watching"} {
			if !slices.Contains(got.Hints, hint) {
				t.Errorf("verbose=%t: missing %q in %v", verbose, hint, got.Hints)
			}
		}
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
			res, err := s.diagnosticsReport("ai", data, false)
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
