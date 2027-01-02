//go:build linux

package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func testScriptStore(t *testing.T, dir string) *scriptStore {
	t.Helper()
	store, err := openScriptStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.close)
	return store
}

func TestScriptStorePersistence(t *testing.T) {
	dir := t.TempDir()
	t.Run("create", func(t *testing.T) {
		store := testScriptStore(t, dir)
		info, err := store.file.Stat()
		if err != nil || info.Mode().Perm() != 0600 || len(store.list()) != 0 {
			t.Fatal("expected an empty private file", err)
		}
		touch, wait := true, 0
		def := scriptDef{Name: "z", Params: []scriptParam{{Name: "q", Default: "Search"}},
			Steps: []scriptStep{{Op: "click_text", Query: "{{q}}", ByTouch: &touch, WaitMS: &wait}}}
		saved, err := store.save(def)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := time.Parse(time.RFC3339, saved.UpdatedAt); err != nil || !strings.HasSuffix(saved.UpdatedAt, "Z") {
			t.Fatalf("invalid timestamp %q", saved.UpdatedAt)
		}
		saved.Params[0].Name = "changed"
		touch, wait = false, 10
		if _, err := store.save(scriptDef{Name: "a", Steps: []scriptStep{{Op: "sleep", MS: 1}}}); err != nil {
			t.Fatal(err)
		}
		list := store.list()
		if len(list) != 2 || list[0].Name != "a" || list[1].Name != "z" || list[1].Params[0].Name != "q" ||
			!*list[1].Steps[0].ByTouch || *list[1].Steps[0].WaitMS != 0 {
			t.Fatalf("wrong order or aliased input: %+v", list)
		}
		*list[1].Steps[0].ByTouch = false
		list[1].Params[0].Default = "modified"
		got, ok := store.get("z")
		if !ok || !*got.Steps[0].ByTouch || got.Params[0].Default != "Search" {
			t.Fatal("list modified stored definition")
		}
		got.Steps[0].Query = "changed"
		*got.Steps[0].WaitMS = 5
		original, _ := store.get("z")
		if original.Steps[0].Query != "{{q}}" || *original.Steps[0].WaitMS != 0 {
			t.Fatal("get modified stored definition")
		}
		got.Title = "updated"
		if _, err := store.save(got); err != nil || len(store.list()) != 2 {
			t.Fatal("overwrite failed", err)
		}
		if !store.delete("a") || store.delete("a") {
			t.Fatal("delete did not distinguish missing scripts")
		}
	})
	store := testScriptStore(t, dir)
	if got, ok := store.get("z"); !ok || got.Title != "updated" || len(store.list()) != 1 || *got.Steps[0].WaitMS != 5 {
		t.Fatal("restart lost saved state", got)
	}
	def := scriptDef{Steps: []scriptStep{{Op: "sleep", MS: 1}}}
	for i := 1; i <= 32; i++ {
		def.Name = strconv.Itoa(i)
		_, err := store.save(def)
		if (err != nil) != (i == 32) {
			t.Fatalf("adding script %d: %v", i+1, err)
		}
	}
	def.Name = "z"
	if _, err := store.save(def); err != nil {
		t.Fatal("overwrite rejected at capacity", err)
	}
}

func TestScriptStoreInvalidState(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "scripts.json")
	for _, bad := range []string{`{"x":`, `{"x":{"name":"x","steps":[{"op":"bad"}]}}`, strings.Repeat(" ", maxScriptBytes+1)} {
		if err := os.WriteFile(path, []byte(bad), 0600); err != nil {
			t.Fatal(err)
		}
		store, err := openScriptStore(dir)
		if err != nil || len(store.list()) != 0 {
			t.Fatal("invalid state must fail closed", err)
		}
		store.close()
		if data, err := os.ReadFile(path); err != nil || string(data) != bad {
			t.Fatal("startup overwrote corrupt state")
		}
	}
	linkDir := t.TempDir()
	if err := os.Symlink(path, filepath.Join(linkDir, "scripts.json")); err != nil {
		t.Fatal(err)
	}
	if store, err := openScriptStore(linkDir); err == nil {
		store.close()
		t.Fatal("followed scripts.json symlink")
	}
	store := testScriptStore(t, t.TempDir())
	big := scriptDef{Name: "big"}
	for range 30 {
		big.Steps = append(big.Steps, scriptStep{Op: "set_clipboard", Text: strings.Repeat("中", 4000)})
	}
	if _, err := store.save(big); err == nil || len(store.list()) != 0 {
		t.Fatal("oversized table was published")
	}
}

func TestScriptValidation(t *testing.T) {
	store := testScriptStore(t, t.TempDir())
	steps := []scriptStep{{Op: "sleep", MS: 1}}
	for _, def := range []scriptDef{
		{Name: "../bad", Steps: steps}, {Name: "bad name", Steps: steps}, {Name: "x"},
		{Name: "x", Title: strings.Repeat("字", 65), Steps: steps},
		{Name: "x", Description: "a\nb", Steps: steps},
		{Name: "x", Params: []scriptParam{{Name: "a"}, {Name: "a"}}, Steps: steps},
		{Name: "x", Params: []scriptParam{{Name: "1a"}}, Steps: steps},
		{Name: "x", Params: []scriptParam{{Name: "a", Default: "\t"}}, Steps: steps},
		{Name: "x", Steps: slices.Repeat(steps, 31)},
	} {
		if _, err := store.save(def); err == nil {
			t.Errorf("accepted invalid script %+v", def)
		}
	}
	negative := -1
	for _, step := range []scriptStep{
		{Op: "shell"}, {Op: "launch_app"}, {Op: "launch_app", Component: "invalid"}, {Op: "open_url", URL: "file:///private"},
		{Op: "open_deeplink", URI: "intent://app"}, {Op: "wait_for_text", Query: "  "},
		{Op: "click_text", Query: "{{unknown}}"}, {Op: "click_text", Query: "{{miss-pelt}}"},
		{Op: "click_text", Query: "OK", Index: -1}, {Op: "set_text", Query: "Key", Text: "x", TimeoutSec: 16},
		{Op: "tap", X: 2560}, {Op: "swipe", DurationMS: 701}, {Op: "key", Key: "shell"},
		{Op: "key", Key: "back", WaitMS: &negative}, {Op: "sleep", MS: 0}, {Op: "sleep", MS: 1, Text: "x"},
		{Op: "force_stop", PackageName: "bad"}, {Op: "install_apk", FileName: "../a.apk"},
		{Op: "set_clipboard", Text: strings.Repeat("😀", 2001)},
	} {
		if _, err := store.save(scriptDef{Name: "x", Steps: []scriptStep{step}}); err == nil {
			t.Errorf("accepted invalid step %s", step.Op)
		}
	}
}

func TestScriptTemplates(t *testing.T) {
	def := scriptDef{Name: "x", Params: []scriptParam{{Name: "q", Required: true}, {Name: "other", Default: "default"}},
		Steps: []scriptStep{{Op: "set_clipboard", Text: "{{q}}-{{other}}-{{q}}"}}}
	for _, supplied := range []map[string]string{nil, {"q": ""}, {"q": "a", "extra": "b"}, {"q": "\r"}, {"q": strings.Repeat("中", 1001)}} {
		if _, err := resolveScriptParams(def, supplied); err == nil {
			t.Error("invalid parameters accepted")
		}
	}
	values, err := resolveScriptParams(def, map[string]string{"q": "{{other}}\n\t$1"})
	if err != nil {
		t.Fatal(err)
	}
	if text, err := renderTemplate(def.Steps[0].Text, values); err != nil || text != "{{other}}\n\t$1-default-{{other}}\n\t$1" {
		t.Fatalf("recursive substitution: %q %v", text, err)
	}
	if _, err := renderTemplate("{{missing}}", values); err == nil {
		t.Fatal("accepted missing value")
	}
	def.Steps = append(def.Steps, scriptStep{Op: "click_text", Query: "{{q}}"})
	if _, err := resolveScriptParams(def, map[string]string{"q": "a\nb"}); err == nil {
		t.Fatal("clipboard exception leaked into another field")
	}
	for _, step := range []scriptStep{
		{Op: "open_deeplink", URI: "javascript:{{q}}"}, {Op: "install_apk", FileName: "../{{q}}.apk"},
		{Op: "open_url", URL: "file:///{{q}}"}, {Op: "force_stop", PackageName: "com..{{q}}"},
	} {
		def.Steps = []scriptStep{step}
		if validateScript(def) == nil {
			t.Fatal("template concealed an invalid literal", step)
		}
	}
}

