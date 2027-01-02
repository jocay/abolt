//go:build linux

package main

import (
	"bufio"
	"context"
	"crypto/subtle"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"mime"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/pion/webrtc/v4"
)

//go:embed web/*
var webFiles embed.FS

const cookieName = "__Host-abolt"
const streamLease = 20 * time.Second
const loginDuration = 7 * 24 * time.Hour

var tabPattern = regexp.MustCompile(`^[a-f0-9]{32}$`)

type console struct {
	ctx context.Context
	bridge bridge
	screens *workspaces
	scripts *scriptStore
	runs *scriptRunTracker
	webScripts map[*workspaceState]bool // Only browser-owned calls may be cancelled on logout.
	web webLogin
	publicCert []byte
	settings webrtc.SettingEngine
	address, fingerprint string
	publicOrigin, publicHost string
	mu sync.Mutex // Protects browser login, peer ownership and stream state.
	token string
	tokenExpiry time.Time
	stream *stream
	pending *offerTicket
	stopped map[streamRef]time.Time // Short-lived tombstones for stop/offer HTTP reordering.
}

func newConsole(ctx context.Context, b bridge, ip net.IP, addr, fingerprint string) (*console, error) {
	settings := webrtc.SettingEngine{}
	settings.SetLite(true)
	settings.SetIncludeLoopbackCandidate(ip.IsLoopback())
	settings.SetIPFilter(func(candidate net.IP) bool { return candidate.Equal(ip) })
	settings.SetNetworkTypes([]webrtc.NetworkType{webrtc.NetworkTypeUDP4})
	if err := settings.SetEphemeralUDPPortRange(41000, 41015); err != nil { return nil, err }
	return &console{ctx: ctx, bridge: b, address: addr, fingerprint: fingerprint, settings: settings,
		stopped: make(map[streamRef]time.Time)}, nil
}

func socketUID(conn *net.UnixConn) (uint32, error) {
	fd, err := conn.SyscallConn()
	if err != nil { return 0, err }
	var peer *syscall.Ucred
	var peerErr error
	if err := fd.Control(func(s uintptr) {
		peer, peerErr = syscall.GetsockoptUcred(int(s), syscall.SOL_SOCKET, syscall.SO_PEERCRED)
	}); err != nil { return 0, err }
	if peerErr != nil { return 0, peerErr }
	if peer == nil { return 0, errors.New("missing local peer credentials") }
	return peer.Uid, nil
}

func localClient(command string) error {
	conn, err := net.DialUnix("unix", nil, &net.UnixAddr{Name: pairSocket, Net: "unix"})
	if err != nil { return fmt.Errorf("local console unavailable: %w", err) }
	defer conn.Close()
	uid, err := socketUID(conn)
	if err != nil || uid != agentUID { return errors.New("invalid local console peer") }
	conn.SetDeadline(time.Now().Add(3*time.Second))
	if _, err := fmt.Fprintln(conn, command); err != nil { return err }
	b, err := io.ReadAll(io.LimitReader(conn, 4096))
	if err != nil { return err }
	if len(b) == 0 { return errors.New("local console did not respond") }
	if strings.HasPrefix(string(b), "error: ") { return errors.New(strings.TrimSpace(string(b))) }
	_, err = fmt.Print(string(b))
	return err
}

func (s *console) localCommands(ln *net.UnixListener) {
	for {
		c, err := ln.AcceptUnix()
		if err != nil { return }
		s.handleLocal(c)
	}
}

func (s *console) handleLocal(c *net.UnixConn) {
	defer c.Close()
	uid, err := socketUID(c)
	if err != nil || uid != 0 { return }
	c.SetDeadline(time.Now().Add(3*time.Second))
	cmd, err := bufio.NewReaderSize(c, 256).ReadSlice('\n')
	if err != nil { return }
	if strings.HasPrefix(string(cmd), "web-token ") {
		s.manageWebToken(c, strings.TrimSpace(string(cmd)))
		return
	}
	switch string(cmd) {
	case "mcp-cert\n":
		_, _ = c.Write(s.publicCert)
	case "mcp-token\n", "mcp-revoke\n", "mcp-status\n":
		s.manageMCP(c, strings.TrimSpace(string(cmd)))
	case "unpair\n":
		s.mu.Lock()
		s.endBrowserLocked()
		s.mu.Unlock()
		fmt.Fprintln(c, "Browser session revoked.")
	default:
		fmt.Fprintln(c, "error: unknown local management command")
	}
}

