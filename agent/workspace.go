//go:build linux

package main

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

// The browser session, its video lease and manual ownership have independent
// lifetimes. A dropped connection must not silently hand a form back to AI.
// State fields are protected by console.mu. Never wait for ops or webOps under mu.
type workspaces struct {
	credential *os.File
	digest     []byte
	ai, human  workspaceState
}

type workspaceState struct {
	ops, webOps       sync.Mutex
	help              string
	manual, switching bool
	revision          uint64
	handbackCh        chan struct{}
	hold              *os.File
	cancel            context.CancelFunc
	snapshot          string
	lastObs           *observeBaseline
	previewing        bool
	nextPreview       time.Time
	reservedTab       string
	reservedUntil     time.Time
}

// Call under console.mu so checking ownership and subscribing are atomic.
func (a *workspaceState) signalLocked() <-chan struct{} {
	if a.handbackCh == nil {
		a.handbackCh = make(chan struct{})
	}
	return a.handbackCh
}

func (a *workspaceState) notifyLocked() {
	if a.handbackCh != nil {
		close(a.handbackCh)
		a.handbackCh = make(chan struct{})
	}
}

type ownership struct {
	Mode     string `json:"mode"`
	Revision uint64 `json:"revision"`
	Enabled  bool   `json:"mcp_enabled"`
	Help     string `json:"help,omitempty"`
}

func openWorkspace(dir string) (*workspaces, error) {
	open := func(name string) (*os.File, error) {
		return os.OpenFile(filepath.Join(dir, name), os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW, 0600)
	}
	key, err := open("mcp.sha256")
	if err != nil {
		return nil, err
	}
	hold, err := open("ai.hold")
	if err != nil {
		key.Close()
		return nil, err
	}
	delegation, err := open("human.managed")
	if err != nil {
		key.Close()
		hold.Close()
		return nil, err
	}
	a := &workspaces{credential: key,
		ai:    workspaceState{hold: hold, revision: 1},
		human: workspaceState{hold: delegation, manual: true, revision: 1}}
	// Only a complete explicit delegation hands the human display to MCP.
	record, err := io.ReadAll(io.LimitReader(delegation, 2))
	if err != nil {
		a.close()
		return nil, err
	}
	a.human.manual = len(record) != 1 || record[0] != 1
	info, err := hold.Stat()
	if err != nil {
		a.close()
		return nil, err
	}
	a.ai.manual = info.Size() != 0
	digest, err := io.ReadAll(io.LimitReader(key, sha256.Size+1))
	if err != nil {
		a.close()
		return nil, err
	}
	// Truncated or invalid records fail closed. Local root can always rotate.
	if len(digest) == sha256.Size {
		a.digest = digest
	}
	return a, nil
}

func (a *workspaces) close() {
	a.human.hold.Close()
	a.credential.Close()
	a.ai.hold.Close()
}

func storeState(f *os.File, data []byte) error {
	if len(data) > 0 {
		if _, err := f.WriteAt(data, 0); err != nil {
			return err
		}
	}
	if err := f.Truncate(int64(len(data))); err != nil {
		return err
	}
	return f.Sync()
}

func (s *console) screen(ws string) *workspaceState {
	switch ws {
	case "ai":
		return &s.screens.ai
	case "human":
		return &s.screens.human
	default:
		return nil
	}
}

// ai.hold keeps its P2 meaning. A missing human.managed means manual.
func (a *workspaceState) persist(ws string, manual bool) error {
	if (ws == "ai") == manual {
		return storeState(a.hold, []byte{1})
	}
	return storeState(a.hold, nil)
}

func (s *console) owner(ws string) ownership {
	a := s.screen(ws)
	mode := "managed"
	if a.manual {
		mode = "manual"
	}
	if a.switching {
		mode = "switching"
	}
	return ownership{mode, a.revision, s.screens.digest != nil, a.help}
}

func (a *workspaceState) invalidate() {
	a.snapshot = ""
	a.lastObs = nil
	if a.cancel != nil {
		a.cancel()
	}
}

func (a *workspaces) authorized(h http.Header) bool {
	if len(h.Values("Authorization")) != 1 || len(a.digest) != sha256.Size {
		return false
	}
	scheme, token, ok := strings.Cut(h.Get("Authorization"), " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") || len(token) != 64 {
		return false
	}
	hash := sha256.Sum256([]byte(token))
	return subtle.ConstantTimeCompare(hash[:], a.digest) == 1
}

