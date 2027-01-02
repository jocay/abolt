//go:build linux

package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"
	"image/png"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func gridFixture(t *testing.T, mime string, w, h int, background color.Color) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	draw.Draw(img, img.Bounds(), image.NewUniform(background), image.Point{}, draw.Src)
	var buf bytes.Buffer
	var err error
	if mime == "image/png" {
		err = png.Encode(&buf, img)
	} else {
		err = jpeg.Encode(&buf, img, &jpeg.Options{Quality: 95})
	}
	if err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestOverlayCoordinateGrid(t *testing.T) {
	for _, tc := range []struct {
		name, mime     string
		lw, lh, w, h   int
		step           int
		background     color.Gray
	}{
		{"small", "image/png", 480, 640, 480, 640, 120, color.Gray{Y: 255}},
		{"720", "image/jpeg", 1280, 720, 713, 401, 120, color.Gray{}},
		{"721", "image/png", 721, 1280, 405, 720, 150, color.Gray{}},
		{"1080", "image/jpeg", 1080, 1920, 607, 1079, 150, color.Gray{Y: 255}},
		{"1081", "image/png", 1920, 1081, 1087, 612, 200, color.Gray{Y: 255}},
		{"large", "image/jpeg", 1440, 2560, 720, 1280, 200, color.Gray{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := gridFixture(t, tc.mime, tc.w, tc.h, tc.background)
			out, step, err := overlayCoordinateGrid(raw, tc.mime, tc.lw, tc.lh)
			if err != nil || step != tc.step || bytes.Equal(out, raw) {
				t.Fatalf("step=%d, err=%v", step, err)
			}
			img, format, err := image.Decode(bytes.NewReader(out))
			if err != nil || "image/"+format != tc.mime || img.Bounds() != image.Rect(0, 0, tc.w, tc.h) {
				t.Fatalf("bad grid image: %s %v", format, err)
			}
			luma := func(x, y int) int {
				return int(color.GrayModel.Convert(img.At(x, y)).(color.Gray).Y)
			}
			bg := int(tc.background.Y)
			checkLine := func(x, y int) {
				t.Helper()
				if math.Abs(float64(luma(x, y)-bg)) < 35 {
					t.Fatalf("missing grid line at %d,%d", x, y)
				}
			}
			// Probe away from labels and intersections, including ticks whose
			// positions differ from multiplying a rounded image-space step.
			for x := step; x < tc.lw; x += step {
				px := (x*tc.w + tc.lw/2) / tc.lw
				checkLine(px, 34)
				if tc.mime == "image/png" {
					r, g, b, _ := img.At(px, 34).RGBA()
					if g <= b || b <= r {
						t.Fatalf("expected teal at projected x=%d", px)
					}
				}
			}
			for y := step; y < tc.lh; y += step {
				py := (y*tc.h + tc.lh/2) / tc.lh
				checkLine(54, py)
			}
			if math.Abs(float64(luma(35, 35)-bg)) > 12 {
				t.Fatal("grid changed a pixel away from lines and labels")
			}
			// Check white strokes and dark holes for each logical digit on both axes.
			checkLabel := func(x, y int) {
				t.Helper()
				for i, digit := range strconv.Itoa(step) {
					for row, bits := range gridDigits[digit-'0'] {
						for col := 0; col < 5; col++ {
							px, py := x+(i*6+col)*2, y+row*2
							avg := (luma(px, py) + luma(px+1, py) + luma(px, py+1) + luma(px+1, py+1)) / 4
							if (avg > 165) != (bits&(16>>col) != 0) {
								t.Fatalf("bad label %d at %d,%d, intensity %d", step, px, py, avg)
							}
						}
					}
				}
			}
			checkLabel((step*tc.w+tc.lw/2)/tc.lw+5, 4)
			checkLabel(4, (step*tc.h+tc.lh/2)/tc.lh+5)
		})
	}
}