func (s *console) trustedOrigin(origin string) bool {
	return origin == "https://"+s.address || (s.publicOrigin != "" && strings.EqualFold(origin, s.publicOrigin))
}

func (s *console) routes() http.Handler {
	mux := http.NewServeMux()
	web, _ := fs.Sub(webFiles, "web")
	for name, kind := range map[string]string{
		"index.html": "text/html", "app.css": "text/css",
		"app.js": "text/javascript", "stats.js": "text/javascript",
		"decoder.js": "text/javascript",
	} {
		path := "/" + name
		if name == "index.html" { path = "/{$}" }
		mux.HandleFunc("GET "+path, func(w http.ResponseWriter, r *http.Request) {
			data, err := fs.ReadFile(web, name)
			if err != nil { http.NotFound(w, r); return }
			w.Header().Set("Content-Type", kind+"; charset=utf-8")
			w.Write(data)
		})
	}
	mux.HandleFunc("POST /api/web-token", s.passwordLogin)
	mux.HandleFunc("GET /api/session", s.session)
	mux.HandleFunc("GET /api/status", s.webStatus)
	mux.HandleFunc("GET /api/{workspace}/preview", s.preview)
	mux.HandleFunc("POST /api/{workspace}/owner", s.changeOwner)
	mux.HandleFunc("GET /api/apps", s.readBridge("apps"))
	mux.HandleFunc("GET /api/tasks", s.listTasksHTTP)
	mux.HandleFunc("POST /api/tasks/focus", s.focusTaskHTTP)
	mux.HandleFunc("POST /api/tasks/close", s.closeTaskHTTP)
	mux.HandleFunc("POST /api/tasks/clear", s.clearTasksHTTP)
	mux.HandleFunc("GET /api/scripts", s.listScriptsHTTP)
	mux.HandleFunc("POST /api/scripts/save", s.saveScriptHTTP)
	mux.HandleFunc("POST /api/scripts/run", s.runScriptHTTP)
	mux.HandleFunc("GET /api/scripts/runs", s.listScriptRunsHTTP)
	mux.HandleFunc("POST /api/scripts/stop", s.stopScriptHTTP)
	mux.HandleFunc("POST /api/scripts/delete", s.deleteScriptHTTP)
	mux.HandleFunc("POST /api/record/inspect", s.inspectRecordHTTP)
	mux.HandleFunc("POST /api/offer", s.offer)
	mux.HandleFunc("GET /api/ws-stream", s.wsStream)
	mux.HandleFunc("GET /api/clipboard", s.getClipboard)
	mux.HandleFunc("GET /api/notifications", s.getNotifications(s.bridge.call))
	mux.HandleFunc("POST /api/clipboard", s.setClipboard)
	mux.HandleFunc("GET /api/files", s.listFiles)
	mux.HandleFunc("POST /api/files/upload", s.uploadFile)
	mux.HandleFunc("GET /api/files/download", s.downloadFile)
	mux.HandleFunc("POST /api/files/install", s.installFile)
	mux.HandleFunc("POST /api/files/delete", s.deleteFile)
	mux.HandleFunc("POST /api/lease", s.lease)
	mux.HandleFunc("POST /api/stop", s.stop)
	mux.HandleFunc("POST /api/control", s.control)
	s.registerAdmin(mux)
	mcpHandler := s.mcpHandler()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; connect-src 'self' wss:; script-src 'self'; style-src 'self'; media-src 'self' blob:; img-src 'self' blob:; object-src 'none'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		if r.Host != s.address && (s.publicHost == "" || !strings.EqualFold(r.Host, s.publicHost)) {
			writeError(w, http.StatusMisdirectedRequest, "Use the configured HTTPS address"); return
		}
		if r.URL.Path == "/mcp" {
			mcpHandler.ServeHTTP(w,r)
			return
		}
		if r.Method == http.MethodPost {
			kind, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
			expected := "application/json"
			if r.URL.Path == "/api/files/upload" { expected = "application/octet-stream" }
			origins := r.Header.Values("Origin")
			if len(origins) != 1 || !s.trustedOrigin(origins[0]) || err != nil ||
				len(r.Header.Values("Content-Type")) != 1 || kind != expected {
				writeError(w, http.StatusForbidden, "Same-origin "+expected+" required"); return
			}
		}
		mux.ServeHTTP(w, r)
	})
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func writeError(w http.ResponseWriter, status int, err string) { writeJSON(w, status, map[string]string{"error":err}) }