// Both management paths hold console.mu through invalidation and persistence.
// Only the digest reaches the pre-opened file. A failed write leaves MCP disabled.
func (s *console) updateMCPTokenLocked(actor, command string) (string, error) {
	a := s.screens
	var token string
	var digest []byte
	switch command {
	case "mcp-token":
		var err error
		token, err = randomHex(32)
		if err != nil {
			log.Printf("audit actor=%s action=%s result=generation_error", actor, command)
			return "", errors.New("token generation failed")
		}
		hash := sha256.Sum256([]byte(token))
		digest = hash[:]
	case "mcp-revoke":
		// Persist an empty record.
	default:
		return "", errors.New("unknown MCP token command")
	}
	a.ai.invalidate()
	a.human.invalidate()
	a.digest = nil
	a.ai.notifyLocked()
	a.human.notifyLocked()
	if err := storeState(a.credential, digest); err != nil {
		log.Printf("audit actor=%s action=%s result=storage_error", actor, command)
		return "", errors.New("MCP disabled in memory, could not persist change. Retry before restarting.")
	}
	a.digest = digest
	log.Printf("audit actor=%s action=%s result=ok", actor, command)
	return token, nil
}

// Called only from the root-authenticated local management socket.
func (s *console) manageMCP(w io.Writer, command string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var token string
	if command != "mcp-status" {
		var err error
		token, err = s.updateMCPTokenLocked("root", command)
		if err != nil {
			fmt.Fprintln(w, "error:", err)
			return
		}
	}
	fmt.Fprintf(w, "URL: https://%s/mcp\nTLS SHA-256: %s\nMCP enabled: %t\nWorkspace: ai (%s), human (%s)\n",
		s.address, s.fingerprint, s.screens.digest != nil, s.owner("ai").Mode, s.owner("human").Mode)
	if token != "" {
		fmt.Fprintf(w, "Bearer token (shown once): %s\n", token)
	}
}

func (s *console) inputLock(ws string) *sync.Mutex {
	return &s.screen(ws).webOps
}

func auditWeb(ws string, event inputEvent, err error) {
	if event.Action == "pointer" && event.Value == "move" {
		return
	}
	// Only validated action names, never coordinates, keys or user text.
	log.Printf("audit actor=web workspace=%s action=%s ok=%t", ws, event.Action, err == nil)
}

func (s *console) mayStream(ws string, revision uint64) bool {
	a := s.screen(ws)
	return a != nil && !a.switching && a.revision == revision
}

func (s *console) otherTab(tab, ws string) bool {
	a := s.screen(ws)
	return (a.reservedTab != "" && a.reservedTab != tab && time.Now().Before(a.reservedUntil)) ||
		(s.pending != nil && s.pending.Tab != tab) ||
		(s.stream != nil && s.owns(s.stream.streamRef) && s.stream.Tab != tab)
}