func TestObserveGridFallbackAndMetadata(t *testing.T) {
	for _, mime := range []string{"image/jpeg", "image/png", "image/gif"} {
		if _, _, err := overlayCoordinateGrid([]byte("broken"), mime, 720, 1280); err == nil {
			t.Fatalf("accepted invalid %s", mime)
		}
	}
	const meta = `{"width":720,"height":1280,"geometry_id":"g","windows":[],"controls_count":0,"extra":9007199254740993}`
	img := gridFixture(t, "image/png", 360, 640, color.White)
	if _, _, err := overlayCoordinateGrid(img, "image/png", 0, 1280); err == nil {
		t.Fatal("invalid geometry accepted")
	}
	in := observeArgs{Mode: "both", Grid: true, Diff: true}
	data, out, base, err := enhanceObservation([]byte(meta), img, "image/png", in, nil)
	if err != nil || base == nil || bytes.Equal(img, out) {
		t.Fatalf("missing grid or baseline: %v", err)
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(data, &fields) != nil || string(fields["grid_overlay"]) != "true" ||
		string(fields["grid_step_px"]) != "120" || string(fields["diff_mode"]) != `"full_baseline"` ||
		string(fields["extra"]) != "9007199254740993" {
		t.Fatalf("wrong metadata: %s", data)
	}
	broken := []byte("broken")
	data, out, next, err := enhanceObservation([]byte(meta), broken, "image/png", in, base)
	if err != nil || !bytes.Equal(broken, out) || next == nil || bytes.Contains(data, []byte("grid_")) ||
		!bytes.Contains(data, []byte(`"no_changes":true`)) {
		t.Fatalf("grid failure affected diff: %s %v", data, err)
	}
	for _, grid := range []bool{true, false} {
		imageOnly := observeArgs{Mode: "image", Grid: grid, Diff: true}
		data, out, next, err := enhanceObservation([]byte(meta), img, "image/png", imageOnly, base)
		if err != nil || next != base || bytes.Contains(data, []byte("diff_mode")) ||
			bytes.Equal(img, out) == grid || bytes.Contains(data, []byte("grid_overlay")) != grid {
			t.Fatalf("image-only grid=%v: %s %v", grid, data, err)
		}
	}
}

type observationResult struct {
	Mode      string `json:"diff_mode"`
	Changed   int    `json:"changed_controls"`
	Unchanged int    `json:"unchanged_controls"`
	Removed   int    `json:"removed_controls"`
	Count     int    `json:"controls_count"`
	NoChanges *bool  `json:"no_changes"`
	Extra     string `json:"extra"`
	Windows   []struct {
		ID       int              `json:"window_id"`
		Title    string           `json:"title"`
		Controls []map[string]any `json:"controls"`
		Nodes    []map[string]any `json:"nodes"`
	} `json:"windows"`
}

func diffFixture(t *testing.T, meta string, in observeArgs, prev *observeBaseline) (observationResult, *observeBaseline) {
	t.Helper()
	data, _, next, err := enhanceObservation([]byte(meta), nil, "", in, prev)
	if err != nil || next == nil {
		t.Fatalf("failed observation: %v", err)
	}
	var result observationResult
	if err := json.Unmarshal(data, &result); err != nil {
		t.Fatal(err)
	}
	if !in.Diff && string(data) != meta {
		t.Fatal("plain controls response was rewritten")
	}
	return result, next
}

func (r observationResult) checkDelta(t *testing.T, changed, unchanged, removed int) {
	t.Helper()
	if r.Mode != "delta" || r.Changed != changed || r.Count != changed ||
		r.Unchanged != unchanged || r.Removed != removed || r.Windows == nil {
		t.Fatalf("unexpected delta: %+v", r)
	}
	if changed == 0 && removed == 0 {
		if r.NoChanges == nil || !*r.NoChanges {
			t.Fatal("unchanged response missing no_changes")
		}
	} else if r.NoChanges != nil {
		t.Fatal("no_changes set on a changed response")
	}
	if changed == 0 && len(r.Windows) != 0 {
		t.Fatal("empty windows retained")
	}
}

func TestObserveControlDiff(t *testing.T) {
	const first = `{"geometry_id":"g","visible_top_activity":"app/.Page","controls_count":3,"extra":"keep",
		"windows":[{"window_id":1,"title":"Main","controls":[
			{"control_id":1,"text":"Keep"},{"control_id":2,"text":"Toggle","checked":false}]},
			{"window_id":2,"controls":[{"control_id":3,"text":"Remove"}]},{"window_id":3}]}`
	const second = `{"geometry_id":"g","visible_top_activity":"app/.Page","controls_count":3,"extra":"keep",
		"windows":[{"window_id":1,"title":"Main","controls":[{"control_id":20,"text":"Keep"},
			{"control_id":22,"text":"Toggle","checked":true,"other":"preserved"},
			{"control_id":24,"text":"New"}]},{"window_id":2,"controls":[]}]}`
	in := observeArgs{Mode: "controls", Diff: true, Filter: "all"}
	full, base := diffFixture(t, first, in, nil)
	if full.Mode != "full_baseline" || full.Count != 3 || len(full.Windows) != 3 || full.Extra != "keep" {
		t.Fatalf("wrong baseline: %+v", full)
	}
	renumbered := strings.ReplaceAll(first, `"control_id":`, `"control_id":9`)
	same, next := diffFixture(t, renumbered, in, base)
	same.checkDelta(t, 0, 3, 0)
	delta, after := diffFixture(t, second, in, next)
	delta.checkDelta(t, 2, 1, 2)
	if delta.Extra != "keep" || len(delta.Windows) != 1 || delta.Windows[0].Title != "Main" ||
		delta.Windows[0].ID != 1 || len(delta.Windows[0].Controls) != 2 {
		t.Fatalf("incorrect window filtering: %+v", delta)
	}
	nodes := delta.Windows[0].Controls
	if nodes[0]["control_id"] != float64(22) || nodes[0]["other"] != "preserved" ||
		nodes[1]["control_id"] != float64(24) || nodes[1]["text"] != "New" {
		t.Fatalf("lost current identifiers or node fields: %v", nodes)
	}
	repeated, _ := diffFixture(t, second, in, after)
	repeated.checkDelta(t, 0, 3, 0)
	empty, _ := diffFixture(t, `{"geometry_id":"g","visible_top_activity":"app/.Page","windows":[]}`, in, after)
	empty.checkDelta(t, 0, 0, 3)
}

func TestObserveDiffScopeAndMultiset(t *testing.T) {
	const meta = `{"geometry_id":"g","visible_top_activity":null,"controls_count":2,"windows":[
		{"window_id":4,"nodes":[{"text":"same","description":"x","control_id":1},{"text":"same","description":"x","control_id":2}]}]}`
	plain := observeArgs{Mode: "controls", Filter: "all"}
	result, base := diffFixture(t, meta, plain, nil)
	if result.Mode != "" || len(result.Windows[0].Nodes) != 2 {
		t.Fatal("plain observation was filtered")
	}
	in := observeArgs{Mode: "both", Filter: "all", Diff: true}
	more := strings.Replace(meta, `}]}]}`, `},{"text":"same","description":"x","control_id":37}]}]}`, 1)
	added, three := diffFixture(t, more, in, base)
	added.checkDelta(t, 1, 2, 0)
	if len(added.Windows) != 1 || len(added.Windows[0].Nodes) != 1 || added.Windows[0].Nodes[0]["control_id"] != float64(37) {
		t.Fatal("duplicate occurrence did not keep its current ID")
	}
	reduced, _ := diffFixture(t, meta, in, three)
	reduced.checkDelta(t, 0, 2, 1)
	descChange, _ := diffFixture(t, strings.Replace(meta, `"x"`, `"y"`, 1), in, base)
	descChange.checkDelta(t, 1, 1, 1)
	moved, _ := diffFixture(t, strings.Replace(meta, `"window_id":4`, `"window_id":5`, 1), in, base)
	moved.checkDelta(t, 2, 0, 2)
	for _, tc := range []struct{ name, raw, filter, query string }{
		{"geometry", strings.Replace(meta, `"g"`, `"other"`, 1), "all", ""},
		{"activity", strings.Replace(meta, "null", `"app/.Other"`, 1), "all", ""},
		{"filter", meta, "interactive", ""},
		{"query", meta, "all", "same"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := observeArgs{Mode: "controls", Filter: tc.filter, Query: tc.query, Diff: true}
			got, fresh := diffFixture(t, tc.raw, in, base)
			if got.Mode != "full_baseline" || len(got.Windows) != 1 || len(got.Windows[0].Nodes) != 2 {
				t.Fatalf("scope change retained old baseline: %+v", got)
			}
			same, _ := diffFixture(t, tc.raw, in, fresh)
			same.checkDelta(t, 0, 2, 0)
		})
	}
}