func readJSON(w http.ResponseWriter, r *http.Request, max int64, value any) bool {
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, max))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(value); err != nil { writeError(w, 400, "Invalid JSON request"); return false }
	if err := decoder.Decode(new(any)); err != io.EOF { writeError(w, 400, "Invalid JSON request"); return false }
	return true
}

func (s *console) authorized(r *http.Request) bool {
	c, err := r.Cookie(cookieName)
	return err == nil && s.token != "" && time.Now().Before(s.tokenExpiry) &&
		subtle.ConstantTimeCompare([]byte(c.Value), []byte(s.token)) == 1
}

func (s *console) guard(w http.ResponseWriter, r *http.Request) bool {
	if s.authorized(r) { return true }
	writeError(w, 401, "Sign in with your web password first")
	return false
}

func (s *console) endBrowserLocked() {
	s.web.epoch++
	s.token = ""
	for a := range s.webScripts { a.cancel() }
	s.screens.ai.reservedTab, s.screens.human.reservedTab = "", ""
	s.cancelOfferLocked()
	s.stopStreamLocked()
}

func (s *console) startBrowserLocked(w http.ResponseWriter) {
	token, err := randomHex(32)
	if err != nil { writeError(w, 500, "Could not create browser session"); return }
	s.endBrowserLocked()
	s.token, s.tokenExpiry = token, time.Now().Add(loginDuration)
	http.SetCookie(w, &http.Cookie{Name: cookieName, Value: token, Path: "/", Secure: true, HttpOnly: true,
		SameSite: http.SameSiteStrictMode, MaxAge: int(loginDuration/time.Second)})
	writeJSON(w, 200, map[string]bool{"paired":true})
}

func (s *console) session(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	writeJSON(w, 200, map[string]bool{"paired":s.authorized(r)})
}

func (s *console) readBridge(command string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		allowed := s.guard(w,r)
		s.mu.Unlock()
		if !allowed { return }
		// A slow Android status/app-list call must not prevent stream heartbeats,
		// cancellation or local unpairing. Recheck authorization before disclosure.
		data, err := s.bridge.call(r.Context(), command)
		s.mu.Lock()
		allowed = s.guard(w,r)
		s.mu.Unlock()
		if !allowed { return }
		if err != nil { reportBridgeError(w,err); return }
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Write(data)
	}
}

func (s *console) replyBridge(w http.ResponseWriter, r *http.Request, args ...string) {
	b, err := s.bridge.call(r.Context(), args...)
	if err != nil { reportBridgeError(w, err); return }
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Write(b)
}

func reportBridgeError(w http.ResponseWriter, err error) {
	var rejected bridgeRejection
	if errors.As(err, &rejected) { writeError(w, 409, rejected.Error()); return }
	log.Printf("bridge unavailable: %v", err)
	writeError(w, 503, "Android bridge unavailable")
}

func workspaceID(v string) bool { return v == "human" || v == "ai" }

func (s *console) inspectRecordHTTP(w http.ResponseWriter, r *http.Request) {
	s.inspectRecord(w, r, s.bridge)
}

func (s *console) inspectRecord(w http.ResponseWriter, r *http.Request, b scriptBridge) {
	var req struct {
		Workspace string `json:"workspace"`
		X         *int   `json:"x"`
		Y         *int   `json:"y"`
	}
	if !readJSON(w, r, 512, &req) {
		return
	}
	s.mu.Lock()
	if !s.guard(w, r) {
		s.mu.Unlock()
		return
	}
	if !workspaceID(req.Workspace) || req.X == nil || req.Y == nil ||
		*req.X < 0 || *req.X >= 2560 || *req.Y < 0 || *req.Y >= 2560 {
		s.mu.Unlock()
		writeError(w, 400, "Invalid workspace or coordinates")
		return
	}
	a := s.screen(req.Workspace)
	if !a.manual || a.switching {
		s.mu.Unlock()
		writeError(w, 409, "Take over this screen to inspect controls")
		return
	}
	revision := a.revision
	s.mu.Unlock()

	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()
	// observeManual creates a writable snapshot. Read-only observation keeps
	// a concurrent manual script's snapshot intact without taking a.ops.
	meta, _, _, _, err := b.observe(ctx, req.Workspace, "controls", true, "all", "", "jpeg")
	var obs scriptObservation
	if err != nil || json.Unmarshal(meta, &obs) != nil {
		writeError(w, 503, "Control inspection unavailable")
		return
	}
	result := inspectControl(&obs, *req.X, *req.Y)
	s.mu.Lock()
	allowed := s.guard(w, r)
	manual := a.manual && !a.switching && a.revision == revision
	s.mu.Unlock()
	if !allowed {
		return
	}
	if !manual {
		writeError(w, 409, "Workspace ownership changed")
		return
	}
	writeJSON(w, 200, result)
}