func TestDeviceActionValidation(t *testing.T) {
	for _, tc := range []struct {
		valid          func(string) bool
		accept, reject []string
	}{
		{validPackageName, []string{"com.example", "A.b_2.Test"}, []string{"", "android", "1a.b", "a.1a", "a..b", "a-b.c", "a." + strings.Repeat("b", 255)}},
		{validAPKFileName, []string{"app.apk", "应用 (1)+测试_2.ApK", strings.Repeat("中", 176) + ".apk"},
			[]string{"", ".apk", "a..b.apk", "a/b.apk", `a\b.apk`, "a\n.apk", "a.zip", strings.Repeat("a", 177) + ".apk"}},
		{validDeepLink, []string{"taobao://item?id=1", "https://example.org/中文", "ab:opaque", "demo:/path"},
			[]string{"", "file:///x", "javascript:alert(1)", "intent://x", "content://x", "android-app://x", "data:text/plain,x",
				"https:///path", "https://:80", "taobao://", "XX://item", "a:b", "app://a b", "app:\n", "ab:" + strings.Repeat("x", 2046)}},
		{validClipboardText, []string{strings.Repeat("😀", 2000)}, []string{strings.Repeat("😀", 2001), "\xff"}},
	} {
		for _, raw := range tc.accept {
			if !tc.valid(raw) {
				t.Errorf("rejected valid input %.50q", raw)
			}
		}
		for _, raw := range tc.reject {
			if tc.valid(raw) {
				t.Errorf("accepted invalid input %.50q", raw)
			}
		}
	}
}

type fakeScriptBridge struct {
	calls  [][]string
	probes []string
	meta   string
	fail   error
}

func (b *fakeScriptBridge) call(ctx context.Context, args ...string) ([]byte, error) {
	b.calls = append(b.calls, args)
	if args[0] == "status" {
		return []byte(`{"visible_top_activity":"com.test/.Top"}`), nil
	}
	return []byte(`{"applied":true}`), b.fail
}

func (b *fakeScriptBridge) observe(ctx context.Context, ws, mode string, readOnly bool, filter, query, format string) ([]byte, string, []byte, string, error) {
	b.probes = append(b.probes, fmt.Sprintf("%s:%s:%t:%s:%s:%s", ws, mode, readOnly, filter, query, format))
	id := ""
	if !readOnly {
		id = "snap" + strconv.Itoa(len(b.probes))
	}
	return []byte(b.meta), id, nil, "", nil
}

func allowScript() error { return nil }

func TestScriptStepFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for _, optional := range []bool{true, false} {
			b := &fakeScriptBridge{meta: `{"controls_count":0,"windows":[]}`}
			r := scriptRunner{bridge: b}
			def := scriptDef{Name: "lookup", Steps: []scriptStep{
				{Op: "sleep", MS: 1},
				{Op: "click_text", Query: "missing", Optional: optional, TimeoutSec: 1},
				{Op: "set_clipboard", Text: "continued"},
			}}
			run, err := r.executeScript(t.Context(), "ai", def, nil, allowScript)
			if err != nil || run.OK != optional || run.StepsTotal != 3 || !run.ObserveAgain ||
				run.TopActivity == nil || *run.TopActivity != "com.test/.Top" || len(run.Results) < 2 {
				t.Fatalf("wrong run result %+v, %v", run, err)
			}
			if item := run.Results[1]; item.Reason != "not_found" || item.Skipped != optional || item.Optional != optional ||
				item.ElapsedMS != 1000 || item.OK || len(b.probes) != 2 {
				t.Fatalf("unexpected timeout %+v, probes %v", item, b.probes)
			}
			if optional {
				if run.FailedStep != 0 || len(run.Results) != 3 || !run.Results[2].OK || len(b.calls) != 2 || b.calls[0][0] != "adb-clipboard" {
					t.Fatal("optional miss stopped the script", run, b.calls)
				}
			} else if run.FailedStep != 2 || run.StepsCompleted != 1 || len(run.Results) != 2 || run.Error == "" || len(b.calls) != 1 || b.calls[0][0] != "status" {
				t.Fatal("required miss did not stop execution", run, b.calls)
			}
		}
	})
}

func TestScriptGuardInterruptsOptionalSteps(t *testing.T) {
	def := scriptDef{Name: "stop", Steps: []scriptStep{{Op: "set_clipboard", Text: "must not run", Optional: true}}}
	b := &fakeScriptBridge{}
	r := scriptRunner{bridge: b}
	checks := 0
	_, err := r.executeScript(t.Context(), "ai", def, nil, func() error {
		checks++
		if checks == 2 {
			return errHeld
		}
		return nil
	})
	if !errors.Is(err, errHeld) || checks != 2 || len(b.calls) != 0 {
		t.Fatal("guard failure was skipped", err, checks, b.calls)
	}
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Millisecond)
		defer cancel()
		def.Steps = append([]scriptStep{{Op: "sleep", MS: 100, Optional: true}}, def.Steps...)
		_, err := r.executeScript(ctx, "ai", def, nil, allowScript)
		if !errors.Is(err, context.DeadlineExceeded) || len(b.calls) != 0 {
			t.Fatal("cancelled sleep was skipped", err, b.calls)
		}
	})
}

func TestScriptActionsAndSnapshots(t *testing.T) {
	b := &fakeScriptBridge{meta: `{"windows":[{"nodes":[
		{"control_id":1,"in_viewport":true},
		{"control_id":2,"clickable":true,"editable":true},
		{"control_id":3,"in_viewport":true,"clickable":true}]},
		{"nodes":[{"control_id":4,"in_viewport":true,"clickable":true},
		{"control_id":5,"in_viewport":true,"editable":true}]}]}`}
	var waits []time.Duration
	r := scriptRunner{bridge: b, waitStable: func(ctx context.Context, ws string, d time.Duration, seq *uint64) (string, *string, bool) {
		waits = append(waits, d)
		return "stable", nil, false
	}}
	touch, accessibility, zero := true, false, 0
	def := scriptDef{Name: "all", Params: []scriptParam{{Name: "q", Required: true}}, Steps: []scriptStep{
		{Op: "launch_app", Component: "com.test/.Main"},
		{Op: "open_url", URL: "https://example.org/{{q}}"},
		{Op: "open_deeplink", URI: "taobao://item"},
		{Op: "wait_for_text", Query: "{{q}}"},
		{Op: "click_text", Query: "OK"},
		{Op: "click_text", Query: "OK", Index: 1, ByTouch: &touch, WaitMS: &zero},
		{Op: "click_text", Query: "OK", ByTouch: &accessibility, WaitMS: &zero},
		{Op: "set_text", Query: "Search", Text: "{{q}}"},
		{Op: "tap", X: 2559, Y: 1},
		{Op: "swipe", X1: 30, Y1: 50, X2: 70, Y2: 90, DurationMS: 700, WaitMS: &zero},
		{Op: "key", Key: "back", WaitMS: &zero},
		{Op: "force_stop", PackageName: "com.test"},
		{Op: "install_apk", FileName: "测试 (1).apk"},
		{Op: "set_clipboard", Text: "{{q}}"},
	}}
	run, err := r.executeScript(t.Context(), "human", def, map[string]string{"q": "value"}, allowScript)
	if err != nil || !run.OK || run.StepsCompleted != len(def.Steps) {
		t.Fatalf("run failed: %+v %v", run, err)
	}
	want := [][]string{
		{"ai-launch", "human", "com.test/.Main"},
		{"ai-open-url", "human", "https://example.org/value"},
		{"adb-deeplink", "human", "taobao://item"},
		{"ai-action", "human", "snap2", "click", "3", ""},
		{"ai-action", "human", "snap3", "click_touch", "4", ""},
		{"ai-action", "human", "snap4", "click_a11y", "3", ""},
		{"ai-action", "human", "snap5", "set_text", "5", "value"},
		{"ai-action", "human", "snap6", "tap", "2559,1", ""},
		{"ai-action", "human", "snap7", "swipe", "30,50,70,90,700", ""},
		{"ai-action", "human", "snap8", "key", "back", ""},
		{"adb-force-stop", "human", "com.test"},
		{"adb-install-apk", "测试 (1).apk"},
		{"adb-clipboard", "set", "value"},
		{"status", "human"},
	}
	if !slices.EqualFunc(b.calls, want, slices.Equal[[]string]) {
		t.Fatalf("wrong bridge calls: %v", b.calls)
	}
	if !slices.Equal(waits, []time.Duration{800 * time.Millisecond, 600 * time.Millisecond, 1500 * time.Millisecond}) ||
		b.probes[0] != "human:controls:true:all:value:jpeg" || b.probes[1] != "human:controls:false:all:OK:jpeg" ||
		b.probes[5] != "human:controls:false:interactive::jpeg" {
		t.Fatal("wrong wait or observation", waits, b.probes)
	}
}