func TestObserveControlSignatureFields(t *testing.T) {
	node := map[string]any{"control_id": 1, "text": "x", "depth": 2}
	original := controlSignature(5, node)
	node["control_id"], node["depth"] = 99, 3
	if controlSignature(5, node) != original {
		t.Fatal("volatile properties affected identity")
	}
	for _, field := range []string{"package", "class", "resource_id", "content_desc", "bounds", "clickable",
		"editable", "scrollable", "enabled", "checked", "focused", "selected", "text"} {
		previous := node[field]
		node[field] = true
		if controlSignature(5, node) == original {
			t.Errorf("missing signature field %s", field)
		}
		node[field] = previous
	}
}

func TestObserveBaselinePerWorkspace(t *testing.T) {
	s := transferConsole()
	b := &fakeScriptBridge{meta: `{"geometry_id":"g","windows":[{"nodes":[{"text":"A"}]}]}`}
	observe := func(ws string, diff bool) observationResult {
		t.Helper()
		in := observeArgs{WorkspaceArgs: WorkspaceArgs{Workspace: ws}, Diff: diff}
		out, err := s.observeWithBridge(t.Context(), in, b)
		if err != nil {
			t.Fatal(err)
		}
		var result observationResult
		if err := json.Unmarshal([]byte(out.Content[0].(*mcp.TextContent).Text), &result); err != nil {
			t.Fatal(err)
		}
		return result
	}
	observe("ai", false)
	if s.screens.ai.lastObs == nil || s.screens.ai.snapshot != "snap1" {
		t.Fatal("normal observation did not publish baseline and snapshot")
	}
	if err := s.consumeSnapshot("ai", "snap1"); err != nil {
		t.Fatal(err)
	}
	observe("ai", true).checkDelta(t, 0, 1, 0)
	if observe("human", true).Mode != "full_baseline" || s.screens.human.snapshot != "" {
		t.Fatal("manual screen inherited a baseline or writable snapshot")
	}
	b.meta = strings.Replace(b.meta, `"A"`, `"B"`, 1)
	observe("ai", false)
	observe("ai", true).checkDelta(t, 0, 1, 0)
	observe("human", true).checkDelta(t, 1, 0, 1)
	s.mu.Lock()
	s.screens.ai.revision++
	s.screens.ai.invalidate()
	s.mu.Unlock()
	if observe("ai", true).Mode != "full_baseline" {
		t.Fatal("baseline survived handoff")
	}
	observe("human", true).checkDelta(t, 0, 1, 0)
}