func inspectControl(obs *scriptObservation, x, y int) map[string]any {
	counts := make(map[string]int)
	result := map[string]any{"matched": false}
	var smallest int64
	for node := range obs.controls() {
		label := node.label()
		if label == "" {
			continue
		}
		index := counts[label]
		counts[label]++
		b := node.Bounds
		if len(b) != 4 || x < b[0] || y < b[1] || x >= b[2] || y >= b[3] {
			continue
		}
		area := int64(b[2]-b[0]) * int64(b[3]-b[1])
		if area > 0 && (smallest == 0 || area < smallest) {
			smallest = area
			result = map[string]any{"matched": true, "op": "click_text", "query": label,
				"index": index, "bounds": b, "editable": node.Editable}
		}
	}
	return result
}

func (s *console) checkReadOrigin(w http.ResponseWriter, r *http.Request) bool {
	origins := r.Header.Values("Origin")
	if len(origins) > 0 && (len(origins) != 1 || !s.trustedOrigin(origins[0])) {
		writeError(w, 403, "Invalid origin")
		return false
	}
	return true
}

func (s *console) listTasksHTTP(w http.ResponseWriter, r *http.Request) {
	if s.checkReadOrigin(w, r) {
		s.readBridge("tasks")(w, r)
	}
}

func (s *console) focusTaskHTTP(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Workspace string `json:"workspace"`
		TaskID    int    `json:"task_id"`
	}
	if !readJSON(w, r, 512, &req) {
		return
	}
	s.taskActionHTTP(w, r, req.Workspace, req.TaskID > 0, "Take over this screen to switch tasks",
		"task-focus", req.Workspace, strconv.Itoa(req.TaskID))
}

func (s *console) closeTaskHTTP(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Workspace string `json:"workspace"`
		TaskID    int    `json:"task_id"`
		Mode      string `json:"mode"`
	}
	if !readJSON(w, r, 512, &req) {
		return
	}
	valid := req.TaskID > 0 && (req.Mode == "close" || req.Mode == "force")
	s.taskActionHTTP(w, r, req.Workspace, valid, "Take over this screen to close tasks",
		"task-close", req.Workspace, strconv.Itoa(req.TaskID), req.Mode)
}

func (s *console) clearTasksHTTP(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Workspace string `json:"workspace"`
	}
	if !readJSON(w, r, 256, &req) {
		return
	}
	s.taskActionHTTP(w, r, req.Workspace, true, "Take over this screen to clear tasks",
		"task-clear", req.Workspace)
}

func (s *console) taskActionHTTP(w http.ResponseWriter, r *http.Request, ws string, valid bool, takeover string, args ...string) {
	s.manualAction(w, r, ws, valid, "Invalid task request", takeover, args...)
}

func (s *console) manualAction(w http.ResponseWriter, r *http.Request, ws string, valid bool, invalid, takeover string, args ...string) {
	s.mu.Lock()
	if !s.guard(w, r) {
		s.mu.Unlock()
		return
	}
	if !workspaceID(ws) || !valid {
		s.mu.Unlock()
		writeError(w, 400, invalid)
		return
	}
	a := s.screen(ws)
	if !a.manual || a.switching {
		s.mu.Unlock()
		writeError(w, 409, takeover)
		return
	}
	revision := a.revision
	s.mu.Unlock()

	// Handback drains webOps. Never send a queued action across an ownership change.
	a.webOps.Lock()
	defer a.webOps.Unlock()
	allowed := func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		if !s.guard(w, r) {
			return false
		}
		if !a.manual || a.switching || a.revision != revision {
			writeError(w, 409, takeover)
			return false
		}
		return true
	}
	if !allowed() {
		return
	}
	data, err := s.bridge.call(r.Context(), args...)
	if !allowed() {
		return
	}
	if err != nil {
		reportBridgeError(w, err)
		return
	}
	if args[0] == "adb-clipboard" {
		writeJSON(w, 200, map[string]bool{"ok": true})
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Write(data)
}