func TestScriptPreflightAndSanitizedFailure(t *testing.T) {
	b := &fakeScriptBridge{fail: bridgeRejection("IOException: APK install failed: secret\nstack")}
	r := scriptRunner{bridge: b}
	def := scriptDef{Name: "test", Params: []scriptParam{{Name: "file"}}, Steps: []scriptStep{
		{Op: "install_apk", FileName: "ok.apk"}, {Op: "install_apk", FileName: "{{file}}"},
	}}
	if _, err := r.executeScript(t.Context(), "ai", def, map[string]string{"file": "../bad.apk"}, allowScript); err == nil || len(b.calls) != 0 {
		t.Fatal("invalid late parameter allowed an earlier write")
	}
	run, err := r.executeScript(t.Context(), "ai", def, map[string]string{"file": "good.apk"}, allowScript)
	if err != nil || run.OK || run.FailedStep != 1 || run.Results[0].Reason != "APK install failed" || strings.Contains(run.Error, "secret") {
		t.Fatal("bridge exception not sanitized", run, err)
	}
}

const scriptTestOrigin = "https://127.0.0.1:8443"

func scriptTestRequest(t *testing.T, handler http.Handler, path, body string, paired bool, want int, origins ...string) string {
	t.Helper()
	method := "POST"
	if body == "" {
		method = "GET"
	}
	// Like net/http, cancel the request context as soon as the handler returns.
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	req := httptest.NewRequestWithContext(ctx, method, scriptTestOrigin+path, strings.NewReader(body))
	for _, from := range origins {
		if from != "" {
			req.Header.Add("Origin", from)
		}
	}
	req.Header.Set("Content-Type", "application/json")
	if paired {
		req.AddCookie(&http.Cookie{Name: cookieName, Value: "paired"})
	}
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if w.Code != want {
		t.Fatalf("%s: got %d want %d: %s", path, w.Code, want, w.Body.String())
	}
	return w.Body.String()
}

func TestScriptsHTTP(t *testing.T) {
	store := testScriptStore(t, t.TempDir())
	s := &console{address: "127.0.0.1:8443", screens: &workspaces{human: workspaceState{manual: true}},
		token: "paired", tokenExpiry: time.Now().Add(time.Hour)}
	handler := s.routes()
	const origin = scriptTestOrigin
	request := func(path, body string, paired bool, from string, want int) string {
		t.Helper()
		return scriptTestRequest(t, handler, "/api/scripts"+path, body, paired, want, from)
	}
	const del = `{"name":"demo"}`
	const run = `{"name":"demo","workspace":"human"}`
	request("", "", false, "", 401)
	request("/delete", del, false, origin, 401)
	request("/run", run, false, origin, 401)
	request("", "", true, "", 503)
	request("/delete", del, true, origin, 503)
	request("/run", run, true, origin, 503)
	s.scripts = store
	if _, err := store.save(scriptDef{Name: "demo", Steps: []scriptStep{{Op: "sleep", MS: 1}}}); err != nil {
		t.Fatal(err)
	}
	request("", "", true, "https://other.invalid", 403)
	request("/delete", del, true, "https://other.invalid", 403)
	request("/delete", del, true, "", 403)
	request("/delete", del+strings.Repeat(" ", 512), true, origin, 400)
	request("/run", run+strings.Repeat(" ", 16<<10), true, origin, 400)
	var list struct {
		Scripts []scriptDef `json:"scripts"`
	}
	if json.Unmarshal([]byte(request("", "", true, "", 200)), &list) != nil || len(list.Scripts) != 1 || list.Scripts[0].Name != "demo" {
		t.Fatal("unexpected script list", list)
	}
	if msg := request("/run", `{"name":"demo","workspace":"ai"}`, true, origin, 409); !strings.Contains(msg, "Take over this screen") {
		t.Fatal(msg)
	}
	s.screens.human.ops.Lock()
	msg := request("/run", run, true, origin, 409)
	s.screens.human.ops.Unlock()
	if !strings.Contains(msg, "Workspace is busy") {
		t.Fatal(msg)
	}
	request("/run", `{"name":"demo","workspace":"human","timeout_sec":4}`, true, origin, 400)
	request("/run", `{"name":"demo","workspace":"human","params":{"unknown":"param"}}`, true, origin, 400)
	if s.screens.human.cancel != nil {
		t.Fatal("cancel not cleared on invalid parameters")
	}
	if body := request("/run", run, true, origin, 200); !strings.Contains(body, `"steps_completed":1`) {
		t.Fatal(body)
	}
	if runs := scriptTestRuns(t, handler); len(runs) != 1 || runs[0].Actor != "web" || runs[0].Status != "succeeded" || len(runs[0].Logs) != 1 {
		t.Fatal("missing synchronous history", runs)
	}
	if body := request("/delete", del, true, origin, 200); !strings.Contains(body, `"deleted":true`) {
		t.Fatal(body)
	}
	request("/delete", del, true, origin, 404)
	request("/run", run, true, origin, 404)
	if body := request("", "", true, "", 200); strings.TrimSpace(body) != `{"scripts":[]}` {
		t.Fatal(body)
	}
}

func TestTasksHTTP(t *testing.T) {
	s := &console{address: "127.0.0.1:8443", token: "paired", tokenExpiry: time.Now().Add(time.Hour),
		screens: &workspaces{human: workspaceState{manual: true, switching: true}}}
	handler := s.routes()
	scriptTestRequest(t, handler, "/api/tasks", "", false, 401)
	scriptTestRequest(t, handler, "/api/tasks", "", true, 403, "https://other.invalid")
	scriptTestRequest(t, handler, "/api/tasks", "", true, 403, scriptTestOrigin, scriptTestOrigin)
	for _, tc := range []struct {
		action, body, message string
		invalid               []string
	}{
		{"focus", `{"workspace":"ai","task_id":1}`, "switch tasks", []string{
			`{"workspace":"other","task_id":1}`, `{"workspace":"ai","task_id":0}`, `{"workspace":"ai","task_id":-1}`,
		}},
		{"close", `{"workspace":"ai","task_id":2,"mode":"force"}`, "close tasks", []string{
			`{"workspace":"other","task_id":1,"mode":"close"}`, `{"workspace":"ai","task_id":0,"mode":"close"}`,
			`{"workspace":"ai","task_id":1}`, `{"workspace":"ai","task_id":1,"mode":"other"}`,
		}},
		{"clear", `{"workspace":"ai"}`, "clear tasks", []string{`{"workspace":"other"}`, `{"workspace":"ai","task_id":1}`}},
	} {
		path := "/api/tasks/" + tc.action
		scriptTestRequest(t, handler, path, tc.body, false, 401, scriptTestOrigin)
		scriptTestRequest(t, handler, path, tc.body, true, 403, "https://other.invalid")
		for _, body := range tc.invalid {
			scriptTestRequest(t, handler, path, body, true, 400, scriptTestOrigin)
		}
		for _, body := range []string{tc.body, strings.Replace(tc.body, `"ai"`, `"human"`, 1)} {
			msg := scriptTestRequest(t, handler, path, body, true, 409, scriptTestOrigin)
			if !strings.Contains(msg, "Take over this screen to "+tc.message) {
				t.Fatal(msg)
			}
		}
	}
	scriptTestRequest(t, handler, "/api/tasks/close", `{"workspace":"ai","task_id":1,"mode":"close"}`, true, 409, scriptTestOrigin)
}