func TestAdminNotificationsHTTP(t *testing.T) {
	s := transferConsole()
	handler := s.routes()
	const endpoint = "https://phone.example/api/admin/notifications"
	post := func(body, origin string, login bool) int {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, endpoint, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", origin)
		if login {
			req.AddCookie(&http.Cookie{Name: cookieName, Value: s.token})
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		return w.Code
	}
	const origin = "https://phone.example"
	if post(`{"enabled":true}`, origin, false) != 401 || post(`{"enabled":true}`, "https://other.example", true) != 403 {
		t.Fatal("admin authentication or origin guard missing")
	}
	for _, body := range []string{"", "null", "{}", `{"enabled":null}`, `{"enabled":1}`,
		`{"enabled":"false"}`, `{"enabled":false,"extra":1}`, `{"enabled":true}{}`} {
		if got := post(body, origin, true); got != 400 {
			t.Errorf("admin accepted %q, status %d", body, got)
		}
	}
	for _, tc := range []struct{ body, flag string }{{`{"enabled":true}`, "on"}, {`{"enabled":false}`, "off"}} {
		req := httptest.NewRequest(http.MethodPost, endpoint, strings.NewReader(tc.body))
		w := httptest.NewRecorder()
		args, ok := adminArgs(w, req, "admin-notifications")
		if !ok || !slices.Equal(args, []string{"admin-notifications", tc.flag}) {
			t.Fatalf("admin flag %s mapped to %q", tc.body, args)
		}
	}
}

func TestNotificationsHTTPGuardsAndValidation(t *testing.T) {
	s := transferConsole()
	handler := s.routes()
	get := func(query, token string, origins ...string) int {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "https://phone.example/api/notifications?"+query, nil)
		for _, origin := range origins {
			req.Header.Add("Origin", origin)
		}
		if token != "" {
			req.AddCookie(&http.Cookie{Name: cookieName, Value: token})
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		if w.Header().Get("Cache-Control") != "no-store" {
			t.Fatal("missing no-store")
		}
		return w.Code
	}
	if get("", "") != 401 || get("", "wrong") != 401 || get("limit=0", "") != 401 {
		t.Fatal("authentication must precede argument validation")
	}
	if get("", s.token, "https://foreign.example") != 403 ||
		get("", s.token, "https://phone.example", "https://phone.example") != 403 {
		t.Fatal("invalid notification origin accepted")
	}
	for _, query := range []string{
		"since_sec=0", "since_sec=3601", "since_sec=-1", "since_sec=bad", "since_sec=", "since_sec=1&since_sec=2",
		"limit=0", "limit=51", "limit=-1", "limit=1.5", "limit=", "limit=1&limit=2",
		"query=a%00b", "query=%0A", "query=%FF", "query=%zz", "query=a&query=b",
		"query=" + url.QueryEscape(strings.Repeat("字", 129)),
		"package=android", "package=a..b", "package=com.test%2F.Main", "package=a.b&package=c.d",
	} {
		if status := get(query, s.token); status != 400 {
			t.Errorf("bad query %.50q: %d", query, status)
		}
	}
	s.tokenExpiry = time.Now().Add(-time.Minute)
	if get("", s.token) != 401 {
		t.Fatal("expired session accepted")
	}
}

func TestNotificationsHTTPBridge(t *testing.T) {
	const reply = `{"enabled":true,"count":1,"notifications":[{"title":"Sample"}]}`
	for _, tc := range []struct {
		name, query string
		want        []string
		failure     error
		revoke      bool
		status      int
	}{
		{"defaults", "", []string{"notifications", "300", "", "", "20"}, nil, false, 200},
		{"minimum", "?since_sec=1&limit=1", []string{"notifications", "1", "", "", "1"}, nil, false, 200},
		{"filters", "?since_sec=3600&query=" + url.QueryEscape("新 消息") + "&package=com.test&limit=50",
			[]string{"notifications", "3600", "新 消息", "com.test", "50"}, nil, false, 200},
		{"disabled", "", nil, bridgeRejection("IllegalStateException: notifications_disabled"), false, 200},
		{"revoked", "", nil, nil, true, 401},
		{"rejected", "", nil, bridgeRejection("IllegalStateException: private body"), false, 503},
		{"transport", "", nil, errors.New("private body"), false, 503},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := transferConsole()
			calls := 0
			handler := s.getNotifications(func(ctx context.Context, args ...string) ([]byte, error) {
				calls++
				if tc.want != nil && !slices.Equal(tc.want, args) {
					t.Fatalf("wrong bridge arguments: %q", args)
				}
				if tc.revoke {
					s.mu.Lock()
					s.token = ""
					s.mu.Unlock()
				}
				return []byte(reply), tc.failure
			})
			req := httptest.NewRequest(http.MethodGet, "https://phone.example/api/notifications"+tc.query, nil)
			req.AddCookie(&http.Cookie{Name: cookieName, Value: s.token})
			req.Header.Set("Origin", s.publicOrigin)
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, req)
			if calls != 1 || w.Code != tc.status || !strings.HasPrefix(w.Header().Get("Content-Type"), "application/json") {
				t.Fatalf("calls=%d, status=%d", calls, w.Code)
			}
			body := w.Body.String()
			switch {
			case tc.status != 200:
				if strings.Contains(body, "Sample") || strings.Contains(body, "private body") {
					t.Fatal("notification or raw error leaked")
				}
			case tc.failure != nil:
				var fields map[string]json.RawMessage
				if json.Unmarshal(w.Body.Bytes(), &fields) != nil || string(fields["enabled"]) != "false" ||
					string(fields["count"]) != "0" || string(fields["notifications"]) != "[]" {
					t.Fatalf("disabled payload: %s", body)
				}
			case body != reply:
				t.Fatal("bridge response changed")
			}
		})
	}
}