func (s *console) checkSession(w http.ResponseWriter, r *http.Request) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.guard(w, r)
}

type bridgeRPC func(context.Context, ...string) ([]byte, error)

func notificationNumber(q url.Values, name string) (*int, error) {
	if !q.Has(name) {
		return nil, nil
	}
	n, err := strconv.Atoi(q.Get(name))
	return &n, err
}

func (s *console) getNotifications(call bridgeRPC) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.checkReadOrigin(w, r) || !s.checkSession(w, r) {
			return
		}
		q, err := url.ParseQuery(r.URL.RawQuery)
		if err != nil || len(q["since_sec"]) > 1 || len(q["limit"]) > 1 ||
			len(q["query"]) > 1 || len(q["package"]) > 1 {
			writeError(w, 400, "Invalid notification query")
			return
		}
		sinceSec, sinceErr := notificationNumber(q, "since_sec")
		limit, limitErr := notificationNumber(q, "limit")
		if sinceErr != nil || limitErr != nil {
			writeError(w, 400, "Invalid since_sec or limit")
			return
		}
		args, err := notificationArgs(sinceSec, q.Get("query"), q.Get("package"), limit)
		if err != nil {
			writeError(w, 400, err.Error())
			return
		}
		data, err := call(r.Context(), args...)
		// A session may have expired or been revoked during the Android call.
		if !s.checkSession(w, r) {
			return
		}
		if err != nil {
			var rejected bridgeRejection
			if errors.As(err, &rejected) && deviceRejection(rejected.Error()) == notificationsDisabledMessage {
				writeJSON(w, 200, map[string]any{"enabled": false, "count": 0, "notifications": []any{}})
				return
			}
			// Never log or reflect raw errors from a notification operation.
			writeError(w, 503, "Notifications unavailable")
			return
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Write(data)
	}
}

func (s *console) getClipboard(w http.ResponseWriter, r *http.Request) {
	if !s.checkReadOrigin(w, r) || !s.checkSession(w, r) { return }
	data, err := s.bridge.call(r.Context(), "adb-clipboard", "get")
	if !s.checkSession(w, r) { return }
	if err != nil { reportBridgeError(w, err); return }
	var clip struct { Text string `json:"text"` }
	if json.Unmarshal(data, &clip) != nil {
		writeError(w, 503, "Invalid clipboard response"); return
	}
	writeJSON(w, 200, clip)
}

func (s *console) setClipboard(w http.ResponseWriter, r *http.Request) {
	if !s.checkSession(w, r) { return }
	var req struct {
		Workspace string `json:"workspace"`
		Text *string `json:"text"`
	}
	if !readJSON(w, r, 32<<10, &req) { return }
	if req.Text == nil || !validClipboardText(*req.Text) {
		writeError(w, 400, "Invalid clipboard text"); return
	}
	s.manualAction(w, r, req.Workspace, true, "Invalid workspace", "Take over this screen to write the clipboard",
		"adb-clipboard", "set", *req.Text)
}

var fileNamePattern = regexp.MustCompile(`^[A-Za-z0-9\x{4e00}-\x{9fff}._()+ \[\]@-]{1,180}$`)

func validFileName(name string) bool {
	return utf8.ValidString(name) && !strings.HasPrefix(name, ".") &&
		!strings.Contains(name, "..") && fileNamePattern.MatchString(name)
}

func (s *console) fileReply(w http.ResponseWriter, r *http.Request, data []byte, err error) {
	if !s.checkSession(w, r) { return }
	if err != nil { reportBridgeError(w, err); return }
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Write(data)
}

func (s *console) listFiles(w http.ResponseWriter, r *http.Request) {
	if !s.checkReadOrigin(w, r) || !s.checkSession(w, r) { return }
	data, err := s.bridge.fileList(r.Context())
	s.fileReply(w, r, data, err)
}

func (s *console) deleteFile(w http.ResponseWriter, r *http.Request) {
	if !s.checkSession(w, r) { return }
	var req struct { Name string `json:"name"` }
	if !readJSON(w, r, 2048, &req) { return }
	if !validFileName(req.Name) { writeError(w, 400, "Invalid filename"); return }
	data, err := s.bridge.fileDelete(r.Context(), req.Name)
	s.fileReply(w, r, data, err)
}