func TestScriptRunTracker(t *testing.T) {
	runs := (&console{}).scriptRuns()
	def := scriptDef{Name: "demo", Steps: []scriptStep{{Op: "sleep", MS: 1}, {Op: "key", Key: "home"}}}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	old := runs.start("web", "human", def, cancel)
	for i := 0; i < 12; i++ {
		def.Name = strconv.Itoa(i)
		rec := runs.start("mcp", "ai", def, nil)
		top := "app/.Top"
		first := scriptStepResult{Step: 1, Op: "sleep", OK: true, Detail: map[string]any{"nested": []any{map[string]any{"v": 1}}}}
		runs.stepDone(rec.RunID, first)
		runs.stepStart(rec.RunID, 2, "key")
		runs.finish(rec.RunID, "failed", scriptRunResult{TopActivity: &top, StepsCompleted: 1, FailedStep: 2, Error: "failure",
			Results: []scriptStepResult{first, {Step: 2, Op: "key", Reason: "failure"}}}, "")
	}
	history := runs.list()
	if len(history) != 12 || history[0].Script != "11" || history[11].Script != "0" || history[0].FailedStep != 2 ||
		history[0].Status != "failed" || history[0].Error != "failure" || len(history[0].Logs) != 2 || history[0].CurrentOp != "" {
		t.Fatal("incorrect history", history)
	}
	*history[0].TopActivity = "changed"
	history[0].Logs[0].Detail["nested"].([]any)[0].(map[string]any)["v"] = 2
	history[0].Logs[1].Reason = "changed"
	if got := runs.list()[0]; *got.TopActivity != "app/.Top" || got.Logs[0].Detail["nested"].([]any)[0].(map[string]any)["v"] != 1 ||
		got.Logs[1].Reason != "failure" {
		t.Fatal("history was not a deep copy", got)
	}
	if id, _, ok := runs.stopWeb("", "human"); !ok || id != old.RunID || ctx.Err() == nil {
		t.Fatal("evicting history disabled cancellation")
	}
	runs.finish(old.RunID, "stopped", scriptRunResult{}, "")
	if _, _, ok := runs.stopWeb(old.RunID, ""); ok {
		t.Fatal("active cancellation survived finish")
	}
	ai := runs.start("mcp", "ai", def, nil)
	for i := 0; i < 12; i++ {
		short := runs.start("web", "human", def, nil)
		runs.finish(short.RunID, "succeeded", scriptRunResult{OK: true}, "")
	}
	if id, actor, stopped := runs.stopWeb(ai.RunID, ""); id != ai.RunID || actor != "mcp" || stopped {
		t.Fatal("evicting history lost MCP ownership")
	}
	runs.finish(ai.RunID, "stopped", scriptRunResult{}, "")
}

func TestSaveScriptHTTP(t *testing.T) {
	dir := t.TempDir()
	s := &console{address: "127.0.0.1:8443", screens: &workspaces{}, token: "paired", tokenExpiry: time.Now().Add(time.Hour)}
	handler := s.routes()
	const path = "/api/scripts/save"
	const body = `{"script":{"name":"demo","title":"Demo","steps":[{"op":"sleep","ms":10}]}}`
	scriptTestRequest(t, handler, path, body, false, 401, scriptTestOrigin)
	scriptTestRequest(t, handler, path, body, true, 403, "https://other.invalid")
	scriptTestRequest(t, handler, path, body, true, 403)
	scriptTestRequest(t, handler, path, body, true, 503, scriptTestOrigin)
	s.scripts = testScriptStore(t, dir)
	for _, bad := range []string{`{}`, `{"script":null}`, `{"script":{"name":"demo","steps":[{"op":"bad"}]}}`, body + strings.Repeat(" ", 64<<10)} {
		scriptTestRequest(t, handler, path, bad, true, 400, scriptTestOrigin)
	}
	var saved struct {
		Saved  bool      `json:"saved"`
		Script scriptDef `json:"script"`
	}
	response := scriptTestRequest(t, handler, path, body, true, 200, scriptTestOrigin)
	if json.Unmarshal([]byte(response), &saved) != nil || !saved.Saved || saved.Script.Name != "demo" || saved.Script.UpdatedAt == "" {
		t.Fatal(response)
	}
	s.scripts.close()
	scriptTestRequest(t, handler, path, body, true, 503, scriptTestOrigin)
	s.scripts = testScriptStore(t, dir)
	var list struct {
		Scripts []scriptDef `json:"scripts"`
	}
	response = scriptTestRequest(t, handler, "/api/scripts", "", true, 200)
	if json.Unmarshal([]byte(response), &list) != nil || len(list.Scripts) != 1 || list.Scripts[0].Name != "demo" ||
		list.Scripts[0].Title != "Demo" || len(list.Scripts[0].Steps) != 1 || list.Scripts[0].Steps[0].MS != 10 {
		t.Fatal("saved script missing after reopening store", response)
	}
}

func scriptTestRuns(t *testing.T, handler http.Handler) []scriptRunRecord {
	t.Helper()
	var list struct {
		Runs []scriptRunRecord `json:"runs"`
	}
	body := scriptTestRequest(t, handler, "/api/scripts/runs", "", true, 200)
	if json.Unmarshal([]byte(body), &list) != nil || list.Runs == nil {
		t.Fatal("invalid run history", body)
	}
	return list.Runs
}