func TestGetNotificationsMCP(t *testing.T) {
	s := transferConsole()
	token := strings.Repeat("d", 64)
	hash := sha256.Sum256([]byte(token))
	s.screens.digest = hash[:]
	s.screens.ai.manual = true
	s.screens.ai.snapshot = "retained"
	req := &mcp.CallToolRequest{Extra: &mcp.RequestExtra{Header: make(http.Header)}}
	req.Extra.Header.Set("Authorization", "Bearer "+token)
	req.Extra.Header.Set(admissionHeader("ai"), strconv.FormatUint(s.screens.ai.revision, 10))
	number := func(value int) *int { return &value }
	for _, tc := range []struct {
		in   deviceActionArgs
		want string
	}{
		{deviceActionArgs{SinceSec: number(0)}, "since_sec"},
		{deviceActionArgs{SinceSec: number(3601)}, "since_sec"},
		{deviceActionArgs{Limit: number(0)}, "limit"},
		{deviceActionArgs{Limit: number(51)}, "limit"},
		{deviceActionArgs{Query: "new\nline"}, "query"},
		{deviceActionArgs{Query: strings.Repeat("字", 129)}, "query"},
		{deviceActionArgs{PackageName: "bad/pkg"}, "Invalid package"},
	} {
		tc.in.Action = "get_notifications"
		if _, _, err := s.deviceActionTool(t.Context(), req, tc.in); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("expected %q rejection, got %v", tc.want, err)
		}
	}
	const reply = `{"enabled":true,"count":0,"notifications":[]}`
	for _, tc := range []struct {
		name string
		in   deviceActionArgs
		want []string
		fail error
	}{
		{"defaults", deviceActionArgs{}, []string{"notifications", "300", "", "", "20"}, nil},
		{"maximum", deviceActionArgs{SinceSec: number(3600), Limit: number(50), Query: strings.Repeat("字", 128), PackageName: "a.b"},
			[]string{"notifications", "3600", strings.Repeat("字", 128), "a.b", "50"}, nil},
		{"disabled", deviceActionArgs{SinceSec: number(1), Limit: number(1)}, []string{"notifications", "1", "", "", "1"},
			bridgeRejection("IllegalStateException: notifications_disabled")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.in.Action = "get_notifications"
			calls := 0
			out, _, err := s.deviceAction(t.Context(), req, tc.in, func(ctx context.Context, args ...string) ([]byte, error) {
				calls++
				deadline, ok := ctx.Deadline()
				if !ok || time.Until(deadline) > 15*time.Second || time.Until(deadline) < 14*time.Second {
					t.Fatal("wrong read timeout")
				}
				if !slices.Equal(args, tc.want) {
					t.Errorf("wrong arguments: %q", args)
				}
				return []byte(reply), tc.fail
			})
			if calls != 1 || s.screens.ai.snapshot != "retained" {
				t.Fatal("read-only dispatch affected ownership or snapshot")
			}
			if tc.fail != nil {
				const want = "notifications_disabled: enable notifications access in WebUI Device Management to read notifications"
				if out != nil || err == nil || err.Error() != want || deviceRejection("notifications_disabled") != want {
					t.Fatalf("wrong disabled mapping: %v", err)
				}
			} else if err != nil || out == nil || len(out.Content) != 1 || out.Content[0].(*mcp.TextContent).Text != reply {
				t.Fatalf("unexpected result: %v", err)
			}
		})
	}
}

func TestGetNotificationsMCPTransport(t *testing.T) {
	s := transferConsole()
	token := strings.Repeat("e", 64)
	hash := sha256.Sum256([]byte(token))
	s.screens.digest = hash[:]
	handler := s.routes()
	for _, tc := range []struct{ args, message string }{
		{`"since_sec":3601`, "since_sec must be 1..3600"},
		{`"limit":51`, "limit must be 1..50"},
		{`"package_name":"bad"`, "Invalid package name"},
		{`"query":"bad\nline"`, "query must be at most"},
	} {
		body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"device_action","arguments":{"action":"get_notifications",` + tc.args + `}}}`
		req := httptest.NewRequest(http.MethodPost, "https://phone.example/mcp", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("MCP-Protocol-Version", "2025-06-18")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		if w.Code != 200 || !strings.Contains(w.Body.String(), tc.message) {
			t.Errorf("missing MCP validation for %s: %d %s", tc.args, w.Code, w.Body)
		}
	}
}