func (s *console) installFile(w http.ResponseWriter, r *http.Request) {
	if !s.checkSession(w, r) { return }
	var req struct {
		Workspace string `json:"workspace"`
		Name string `json:"name"`
	}
	if !readJSON(w, r, 2048, &req) { return }
	ctx, cancel := context.WithTimeout(r.Context(), 65*time.Second)
	defer cancel()
	s.manualAction(w, r.WithContext(ctx), req.Workspace, validFileName(req.Name) && validAPKFileName(req.Name),
		"Invalid APK request", "Take over this screen to install an APK", "adb-install-apk", req.Name)
}

func uploadName(r *http.Request) string {
	if headers := r.Header.Values("X-File-Name"); len(headers) != 0 {
		if len(headers) != 1 { return "" }
		name, err := url.PathUnescape(headers[0])
		if err != nil { return "" }
		return name
	}
	return r.URL.Query().Get("name")
}

func (s *console) uploadFile(w http.ResponseWriter, r *http.Request) {
	if !s.checkSession(w, r) { return }
	name := uploadName(r)
	if !validFileName(name) { writeError(w, 400, "Invalid filename"); return }
	if r.ContentLength < 0 { writeError(w, 411, "Content-Length required"); return }
	if r.ContentLength > maxUpload { writeError(w, 413, "Upload exceeds 256 MiB"); return }
	rc := http.NewResponseController(w)
	deadline := time.Now().Add(fileTimeout)
	_ = rc.SetReadDeadline(deadline)
	_ = rc.SetWriteDeadline(deadline)
	data, err := s.bridge.fileUpload(r.Context(), name, r.ContentLength, io.LimitReader(r.Body, maxUpload+1))
	s.fileReply(w, r, data, err)
}

func (s *console) downloadFile(w http.ResponseWriter, r *http.Request) {
	if !s.checkReadOrigin(w, r) || !s.checkSession(w, r) { return }
	name := r.URL.Query().Get("name")
	if !validFileName(name) { writeError(w, 400, "Invalid filename"); return }
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(fileTimeout))
	size, rc, err := s.bridge.fileDownload(r.Context(), name)
	if err != nil { reportBridgeError(w, err); return }
	defer rc.Close()
	if !s.checkSession(w, r) { return }
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", `attachment; filename="`+name+`"; filename*=UTF-8''`+url.PathEscape(name))
	w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
	w.WriteHeader(http.StatusOK)
	if n, err := io.Copy(w, io.LimitReader(rc, size)); err != nil || n != size {
		panic(http.ErrAbortHandler)
	}
}

type streamRef struct { Tab string `json:"tab"`; ID string `json:"stream_id"` }

func (s *console) owns(ref streamRef) bool {
	return s.stream != nil && s.stream.streamRef == ref && !s.stream.closed.Load() &&
		s.mayStream(s.stream.workspace, s.stream.revision) &&
		s.stream.readOnly == !s.screen(s.stream.workspace).manual && time.Now().Before(s.stream.expires)
}

func (s *console) lease(w http.ResponseWriter, r *http.Request) {
	var update struct {
		streamRef
		RTT *int `json:"rtt_ms,omitempty"`
	}
	if !readJSON(w,r,512,&update) { return }
	ref := update.streamRef
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.guard(w,r) { return }
	if !s.owns(ref) { writeError(w, 409, "Stream ended; reconnect to continue"); return }
	if update.RTT != nil && *update.RTT >= 0 && *update.RTT <= 60000 {
		s.stream.metrics.rttSample(*update.RTT, time.Now())
	}
	s.stream.expires = time.Now().Add(streamLease)
	w.WriteHeader(204)
}