func TestAsyncScriptsHTTP(t *testing.T) {
	store := testScriptStore(t, t.TempDir())
	for _, def := range []scriptDef{
		{Name: "demo", Title: "Demo", Steps: []scriptStep{{Op: "sleep", MS: 10}, {Op: "sleep", MS: 20}}},
		{Name: "slow", Steps: []scriptStep{{Op: "sleep", MS: 30000}}},
		{Name: "template", Params: []scriptParam{{Name: "key", Required: true}}, Steps: []scriptStep{{Op: "key", Key: "{{key}}"}}},
	} {
		if _, err := store.save(def); err != nil {
			t.Fatal(err)
		}
	}
	synctest.Test(t, func(t *testing.T) {
		s := &console{address: "127.0.0.1:8443", scripts: store, screens: &workspaces{human: workspaceState{manual: true, snapshot: "old"}},
			token: "paired", tokenExpiry: time.Now().Add(time.Hour)}
		handler := s.routes()
		post := func(path, body string, want int) string {
			t.Helper()
			return scriptTestRequest(t, handler, "/api/scripts/"+path, body, true, want, scriptTestOrigin)
		}
		start := func(name string) string {
			t.Helper()
			body := post("run", fmt.Sprintf(`{"workspace":"human","name":%q,"async":true}`, name), 202)
			var accepted struct {
				Accepted bool            `json:"accepted"`
				RunID    string          `json:"run_id"`
				Run      scriptRunRecord `json:"run"`
			}
			if json.Unmarshal([]byte(body), &accepted) != nil || !accepted.Accepted || accepted.RunID == "" ||
				accepted.Run.RunID != accepted.RunID || accepted.Run.Status != "running" || accepted.Run.Logs == nil || len(accepted.Run.Logs) != 0 {
				t.Fatal("invalid acceptance", body)
			}
			synctest.Wait()
			return accepted.RunID
		}
		const slow = `{"workspace":"human","name":"slow","async":true}`
		const stop = `{"workspace":"human"}`
		scriptTestRequest(t, handler, "/api/scripts/runs", "", false, 401)
		scriptTestRequest(t, handler, "/api/scripts/runs", "", true, 403, "https://other.invalid")
		scriptTestRequest(t, handler, "/api/scripts/runs", "", true, 403, scriptTestOrigin, scriptTestOrigin)
		scriptTestRequest(t, handler, "/api/scripts/run", slow, false, 401, scriptTestOrigin)
		scriptTestRequest(t, handler, "/api/scripts/stop", stop, false, 401, scriptTestOrigin)
		scriptTestRequest(t, handler, "/api/scripts/stop", stop, true, 403)
		post("stop", `{}`, 400)
		post("stop", `{"workspace":"other"}`, 400)
		post("stop", stop, 404)
		post("run", `{"workspace":"ai","name":"demo","async":true}`, 409)
		post("run", `{"workspace":"human","name":"missing","async":true}`, 404)
		post("run", `{"workspace":"human","name":"template","async":true}`, 400)
		post("run", `{"workspace":"human","name":"template","params":{"key":"bad"},"async":true}`, 400)
		if runs := scriptTestRuns(t, handler); len(runs) != 0 {
			t.Fatal("preflight created a run", runs)
		}

		id := start("demo")
		a := &s.screens.human
		if a.cancel == nil || !s.webScripts[a] || a.snapshot != "" {
			t.Fatal("missing workspace binding")
		}
		post("run", slow, 409)
		time.Sleep(15 * time.Millisecond)
		synctest.Wait()
		runs := scriptTestRuns(t, handler)
		if len(runs) != 1 || runs[0].RunID != id || runs[0].Title != "Demo" || runs[0].Actor != "web" || runs[0].WorkspaceID != "human" ||
			runs[0].Status != "running" || runs[0].CurrentStep != 2 || runs[0].CurrentOp != "sleep" || runs[0].StepsCompleted != 1 ||
			runs[0].StepsTotal != 2 || runs[0].ElapsedMS != 15 || len(runs[0].Logs) != 1 || !runs[0].Logs[0].OK {
			t.Fatal("missing live progress", runs)
		}
		time.Sleep(15 * time.Millisecond)
		synctest.Wait()
		runs = scriptTestRuns(t, handler)
		if len(runs) != 1 || runs[0].RunID != id || runs[0].Status != "succeeded" || runs[0].StepsCompleted != 2 ||
			runs[0].CurrentStep != 0 || runs[0].CurrentOp != "" || runs[0].FinishedAt == "" || runs[0].ElapsedMS != 30 ||
			len(runs[0].Logs) != 2 || !runs[0].Logs[1].OK || runs[0].Logs[1].Step != 2 {
			t.Fatal("wrong final result", runs)
		}

		for _, byID := range []bool{true, false} {
			id := start("slow")
			post("stop", `{"run_id":"missing","workspace":"human"}`, 404)
			target := stop
			if byID {
				target = fmt.Sprintf(`{"run_id":%q}`, id)
			}
			before := time.Now()
			body := post("stop", target, 200)
			synctest.Wait()
			runs = scriptTestRuns(t, handler)
			if !strings.Contains(body, `"stopped":true`) || !strings.Contains(body, id) || runs[0].RunID != id ||
				runs[0].Status != "stopped" || time.Since(before) != 0 || a.cancel != nil || s.webScripts[a] || !a.ops.TryLock() {
				t.Fatal("stop did not immediately release the workspace", body, runs)
			}
			a.ops.Unlock()
			post("stop", target, 404)
		}

		service, shutdown := context.WithCancel(t.Context())
		s.ctx = service
		id = start("slow")
		shutdown()
		synctest.Wait()
		if got := scriptTestRuns(t, handler)[0]; got.RunID != id || got.Status != "stopped" || a.cancel != nil {
			t.Fatal("service shutdown did not cancel the background script", got)
		}

		s.ctx = t.Context()
		s.tokenExpiry = time.Now().Add(time.Second)
		id = start("slow")
		time.Sleep(time.Second)
		synctest.Wait()
		scriptTestRequest(t, handler, "/api/scripts/runs", "", true, 401)
		if got := s.scriptRuns().list()[0]; got.RunID != id || got.Status == "running" || got.ElapsedMS != 1000 || a.cancel != nil {
			t.Fatal("background script outlived the login deadline", got)
		}
	})
}

func TestScriptWebLogoutCancelsSleep(t *testing.T) {
	store := testScriptStore(t, t.TempDir())
	if _, err := store.save(scriptDef{Name: "slow", Steps: []scriptStep{{Op: "sleep", MS: 30000, Optional: true}}}); err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		s := &console{scripts: store, screens: &workspaces{human: workspaceState{manual: true}}, token: "paired", tokenExpiry: time.Now().Add(time.Hour)}
		req := httptest.NewRequest("POST", "/api/scripts/run", strings.NewReader(`{"workspace":"human","name":"slow"}`))
		req.AddCookie(&http.Cookie{Name: cookieName, Value: s.token})
		w := httptest.NewRecorder()
		start := time.Now()
		go s.runScriptHTTP(w, req)
		synctest.Wait()
		if s.screens.human.cancel == nil {
			t.Fatal("missing cancellation binding")
		}
		// A manual display may concurrently serve an unrelated MCP read.
		other, cancel := context.WithCancel(t.Context())
		defer cancel()
		s.mu.Lock()
		s.screens.ai.manual, s.screens.ai.cancel = true, cancel
		s.endBrowserLocked()
		s.mu.Unlock()
		synctest.Wait()
		if time.Since(start) != 0 || w.Code != 401 || s.screens.human.cancel != nil || other.Err() != nil || !s.screens.human.ops.TryLock() {
			t.Fatal("logout did not immediately release script", w.Code)
		}
		s.screens.human.ops.Unlock()
	})
}

func TestScriptMCPInterruption(t *testing.T) {
	store := testScriptStore(t, t.TempDir())
	if _, err := store.save(scriptDef{Name: "slow", Steps: []scriptStep{{Op: "sleep", MS: 30000, Optional: true}}}); err != nil {
		t.Fatal(err)
	}
	for _, reason := range []string{"takeover", "revocation"} {
		t.Run(reason, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				token := strings.Repeat("a", 64)
				hash := sha256.Sum256([]byte(token))
				s := &console{address: "127.0.0.1:8443", scripts: store, token: "paired", tokenExpiry: time.Now().Add(time.Hour),
					screens: &workspaces{digest: hash[:], ai: workspaceState{revision: 1, snapshot: "old"}}}
				handler := s.routes()
				req := &mcp.CallToolRequest{Extra: &mcp.RequestExtra{Header: make(http.Header)}}
				req.Extra.Header.Set("Authorization", "Bearer "+token)
				req.Extra.Header.Set(admissionHeader("ai"), "1")
				start := time.Now()
				done := make(chan error, 1)
				go func() {
					_, _, err := s.runScriptTool(t.Context(), req, runScriptArgs{Name: "slow"})
					done <- err
				}()
				synctest.Wait()
				a := &s.screens.ai
				if a.cancel == nil || a.snapshot != "" {
					t.Fatal("script did not acquire the workspace")
				}
				runs := scriptTestRuns(t, handler)
				if len(runs) != 1 || runs[0].Actor != "mcp" || runs[0].Status != "running" ||
					runs[0].WorkspaceID != "ai" || runs[0].CurrentStep != 1 || runs[0].CurrentOp != "sleep" {
					t.Fatal("missing live MCP script", runs)
				}
				for _, target := range []string{`{"workspace":"ai"}`, fmt.Sprintf(`{"run_id":%q}`, runs[0].RunID)} {
					body := scriptTestRequest(t, handler, "/api/scripts/stop", target, true, 409, scriptTestOrigin)
					if !strings.Contains(body, "Take over this screen to stop an AI script") {
						t.Fatal(body)
					}
				}
				synctest.Wait()
				if len(done) != 0 {
					t.Fatal("stop endpoint cancelled an MCP script")
				}
				s.mu.Lock()
				if reason == "takeover" {
					a.switching = true
					a.revision++
				} else {
					s.screens.digest = nil
				}
				a.invalidate()
				s.mu.Unlock()
				err := <-done
				if err == nil || !strings.Contains(err.Error(), "access_changed") || time.Since(start) != 0 || a.cancel != nil || !a.ops.TryLock() {
					t.Fatal("script did not release the workspace immediately", err)
				}
				a.ops.Unlock()
				if history := scriptTestRuns(t, handler); len(history) != 1 || history[0].RunID != runs[0].RunID || history[0].Status != "stopped" {
					t.Fatal("missing MCP interruption", history)
				}
			})
		})
	}
}

