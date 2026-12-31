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
// All fields except ops are protected by console.mu. Never wait for ops under mu.
type aiWorkspace struct {
	ops               sync.Mutex
	manual, switching bool
	revision          uint64
	credential, hold  *os.File
	digest            []byte
	cancel            context.CancelFunc
	snapshot          string
	previewing        bool
	nextPreview       time.Time
	reservedTab       string
	reservedUntil     time.Time
}

type ownership struct {
	Mode     string `json:"mode"`
	Revision uint64 `json:"revision"`
	Enabled  bool   `json:"mcp_enabled"`
}

func openWorkspace(dir string) (*aiWorkspace, error) {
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
	a := &aiWorkspace{credential: key, hold: hold, revision: 1}
	info, err := hold.Stat()
	if err != nil {
		a.close()
		return nil, err
	}
	a.manual = info.Size() != 0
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

func (a *aiWorkspace) close() {
	a.credential.Close()
	a.hold.Close()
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

func (a *aiWorkspace) state() ownership {
	mode := "managed"
	if a.manual {
		mode = "manual"
	}
	if a.switching {
		mode = "switching"
	}
	return ownership{mode, a.revision, a.digest != nil}
}

func (a *aiWorkspace) invalidate() {
	a.snapshot = ""
	if a.cancel != nil {
		a.cancel()
	}
}

func (a *aiWorkspace) authorized(h http.Header) bool {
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

// Called only from the root-authenticated local management socket.
func (s *console) manageMCP(w io.Writer, command string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	a := s.ai
	var token string
	if command != "mcp-status" {
		var digest []byte
		if command == "mcp-token" {
			var err error
			token, err = randomHex(32)
			if err != nil {
				fmt.Fprintln(w, "error: token generation failed")
				return
			}
			hash := sha256.Sum256([]byte(token))
			digest = hash[:]
		}
		a.invalidate()
		a.digest = nil
		if err := storeState(a.credential, digest); err != nil {
			fmt.Fprintln(w, "error: MCP disabled in memory, could not persist change. Retry before restarting.")
			log.Printf("audit actor=root action=%s result=storage_error", command)
			return
		}
		a.digest = digest
		log.Printf("audit actor=root action=%s result=ok", command)
	}
	fmt.Fprintf(w, "URL: https://%s/mcp\nTLS SHA-256: %s\nMCP enabled: %t\nWorkspace: ai (%s)\n",
		s.address, s.fingerprint, a.digest != nil, a.state().Mode)
	if token != "" {
		fmt.Fprintf(w, "Bearer token (shown once): %s\n", token)
	}
}

func (s *console) inputLock(ws string) *sync.Mutex {
	if ws == "ai" {
		return &s.ai.ops
	}
	return &s.controlMu
}

func auditWeb(ws string, event inputEvent, err error) {
	if ws != "ai" || (event.Action == "pointer" && event.Value == "move") {
		return
	}
	// Only validated action names, never coordinates, keys or user text.
	log.Printf("audit actor=web workspace=ai action=%s ok=%t", event.Action, err == nil)
}

func (s *console) mayStream(ws string, revision uint64) bool {
	return ws == "human" || (ws == "ai" && s.ai.manual && !s.ai.switching && s.ai.revision == revision)
}

func (s *console) otherTab(tab string) bool {
	return (s.ai.reservedTab != "" && s.ai.reservedTab != tab && time.Now().Before(s.ai.reservedUntil)) ||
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
	a := s.ai
	manual := req.Mode == "manual"
	s.mu.Lock()
	if !s.guard(w, r) {
		s.mu.Unlock()
		return
	}
	if s.otherTab(req.Tab) {
		s.mu.Unlock()
		writeError(w, 409, "Another tab is controlling the phone; close it first")
		return
	}
	if a.switching || a.revision != req.Revision || a.manual == manual {
		s.mu.Unlock()
		writeError(w, 409, "AI ownership changed")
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
	if s.pending != nil && s.pending.workspace == "ai" {
		s.cancelOfferLocked()
	}
	if s.stream != nil && s.stream.workspace == "ai" {
		s.stopStreamLocked()
	}
	s.mu.Unlock()

	a.ops.Lock()
	defer a.ops.Unlock()
	// Once accepted, finish even if the browser disappears mid-transition.
	ctx, cancel := context.WithTimeout(s.ctx, 15*time.Second)
	defer cancel()
	var err error
	if manual {
		err = storeState(a.hold, []byte{1})
	}
	if err == nil {
		// The serialized bridge processes this after any already issued RPC.
		// It cancels pointer state and restores the still surface before return.
		_, err = s.bridge.call(ctx, "ai-reset")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !manual && err == nil && !s.authorized(r) {
		err = errors.New("pairing changed during release")
	}
	if !manual && err == nil {
		err = storeState(a.hold, nil)
	}
	a.switching = false
	// A request admitted during the transition may still be parsing its
	// body when the barrier finishes. It must not acquire the new owner.
	a.revision++
	a.manual = manual || err != nil
	if !a.manual || !s.authorized(r) {
		a.reservedTab = ""
	} else {
		a.reservedUntil = time.Now().Add(streamLease)
	}
	if err != nil {
		// Retain the hold on ambiguous outcomes. An explicit retry is required.
		if saveErr := storeState(a.hold, []byte{1}); saveErr != nil {
			log.Print("audit actor=web workspace=ai action=hold result=storage_error")
		}
		log.Printf("audit actor=web workspace=ai action=%s result=held", req.Mode)
		writeError(w, 503, "AI control paused; check ownership before retrying")
		return
	}
	log.Printf("audit actor=web workspace=ai action=%s result=ok", req.Mode)
	writeJSON(w, 200, a.state())
}

// Low-frequency preview is separate from observe: viewing a page must never
// invalidate a snapshot held by MCP, start a video encoder, or issue a lease.
func (s *console) preview(w http.ResponseWriter, r *http.Request) {
	a := s.ai
	s.mu.Lock()
	if !s.guard(w, r) {
		s.mu.Unlock()
		return
	}
	if a.manual || a.switching {
		s.mu.Unlock()
		writeError(w, 409, "AI ownership changed")
		return
	}
	if a.previewing || time.Now().Before(a.nextPreview) {
		s.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
		return
	}
	a.previewing = true
	a.nextPreview = time.Now().Add(1500 * time.Millisecond)
	revision := a.revision
	s.mu.Unlock()
	png, err := s.bridge.call(r.Context(), "ai-preview")
	s.mu.Lock()
	a.previewing = false
	valid := s.authorized(r) && a.revision == revision
	s.mu.Unlock()
	if !valid {
		writeError(w, 409, "AI ownership changed")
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
	status["ai_control"], _ = json.Marshal(s.ai.state())
	if p := s.stream; allowed && p != nil && s.owns(p.streamRef) {
		status["input_transport"], _ = json.Marshal(struct {
			Geometry string `json:"geometry_id"`
			Connections uint64 `json:"connections"`
			Confirmed uint64 `json:"confirmed"`
			Fallbacks uint64 `json:"fallbacks"`
		}{p.source.ID, p.input.connections.Load(), p.input.confirmed.Load(), p.input.fallbacks.Load()})
	}
	s.mu.Unlock()
	if allowed {
		writeJSON(w, 200, status)
	}
}