func (s *console) stop(w http.ResponseWriter, r *http.Request) {
	var ref streamRef
	if !readJSON(w,r,512,&ref) { return }
	if !tabPattern.MatchString(ref.Tab) || !tabPattern.MatchString(ref.ID) {
		writeError(w,400,"Invalid stream reference"); return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.guard(w,r) { return }
	// On pagehide, /stop can reach us before the in-flight /offer takes the lock.
	// Remember that reference so a late offer cannot resurrect its encoder.
	if len(s.stopped) >= 256 {
		var oldest streamRef
		var expiry time.Time
		for previous, until := range s.stopped {
			if expiry.IsZero() || until.Before(expiry) { oldest, expiry = previous, until }
		}
		delete(s.stopped,oldest)
	}
	s.stopped[ref] = time.Now().Add(time.Minute)
	if s.pending != nil && s.pending.streamRef == ref { s.cancelOfferLocked() }
	if s.stream != nil && s.stream.streamRef == ref { s.stopStreamLocked() }
	w.WriteHeader(204)
}

func (s *console) expireStreams(ctx context.Context) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done(): return
		case now := <-ticker.C:
			s.mu.Lock()
			for ref, until := range s.stopped {
				if !now.Before(until) { delete(s.stopped,ref) }
			}
			if s.stream != nil && (s.stream.closed.Load() || now.After(s.stream.expires) || now.After(s.tokenExpiry)) {
				s.stopStreamLocked()
			}
			s.mu.Unlock()
		}
	}
}

func (s *console) close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.screens.ai.notifyLocked()
	s.screens.human.notifyLocked()
	s.cancelOfferLocked()
	s.stopStreamLocked()
}
func (s *console) stopStreamLocked() {
	if s.stream != nil { s.stream.close(); s.stream = nil }
}

type inputEvent struct {
	Action    string `json:"action"`
	Value     string `json:"value"`
	Geometry  string `json:"geometry_id"`
	Points    []int  `json:"points"`
	Modifiers int    `json:"modifiers"` // bit 0: Shift, bit 1: Ctrl
}

// The browser never supplies Android key codes or a bridge command line.
func validKey(key string, modifiers int) bool {
	if modifiers < 0 || modifiers > 3 { return false }
	switch key {
	case "left", "right", "up", "down", "home", "end", "delete", "forward-delete":
		return true
	case "enter", "tab", "page-up", "page-down":
		return modifiers&2 == 0
	case "back":
		return modifiers == 0
	}
	if len(key) != 1 || key[0] < 32 || key[0] > 126 { return false }
	return modifiers&2 == 0 || strings.Contains("acvxyz", key)
}

func validText(value string) bool {
	units := 0
	for _, ch := range value {
		units++
		if ch > 0xffff { units++ }
		if units > 1000 { return false }
	}
	return true
}

// Shared by the ordered WebRTC input channel and the HTTPS fallback. Scope all
// events, including keyboard input, to this particular live display generation.
func (e inputEvent) arguments(p *stream, legacy bool) ([]string, string) {
	size := p.source.geometry
	if e.Geometry != size.ID { return nil, "Video geometry changed" }
	ws := p.workspace
	switch e.Action {
	case "pointer", "scroll":
		xy := e.Points
		if len(xy) < 2 || xy[0] < 0 || xy[0] >= size.Width || xy[1] < 0 || xy[1] >= size.Height {
			return nil, "Coordinates outside the video"
		}
		if e.Action == "pointer" {
			if len(xy) != 2 { return nil, "Expected X,Y" }
			switch e.Value {
			case "down", "move", "up", "cancel":
				if !legacy { return nil, "" }
				return []string{"pointer", ws, size.ID, e.Value, fmt.Sprintf("%d,%d", xy[0], xy[1])}, ""
			}
			return nil, "Invalid pointer phase"
		}
		if len(xy) != 4 || xy[2] < -8000 || xy[2] > 8000 || xy[3] < -8000 || xy[3] > 8000 {
			return nil, "Invalid scroll delta"
		}
		if !legacy { return nil, "" }
		return []string{"scroll", ws, size.ID, fmt.Sprintf("%d,%d,%d,%d", xy[0], xy[1], xy[2], xy[3])}, ""
	case "key":
		if !validKey(e.Value, e.Modifiers) { return nil, "Unsupported key" }
		return []string{"key", ws, e.Value, strconv.Itoa(e.Modifiers), size.ID}, ""
	case "insert":
		if e.Value == "" || !validText(e.Value) { return nil, "Invalid text" }
		return []string{"insert", ws, e.Value, size.ID}, ""
	default:
		return nil, "Unsupported input"
	}
}