func TestDeviceRejectionMessages(t *testing.T) {
	for _, prefix := range []string{"Protected system package", "Invalid package", "Invalid APK", "APK install", "Download directory", "Clipboard", "Invalid deep link"} {
		if got := deviceRejection("IOException: " + prefix + ": private\nstack"); got != prefix {
			t.Errorf("unexpected device error %q", got)
		}
	}
	if got := deviceRejection("IOException: unrelated stack mentioning Clipboard"); got != "" {
		t.Fatalf("exposed unrelated failure: %q", got)
	}
}

func TestScriptMCP(t *testing.T) {
	token := strings.Repeat("c", 64)
	digest := sha256.Sum256([]byte(token))
	s := &console{address: "127.0.0.1:8443", token: "paired", tokenExpiry: time.Now().Add(time.Hour),
		screens: &workspaces{digest: digest[:], ai: workspaceState{revision: 1}, human: workspaceState{manual: true}}}
	handler := s.routes()
	call := func(tool, arguments string, wantErr bool, fragment string) {
		t.Helper()
		body := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":%q,"arguments":%s}}`, tool, arguments)
		req := httptest.NewRequest("POST", "https://"+s.address+"/mcp", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("MCP-Protocol-Version", "2025-06-18")
		req.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		var reply struct {
			Result mcp.CallToolResult `json:"result"`
		}
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &reply) != nil || reply.Result.IsError != wantErr ||
			len(reply.Result.Content) == 0 || !strings.Contains(reply.Result.Content[0].(*mcp.TextContent).Text, fragment) {
			t.Fatalf("%s: %d %s", tool, w.Code, w.Body.String())
		}
	}
	call("manage_script", `{"action":"list"}`, true, "script store unavailable")
	call("run_script", `{"name":"missing"}`, true, "script store unavailable")
	s.scripts = testScriptStore(t, t.TempDir())
	call("manage_script", `{"action":"save","script":{"name":"demo","params":[{"name":"q","required":true}],"steps":[{"op":"sleep","ms":1}]}}`, false, `"saved":true`)
	call("manage_script", `{"workspace":"human","action":"get","name":"demo"}`, false, "demo")
	call("manage_script", `{"workspace":"human","action":"delete","name":"demo"}`, true, "human_intervention")
	call("run_script", `{"name":"demo"}`, true, "missing required parameter")
	call("run_script", `{"name":"demo","params":{"q":"value"},"timeout_sec":5}`, false, `"steps_completed":1`)
	if runs := scriptTestRuns(t, handler); len(runs) != 1 || runs[0].Actor != "mcp" || runs[0].Status != "succeeded" ||
		runs[0].Script != "demo" || runs[0].StepsCompleted != 1 || len(runs[0].Logs) != 1 || !runs[0].Logs[0].OK {
		t.Fatal("missing completed MCP script", runs)
	}
	call("run_script", `{"name":"demo","timeout_sec":61}`, true, "5..60")
	call("manage_script", `{"action":"delete","name":"demo"}`, false, `"deleted":true`)
	call("manage_script", `{"action":"save","script":{"name":"nested","schedule":{"enabled":true,"cron":"0 9 * * 1-5"},"steps":[
		{"op":"if_text","query":"first","then_steps":[{"op":"if_text","query":"second","else_steps":[
			{"op":"extract_text","save_as":"label","retry":1,"retry_delay_ms":200}]}]},
		{"op":"set_clipboard","text":"{{label}}"}]}}`, false, `"saved":true`)
	call("manage_script", `{"action":"get","name":"nested"}`, false, `"save_as":"label"`)
	call("run_script", `{"name":"demo"}`, true, "script not found")
	call("device_action", `{"workspace":"human","action":"list_packages","query":"\n"}`, true, "Invalid package query")
	call("device_action", `{"workspace":"human","action":"force_stop","package_name":"com.example"}`, true, "human_intervention")
	call("device_action", `{"action":"install_apk","file_name":"../bad.apk"}`, true, "Invalid APK filename")
	call("device_action", `{"action":"open_deeplink","uri":"intent://invalid"}`, true, "Invalid deep link")
	call("device_action", `{"action":"set_clipboard"}`, true, "text is required")
}

func TestScriptBranchValidationAndClone(t *testing.T) {
	leaf := []scriptStep{{Op: "sleep", MS: 1}}
	branch := scriptStep{Op: "if_text", Query: "q", ThenSteps: leaf}
	nested := scriptStep{Op: "if_text", Query: "q", ElseSteps: []scriptStep{branch}}
	for _, step := range []scriptStep{
		{Op: "extract_text"}, {Op: "extract_text", SaveAs: "1bad"},
		{Op: "extract_text", SaveAs: "x", Index: 21}, {Op: "extract_text", SaveAs: "x", Query: "\n"},
		{Op: "extract_text", SaveAs: "x", Retry: -1}, {Op: "extract_text", SaveAs: "x", Retry: 6},
		{Op: "extract_text", SaveAs: "x", RetryDelayMS: 199}, {Op: "extract_text", SaveAs: "x", RetryDelayMS: 5001},
		{Op: "if_text", Query: "q"}, {Op: "if_text", Query: " ", ElseSteps: leaf},
		{Op: "if_text", Query: "q", Retry: 1, ThenSteps: leaf}, {Op: "if_text", Query: "q", TimeoutSec: 11, ThenSteps: leaf},
		{Op: "if_text", Query: "q", ThenSteps: slices.Repeat(leaf, 17)},
		{Op: "if_text", Query: "q", ElseSteps: slices.Repeat(leaf, 17)},
		{Op: "if_text", Query: "q", ThenSteps: []scriptStep{nested}},
		{Op: "if_text", Query: "q", ElseSteps: []scriptStep{{Op: "set_clipboard", Text: "{{missing}}"}}},
		{Op: "sleep", MS: 1, ThenSteps: leaf}, {Op: "tap", SaveAs: "x"},
	} {
		if err := validateScript(scriptDef{Name: "bad", Steps: []scriptStep{step}}); err == nil {
			t.Errorf("accepted invalid step %+v", step)
		}
	}
	def := scriptDef{Name: "ok", Steps: []scriptStep{nested, {Op: "extract_text", SaveAs: "x", Index: 20, Retry: 5, RetryDelayMS: 5000}}}
	if err := validateScript(def); err != nil {
		t.Fatal(err)
	}
	// Count both sides even though at most one side will actually run.
	wide := scriptStep{Op: "if_text", Query: "q", ThenSteps: slices.Repeat(leaf, 16), ElseSteps: slices.Repeat(leaf, 16)}
	def.Steps = []scriptStep{wide, wide}
	def.Steps[1].ElseSteps = def.Steps[1].ElseSteps[:14]
	if err := validateScript(def); err != nil {
		t.Fatal("64 steps", err)
	}
	def.Steps = append(def.Steps, leaf...)
	if err := validateScript(def); err == nil {
		t.Fatal("accepted 65 steps")
	}

	touch, wait := true, 10
	def.Steps = []scriptStep{{Op: "if_text", Query: "q", ThenSteps: []scriptStep{branch},
		ElseSteps: []scriptStep{{Op: "click_text", Query: "ok", ByTouch: &touch, WaitMS: &wait}}}}
	def.Schedule = &scriptSchedule{Cron: "* * * * *", Params: map[string]string{"x": "foo"}}
	copy := def.clone()
	copy.Steps[0].ThenSteps[0].ThenSteps[0].MS = 2
	*copy.Steps[0].ElseSteps[0].ByTouch = false
	*copy.Steps[0].ElseSteps[0].WaitMS = 11
	copy.Schedule.Cron = ""
	copy.Schedule.Params["x"] = "bad"
	if leaf[0].MS != 1 || !touch || wait != 10 || def.Schedule.Cron == "" || def.Schedule.Params["x"] != "foo" {
		t.Fatal("clone aliases branches or schedule")
	}
}