func (s *console) changeOwner(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Mode     string `json:"mode"`
		Tab      string `json:"tab"`
		Revision uint64 `json:"revision"`
	}
	if !readJSON(w, r, 512, &req) {
		return
	}
	if !tabPattern.MatchString(req.Tab) || (req.Mode != "manual" && req.Mode != "managed") {
		writeError(w, 400, "Invalid ownership request")
		return
	}
	ws := r.PathValue("workspace")
	a := s.screen(ws)
	if a == nil {
		writeError(w, 400, "Invalid workspace")
		return
	}
	manual := req.Mode == "manual"
	s.mu.Lock()
	if !s.guard(w, r) {
		s.mu.Unlock()
		return
	}
	if s.otherTab(req.Tab, ws) {
		s.mu.Unlock()
		writeError(w, 409, "Another tab is controlling the phone; close it first")
		return
	}
	if a.switching || a.revision != req.Revision || a.manual == manual {
		s.mu.Unlock()
		writeError(w, 409, "Workspace ownership changed")
		return
	}
	// Fence new writes BEFORE draining in-flight operations. Never rely on
	// pagehide, a cookie lifetime, or a WebRTC session to release this hold.
	a.switching = true
	// Another observing tab may poll status before the initiating browser
	// completes ICE. Keep the first video lease for the tab that asked.
	a.reservedTab = req.Tab
	a.reservedUntil = time.Now().Add(streamLease)
	a.revision++
	a.invalidate()
	if s.pending != nil && s.pending.workspace == ws {
		s.cancelOfferLocked()
	}
	if s.stream != nil && s.stream.workspace == ws {
		s.stopStreamLocked()
	}
	s.mu.Unlock()

	a.ops.Lock()
	defer a.ops.Unlock()
	a.webOps.Lock()
	defer a.webOps.Unlock()
	// Once accepted, finish even if the browser disappears mid-transition.
	ctx, cancel := context.WithTimeout(s.ctx, 15*time.Second)
	defer cancel()
	var err error
	if manual {
		err = a.persist(ws, true)
	}
	if err == nil {
		// The bridge serializes reset behind prior calls to this workspace.
		// It cancels pointer state and restores the still surface before return.
		_, err = s.bridge.call(ctx, "ai-reset", ws)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !manual && err == nil && !s.authorized(r) {
		err = errors.New("pairing changed during release")
	}
	if !manual && err == nil {
		err = a.persist(ws, false)
	}
	a.switching = false
	// A request admitted during the transition may still be parsing its
	// body when the barrier finishes. It must not acquire the new owner.
	a.revision++
	a.manual = manual || err != nil
	if !a.manual {
		a.help = ""
	}
	a.notifyLocked()
	if !a.manual || !s.authorized(r) {
		a.reservedTab = ""
	} else {
		a.reservedUntil = time.Now().Add(streamLease)
	}
	if err != nil {
		// Retain the hold on ambiguous outcomes. An explicit retry is required.
		if saveErr := a.persist(ws, true); saveErr != nil {
			log.Printf("audit actor=web workspace=%s action=hold result=storage_error", ws)
		}
		log.Printf("audit actor=web workspace=%s action=%s result=held", ws, req.Mode)
		writeError(w, 503, "AI control paused; check ownership before retrying")
		return
	}
	log.Printf("audit actor=web workspace=%s action=%s result=ok", ws, req.Mode)
	writeJSON(w, 200, s.owner(ws))
}

// Low-frequency preview is separate from observe: viewing a page must never
// invalidate a snapshot held by MCP, start a video encoder, or issue a lease.
func (s *console) preview(w http.ResponseWriter, r *http.Request) {
	ws := r.PathValue("workspace")
	a := s.screen(ws)
	if a == nil {
		writeError(w, 400, "Invalid workspace")
		return
	}
	s.mu.Lock()
	if !s.guard(w, r) {
		s.mu.Unlock()
		return
	}
	if a.manual || a.switching {
		s.mu.Unlock()
		writeError(w, 409, "Workspace ownership changed")
		return
	}
	if a.cancel != nil || a.previewing || time.Now().Before(a.nextPreview) {
		s.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
		return
	}
	a.previewing = true
	a.nextPreview = time.Now().Add(1500 * time.Millisecond)
	revision := a.revision
	s.mu.Unlock()
	png, err := s.bridge.call(r.Context(), "ai-preview", ws)
	s.mu.Lock()
	a.previewing = false
	valid := s.authorized(r) && a.revision == revision
	s.mu.Unlock()
	if !valid {
		writeError(w, 409, "Workspace ownership changed")
		return
	}
	if err != nil {
		reportBridgeError(w, err)
		return
	}
	w.Header().Set("Content-Type", "image/png")
	w.Write(png)
}

func (s *console) webStatus(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	allowed := s.guard(w, r)
	s.mu.Unlock()
	if !allowed {
		return
	}
	data, err := s.bridge.call(r.Context(), "status")
	if err != nil {
		reportBridgeError(w, err)
		return
	}
	var status map[string]json.RawMessage
	if json.Unmarshal(data, &status) != nil || status == nil {
		writeError(w, 503, "Android bridge unavailable")
		return
	}
	s.mu.Lock()
	allowed = s.guard(w, r)
	status["ai_control"], _ = json.Marshal(s.owner("ai"))
	status["human_control"], _ = json.Marshal(s.owner("human"))
	if p := s.stream; allowed && p != nil && s.owns(p.streamRef) {
		status["transport"], _ = json.Marshal(p.diagnostics())
		status["input_transport"], _ = json.Marshal(struct {
			Geometry    string `json:"geometry_id"`
			Connections uint64 `json:"connections"`
			Confirmed   uint64 `json:"confirmed"`
			Fallbacks   uint64 `json:"fallbacks"`
		}{p.source.ID, p.input.connections.Load(), p.input.confirmed.Load(), p.input.fallbacks.Load()})
	}
	s.mu.Unlock()
	if allowed {
		writeJSON(w, 200, status)
	}
}
