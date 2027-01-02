//go:build linux

package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestOwnershipAndCredentialPersistence(t *testing.T) {
	dir := t.TempDir()
	first, err := openWorkspace(dir)
	if err != nil {
		t.Fatal(err)
	}
	if first.ai.manual || !first.human.manual || first.digest != nil {
		t.Fatal("MCP must be disabled on a new installation")
	}
	s := &console{screens: first}
	var out bytes.Buffer
	s.manageMCP(&out, "mcp-token")
	_, token, ok := strings.Cut(out.String(), "Bearer token (shown once): ")
	if !ok {
		t.Fatal("missing token")
	}
	h := http.Header{"Authorization": {"Bearer " + strings.TrimSpace(token)}}
	if !s.screens.authorized(h) {
		t.Fatal("new token rejected")
	}
	if err := storeState(first.ai.hold, []byte{1}); err != nil {
		t.Fatal(err)
	}
	if err := first.human.persist("human", false); err != nil {
		t.Fatal(err)
	}
	first.close()

	s.screens, err = openWorkspace(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.screens.close()
	if !s.screens.authorized(h) || !s.screens.ai.manual || s.screens.human.manual {
		t.Fatal("restart lost credential or manual hold")
	}
	s.manageMCP(&out, "mcp-token")
	if s.screens.authorized(h) {
		t.Fatal("rotation did not revoke old token")
	}
	s.manageMCP(&out, "mcp-revoke")
	if s.screens.digest != nil || !s.screens.ai.manual {
		t.Fatal("revocation changed ownership or left MCP enabled")
	}
}

func TestManualOwnershipFences(t *testing.T) {
	s := &console{screens: &workspaces{ai: workspaceState{revision: 1, snapshot: "first"}, human: workspaceState{revision: 1, manual: true}}}
	a := &s.screens.ai
	if !s.mayStream("ai", 1) || !s.mayStream("human", 1) || s.mayStream("human", 0) {
		t.Fatal("wrong default access")
	}
	if s.consumeSnapshot("ai", "first") != nil || !errors.Is(s.consumeSnapshot("ai", "first"), errStale) {
		t.Fatal("snapshot reuse")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	a.cancel = cancel
	a.snapshot = "before-takeover"
	a.switching = true
	a.revision++
	a.invalidate()
	if ctx.Err() == nil || s.mayStream("ai", 2) || !errors.Is(s.consumeSnapshot("ai", "before-takeover"), errHeld) {
		t.Fatal("transition did not fence actions")
	}
	a.manual = true
	a.switching = false
	a.revision++
	if s.mayStream("ai", 1) || !s.mayStream("ai", 3) {
		t.Fatal("video admission ignored revision")
	}
	a.reservedTab = "owner"
	a.reservedUntil = time.Now().Add(time.Second)
	if !s.otherTab("observer", "ai") || s.otherTab("owner", "ai") {
		t.Fatal("wrong first lease")
	}
	a.manual = false
	a.revision++
	if s.mayStream("ai", 3) || !errors.Is(s.consumeSnapshot("ai", "before-takeover"), errStale) {
		t.Fatal("stale access after handback")
	}
}

func TestMCPAdmissionEpoch(t *testing.T) {
	token := strings.Repeat("c", 64)
	hash := sha256.Sum256([]byte(token))
	s := &console{screens: &workspaces{ai: workspaceState{revision: 5}, human: workspaceState{revision: 1, manual: true}, digest: hash[:]}}
	request := &mcp.CallToolRequest{Extra: &mcp.RequestExtra{Header: make(http.Header)}}
	request.Extra.Header.Set("Authorization", "Bearer "+token)
	for _, revision := range []int{1, 2, 3, 4} {
		request.Extra.Header.Set(admissionHeader("ai"), strconv.Itoa(revision))
		_, err := s.withAI(context.Background(), request, "ai", false, func(context.Context) (*mcp.CallToolResult, error) {
			t.Fatal("a delayed request crossed an ownership change")
			return nil, nil
		})
		if !errors.Is(err, errHeld) {
			t.Fatal("old admission epoch accepted")
		}
	}
}

func TestMCPTransportAndScope(t *testing.T) {
	token := strings.Repeat("a", 64)
	hash := sha256.Sum256([]byte(token))
	s := &console{screens: &workspaces{ai: workspaceState{revision: 1}, human: workspaceState{revision: 1, manual: true}, digest: hash[:]}, address: "127.0.0.1:8443"}
	handler := s.routes()
	post := func(body, credential, origin string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("POST", "https://"+s.address+"/mcp", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("MCP-Protocol-Version", "2025-06-18")
		if credential != "" {
			req.Header.Set("Authorization", "Bearer "+credential)
		}
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		return w
	}
	list := `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`
	if post(list, "", "").Code != 401 || post(list, token, "https://other.invalid").Code != 403 {
		t.Fatal("missing authentication or origin check")
	}
	got := post(list, token, "")
	var payload struct {
		Result struct{ Tools []struct{ Name string } }
	}
	if got.Code != 200 || json.Unmarshal(got.Body.Bytes(), &payload) != nil {
		t.Fatalf("listing failed: %d", got.Code)
	}
	var names []string
	for _, tool := range payload.Result.Tools {
		names = append(names, tool.Name)
	}
	slices.Sort(names)
	if !slices.Equal(names, []string{"act_on_control", "device_action", "get_diagnostics", "get_workspace", "inject_gesture", "launch_app", "list_apps", "manage_script", "observe", "open_url", "request_help", "run_script", "wait_for_handback", "wait_for_text"}) {
		t.Fatalf("unexpected MCP surface: %v", names)
	}
	s.screens.ai.manual = true
	call := `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"launch_app","arguments":{"component":"com.test/.Activity"}}}`
	got = post(call, token, "")
	if got.Code != 200 || !strings.Contains(got.Body.String(), "human_intervention") {
		t.Fatal("write accepted during manual control")
	}
}