func (s *console) control(w http.ResponseWriter, r *http.Request) {
	var req struct {
		streamRef
		inputEvent
		Workspace string `json:"workspace"`
	}
	if !readJSON(w,r,8192,&req) { return }
	if !workspaceID(req.Workspace) { writeError(w,400,"Invalid workspace"); return }
	lock := s.inputLock(req.Workspace)
	lock.Lock()
	defer lock.Unlock()
	s.mu.Lock()
	if !s.guard(w,r) { s.mu.Unlock(); return }
	if !s.owns(req.streamRef) || s.stream.workspace != req.Workspace {
		s.mu.Unlock()
		writeError(w,409,"Connect to this workspace to control it"); return
	}
	if s.stream.readOnly {
		s.mu.Unlock()
		writeError(w, 409, "Read-only stream; take over this screen to control it")
		return
	}
	activeStream := s.stream
	var args []string
	var fastInput bool
	switch req.Action {
	case "launch":
		if len(req.Value) == 0 || len(req.Value) > 512 { s.mu.Unlock(); writeError(w,400,"Invalid launcher component"); return }
		args = []string{"launch-app", req.Workspace, req.Value, activeStream.source.ID}
	case "pointer", "scroll", "key", "insert":
		fastInput = true
		// P1's original four buttons predate geometry-bound keyboard input.
		if req.Action == "key" && req.Geometry == "" && req.Modifiers == 0 &&
			(req.Value == "back" || req.Value == "enter" || req.Value == "delete" || req.Value == "tab") {
			req.Geometry = activeStream.source.ID
		}
		var problem string
		args, problem = req.arguments(activeStream, false)
		if problem != "" {
			s.mu.Unlock()
			if problem == "Video geometry changed" { writeError(w,409,problem) } else { writeError(w,400,problem) }
			return
		}
	case "text":
		if !validText(req.Value) { s.mu.Unlock(); writeError(w,400,"Text exceeds 1000 UTF-16 code units"); return }
		args = []string{"text", req.Workspace, req.Value, activeStream.source.ID}
	case "orient":
		if req.Value != "portrait" && req.Value != "landscape" { s.mu.Unlock(); writeError(w,400,"Invalid orientation"); return }
		args = []string{"orient", req.Workspace, req.Value, activeStream.source.ID}
	case "gesture":
		if req.Geometry != activeStream.source.ID { s.mu.Unlock(); writeError(w,409,"Video geometry changed"); return }
		if len(req.Points) != 5 { s.mu.Unlock(); writeError(w,400,"Expected X,Y,X,Y,MS"); return }
		size := activeStream.source.geometry
		if req.Points[0] < 0 || req.Points[0] >= size.Width || req.Points[2] < 0 || req.Points[2] >= size.Width ||
			req.Points[1] < 0 || req.Points[1] >= size.Height || req.Points[3] < 0 || req.Points[3] >= size.Height ||
			req.Points[4] < 0 || req.Points[4] > 700 {
			s.mu.Unlock(); writeError(w,400,"Gesture is outside the video or exceeds 700 ms"); return
		}
		parts := make([]string,5)
		for i, n := range req.Points { parts[i] = strconv.Itoa(n) }
		args = []string{"gesture", req.Workspace, req.Geometry, strings.Join(parts,",")}
	default:
		s.mu.Unlock(); writeError(w,400,"Unsupported action"); return
	}
	s.mu.Unlock()
	// Bridge actions can take several seconds. Keep the state lock free so a tab can
	// renew its lease or revoke the session while an app is starting. Stream teardown
	// closes the RPC transport, and the post-call check suppresses stale replies. The
	// Android bridge may already be executing a command when that transport closes.
	ctx, cancel := context.WithCancel(r.Context())
	stopOnStreamEnd := context.AfterFunc(activeStream.ctx, cancel)
	defer func() { stopOnStreamEnd(); cancel() }()
	var data []byte
	var err error
	if activeStream.ctx.Err() != nil {
		writeError(w,409,"Stream ended; reconnect to continue"); return
	}
	if fastInput {
		data, err = activeStream.inputCall(ctx, s.bridge, args, req.inputEvent)
	} else {
		data, err = s.bridge.call(ctx,args...)
	}
	auditWeb(activeStream.workspace, req.inputEvent, err)
	s.mu.Lock()
	paired := s.authorized(r)
	current := s.owns(req.streamRef) && s.stream == activeStream
	s.mu.Unlock()
	// resize() deliberately closes the old encoder, often before its RPC reply.
	// Only an invalid cookie is an authentication failure. Never repeat the command.
	if !paired { writeError(w,401,"Sign in with your web password first"); return }
	if !current { writeError(w,409,"Stream ended; reconnect to continue"); return }
	if err != nil { reportBridgeError(w,err); return }
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Write(data)
}