type scriptedObservations struct {
	fakeScriptBridge
	frames []string
}

func (b *scriptedObservations) observe(ctx context.Context, ws, mode string, readOnly bool, filter, query, format string) ([]byte, string, []byte, string, error) {
	if len(b.frames) != 0 {
		b.meta, b.frames = b.frames[0], b.frames[1:]
	}
	return b.fakeScriptBridge.observe(ctx, ws, mode, readOnly, filter, query, format)
}

func TestScriptBranchesAndExtraction(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := &scriptedObservations{frames: []string{
			`{"windows":[]}`, `{"controls_count":1}`, `{"windows":[]}`,
			`{"windows":[{"controls":[{"text":"hidden","password":true},{"text":"off","in_viewport":false},{"text":" "},{"text":"first"}]},
			{"nodes":[{"description":"{{other}}","in_viewport":true}]}]}`,
			`{"windows":[]}`,
		}}
		r := scriptRunner{bridge: b}
		write := scriptStep{Op: "set_clipboard", Text: "unexpected"}
		def := scriptDef{Name: "branch", Params: []scriptParam{{Name: "other", Default: "OK"}, {Name: "out", Default: "initial"}},
			Steps: []scriptStep{
				{Op: "if_text", Query: "{{other}}", TimeoutSec: 2, ThenSteps: []scriptStep{
					{Op: "if_text", Query: "inner", ThenSteps: []scriptStep{write}, ElseSteps: []scriptStep{
						{Op: "extract_text", Query: "target", Index: 1, SaveAs: "out"},
					}},
				}, ElseSteps: []scriptStep{write}},
				{Op: "if_text", Query: "{{out}}", ThenSteps: []scriptStep{write}},
				{Op: "set_clipboard", Text: "{{out}}-{{other}}"},
			}}
		run, err := r.executeScript(t.Context(), "ai", def, nil, allowScript)
		if err != nil || !run.OK || run.StepsTotal != 5 || run.StepsCompleted != 5 || len(run.Results) != 5 || run.ElapsedMS != 600 {
			t.Fatal("wrong branch execution", run, err)
		}
		for i, want := range map[int]string{0: "then", 1: "else", 3: "none"} {
			if item := run.Results[i]; item.Detail["branch"] != want || item.Detail["matched"] != (want == "then") || !item.OK || item.Step != i+1 {
				t.Fatalf("wrong conditional result %+v", item)
			}
		}
		if !slices.Equal(b.probes, []string{"ai:controls:true:all:OK:jpeg", "ai:controls:true:all:OK:jpeg", "ai:controls:true:all:inner:jpeg",
			"ai:controls:true:all:target:jpeg", "ai:controls:true:all:{{other}}:jpeg"}) {
			t.Fatal("wrong queries", b.probes)
		}
		if run.Outputs["out"] != "{{other}}" || run.Results[2].Detail["save_as"] != "out" || run.Results[2].Detail["value"] != "{{other}}" ||
			len(b.calls) != 2 || !slices.Equal(b.calls[0], []string{"adb-clipboard", "set", "{{other}}-OK"}) {
			t.Fatal("output was lost or expanded again", run, b.calls)
		}
		tracker := &scriptRunTracker{}
		rec := tracker.start("mcp", "ai", def, nil)
		tracker.complete(rec.RunID, run, nil)
		run.Outputs["out"] = "mutated"
		history := tracker.list()
		if history[0].Outputs["out"] != "{{other}}" || history[0].StepsTotal != 5 {
			t.Fatal(history)
		}
		history[0].Outputs["out"] = "modified"
		if tracker.list()[0].Outputs["out"] != "{{other}}" {
			t.Fatal("outputs leaked through list")
		}
	})
}

func TestScriptRuntimeValidation(t *testing.T) {
	for _, tc := range []struct {
		text   string
		action scriptStep
	}{
		{"file:///private", scriptStep{Op: "open_url", URL: "{{x}}"}},
		{"javascript:alert(1)", scriptStep{Op: "open_deeplink", URI: "{{x}}"}},
		{"bad package", scriptStep{Op: "force_stop", PackageName: "{{x}}"}},
		{"../bad.apk", scriptStep{Op: "install_apk", FileName: "{{x}}"}},
		{strings.Repeat("界", 129), scriptStep{Op: "click_text", Query: "{{x}}"}},
		{strings.Repeat("😀", 501), scriptStep{Op: "set_text", Query: "ok", Text: "{{x}}"}},
	} {
		b := &fakeScriptBridge{meta: fmt.Sprintf(`{"windows":[{"controls":[{"text":%q}]}]}`, tc.text)}
		def := scriptDef{Name: "unsafe", Steps: []scriptStep{{Op: "extract_text", SaveAs: "x"}, tc.action}}
		run, err := (scriptRunner{bridge: b}).executeScript(t.Context(), "ai", def, nil, allowScript)
		if err != nil || run.OK || run.FailedStep != 2 || len(b.calls) != 0 || len(b.probes) != 1 || run.Error == "" {
			t.Fatal("unsafe rendered action", tc.action.Op, run, err, b.calls)
		}
	}
	b := &fakeScriptBridge{meta: `{"windows":[]}`}
	def := scriptDef{Name: "unassigned", Steps: []scriptStep{
		{Op: "if_text", Query: "missing", ThenSteps: []scriptStep{{Op: "extract_text", SaveAs: "result"}}},
		{Op: "set_clipboard", Text: "{{result}}"},
	}}
	run, err := (scriptRunner{bridge: b}).executeScript(t.Context(), "ai", def, nil, allowScript)
	if err != nil || run.OK || !strings.Contains(run.Error, "unassigned variable result") || len(b.calls) != 0 {
		t.Fatal("unassigned output was usable", run, err)
	}
}

func TestScriptRetriesAndLimits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		text := strings.Repeat("界", 1001)
		b := &scriptedObservations{frames: []string{`{}`, `{}`, fmt.Sprintf(`{"windows":[{"controls":[{"text":%q,"content_desc":"ignored"}]}]}`, text)}}
		def := scriptDef{Name: "retry", Steps: []scriptStep{{Op: "extract_text", SaveAs: "v", Retry: 2}}}
		run, err := (scriptRunner{bridge: b}).executeScript(t.Context(), "ai", def, nil, allowScript)
		if err != nil || !run.OK || run.Outputs["v"] != strings.Repeat("界", 1000) || run.ElapsedMS != 1000 || run.Results[0].Detail["attempts"] != 3 {
			t.Fatal("retry or truncation failed", run, err)
		}
		for _, optional := range []bool{false, true} {
			miss := &fakeScriptBridge{meta: `{}`}
			def.Steps[0].RetryDelayMS, def.Steps[0].Optional = 200, optional
			run, err = (scriptRunner{bridge: miss}).executeScript(t.Context(), "ai", def, nil, allowScript)
			if err != nil || run.OK != optional || run.Results[0].Skipped != optional || run.Results[0].Reason != "not_found" || len(run.Outputs) != 0 ||
				run.ElapsedMS != 400 || run.Results[0].Detail["attempts"] != 3 || len(miss.probes) != 3 {
				t.Fatal("retry exhaustion", run, err)
			}
		}
		def.Steps[0].Retry = 5
		def.Steps = slices.Repeat(def.Steps, 14)
		miss := &fakeScriptBridge{meta: `{}`}
		run, err = (scriptRunner{bridge: miss}).executeScript(t.Context(), "ai", def, nil, allowScript)
		if err != nil || run.OK || run.FailedStep != 14 || len(miss.probes) != 80 || run.Results[13].Detail["attempts"] != 2 || !strings.Contains(run.Error, "80") {
			t.Fatal("execution limit failed", run, err, len(miss.probes))
		}
	})
}

func TestScriptHardFailuresAndCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		def := scriptDef{Name: "hard", Steps: []scriptStep{{Op: "set_clipboard", Text: "v", Retry: 5, Optional: true}, {Op: "sleep", MS: 1}}}
		for _, reason := range []string{"device_asleep", "bfu_locked", "device_locked", "keyguard_locked", "display_busy", "wrong_user"} {
			b := &fakeScriptBridge{fail: bridgeRejection("rejected " + reason + " private")}
			run, err := (scriptRunner{bridge: b}).executeScript(t.Context(), "ai", def, nil, allowScript)
			if err != nil || run.OK || run.ElapsedMS != 0 || len(run.Results) != 1 || run.Results[0].Detail["attempts"] != 1 ||
				run.Results[0].Reason != reason || run.Results[0].Skipped || strings.Contains(run.Error, "private") {
				t.Fatal("retried or ignored hard rejection", reason, run, err)
			}
		}
		b := &fakeScriptBridge{fail: bridgeRejection("stale_snapshot")}
		ctx, cancel := context.WithCancel(t.Context())
		time.AfterFunc(100*time.Millisecond, cancel)
		start := time.Now()
		_, err := (scriptRunner{bridge: b}).executeScript(ctx, "ai", def, nil, allowScript)
		if !errors.Is(err, context.Canceled) || len(b.calls) != 1 || time.Since(start) != 100*time.Millisecond {
			t.Fatal("retry was not cancelled", err, b.calls)
		}
		b.calls = nil
		_, err = (scriptRunner{bridge: b}).executeScript(t.Context(), "ai", def, nil, func() error {
			if len(b.calls) > 0 {
				return errHeld
			}
			return nil
		})
		if !errors.Is(err, errHeld) || len(b.calls) != 1 {
			t.Fatal("retried after guard failed", err, b.calls)
		}
	})
}

func TestRecordInspectHTTP(t *testing.T) {
	s := &console{address: "127.0.0.1:8443", token: "paired", tokenExpiry: time.Now().Add(time.Hour),
		screens: &workspaces{human: workspaceState{manual: true, snapshot: "keep"}}}
	const path = "/api/record/inspect"
	const body = `{"workspace":"human","x":360,"y":640}`
	handler := s.routes()
	scriptTestRequest(t, handler, path, body, false, 401, scriptTestOrigin)
	scriptTestRequest(t, handler, path, body, true, 403)
	scriptTestRequest(t, handler, path, body, true, 403, "https://other.invalid")
	for _, invalid := range []string{
		`{"workspace":"other","x":0,"y":0}`, `{"workspace":"human","x":-1,"y":0}`,
		`{"workspace":"human","x":2560,"y":0}`, `{"workspace":"human","x":0,"y":2560}`,
		`{"workspace":"human","x":0}`, `{"workspace":"human","y":0}`,
	} {
		scriptTestRequest(t, handler, path, invalid, true, 400, scriptTestOrigin)
	}
	scriptTestRequest(t, handler, path, `{"workspace":"ai","x":0,"y":0}`, true, 409, scriptTestOrigin)
	a := &s.screens.human
	a.switching = true
	scriptTestRequest(t, handler, path, body, true, 409, scriptTestOrigin)
	a.switching = false
	a.ops.Lock()
	defer a.ops.Unlock()
	b := &fakeScriptBridge{meta: `{"windows":[
		{"nodes":[{"bounds":[0,0,10,10],"description":"same"},{"text":"same","password":true,"bounds":[360,640,361,641]}]},
		{"controls":[{"bounds":[0,0,700,800],"text":"parent"},{"bounds":[350,630,370,650],"content_desc":"same","editable":true},
			{"bounds":[360,640,362,642],"text":"password","password":true},{"bounds":[360,640,362,642],"text":" "},
			{"bounds":[358,639,360,641],"text":"right edge"},{"bounds":[359,639,361,640],"text":"bottom edge"}]}]}`}
	inspect := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { s.inspectRecord(w, r, b) })
	var hit struct {
		Matched   bool
		Op, Query string
		Index     int
		Bounds    []int
		Editable  bool
	}
	got := scriptTestRequest(t, inspect, path, body, true, 200, scriptTestOrigin)
	if json.Unmarshal([]byte(got), &hit) != nil || !hit.Matched || hit.Op != "click_text" || hit.Query != "same" || hit.Index != 1 ||
		!hit.Editable || !slices.Equal(hit.Bounds, []int{350, 630, 370, 650}) || a.snapshot != "keep" ||
		!slices.Equal(b.probes, []string{"human:controls:true:all::jpeg"}) || len(b.calls) != 0 {
		t.Fatal("incorrect smallest hit, duplicate index or snapshot", got, b.probes)
	}
	got = scriptTestRequest(t, inspect, path, `{"workspace":"human","x":0,"y":0}`, true, 200, scriptTestOrigin)
	if !strings.Contains(got, `"editable":false`) || !strings.Contains(got, `"index":0`) || !strings.Contains(got, `"query":"same"`) {
		t.Fatal("left/top edge or node description lost", got)
	}
	b.meta = `{"windows":[{"controls":[{"password":true,"text":"secret","bounds":[0,0,720,1280]}]}]}`
	if got := scriptTestRequest(t, inspect, path, body, true, 200, scriptTestOrigin); strings.TrimSpace(got) != `{"matched":false}` {
		t.Fatal("password returned", got)
	}
	b.meta = "malformed secret"
	if got := scriptTestRequest(t, inspect, path, body, true, 503, scriptTestOrigin); strings.Contains(got, "secret") {
		t.Fatal("raw bridge data returned", got)
	}
}

type staleFirstActionBridge struct{ fakeScriptBridge }

func (b *staleFirstActionBridge) call(ctx context.Context, args ...string) ([]byte, error) {
	data, err := b.fakeScriptBridge.call(ctx, args...)
	if len(b.calls) == 1 {
		return nil, bridgeRejection("stale_snapshot")
	}
	return data, err
}

func TestScriptClickRetryUsesNewSnapshot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := &staleFirstActionBridge{}
		b.meta = `{"windows":[{"nodes":[{"control_id":4,"in_viewport":true,"clickable":true}]}]}`
		zero := 0
		def := scriptDef{Name: "click", Steps: []scriptStep{{Op: "click_text", Query: "OK", Retry: 2, WaitMS: &zero, RetryDelayMS: 250}}}
		run, err := (scriptRunner{bridge: b}).executeScript(t.Context(), "ai", def, nil, allowScript)
		if err != nil || !run.OK || run.ElapsedMS != 250 || run.StepsCompleted != 1 || run.Results[0].Detail["attempts"] != 2 ||
			len(b.calls) != 3 || len(b.probes) != 2 || b.calls[0][2] != "snap1" || b.calls[1][2] != "snap2" {
			t.Fatal("did not reacquire snapshot", run, err, b.calls)
		}
	})
}

func TestScriptConditionalTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := &fakeScriptBridge{meta: `{"windows":[]}`}
		def := scriptDef{Name: "timeout", Steps: []scriptStep{{Op: "if_text", Query: "missing", TimeoutSec: 1,
			ElseSteps: []scriptStep{{Op: "set_clipboard", Text: "fallback"}}}}}
		run, err := (scriptRunner{bridge: b}).executeScript(t.Context(), "ai", def, nil, allowScript)
		if err != nil || !run.OK || run.ElapsedMS != 1000 || len(b.probes) != 2 || len(b.calls) != 2 || b.calls[0][2] != "fallback" ||
			run.Results[0].Detail["branch"] != "else" || run.Results[0].Detail["matched"] != false {
			t.Fatal("conditional timeout", run, err, b.probes, b.calls)
		}
		b.calls = nil
		ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
		defer cancel()
		_, err = (scriptRunner{bridge: b}).executeScript(ctx, "ai", def, nil, allowScript)
		if !errors.Is(err, context.DeadlineExceeded) || len(b.calls) != 0 {
			t.Fatal("script timeout entered else branch", err, b.calls)
		}
	})
}
