//go:build linux

package main

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
)

func (s *console) registerAdmin(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/admin/overview", s.adminHandler("admin-info"))
	mux.HandleFunc("POST /api/admin/unattended", s.adminHandler("admin-unattended"))
	mux.HandleFunc("POST /api/admin/startup-black", s.adminHandler("admin-startup-black"))
	mux.HandleFunc("POST /api/admin/notifications", s.adminHandler("admin-notifications"))
	mux.HandleFunc("POST /api/admin/lock-policy", s.adminHandler("admin-lock-policy"))
	mux.HandleFunc("POST /api/admin/panel-restore", s.adminHandler("admin-panel-restore"))
	mux.HandleFunc("POST /api/admin/panel-off", s.adminHandler("admin-panel-off"))
	mux.HandleFunc("GET /api/admin/logs", s.adminHandler("admin-logs"))
	mux.HandleFunc("POST /api/admin/logs/rotate", s.adminHandler("admin-logs-rotate"))
	mux.HandleFunc("POST /api/admin/web-restart", s.adminHandler("admin-web-restart"))
	mux.HandleFunc("POST /api/admin/wake", s.adminHandler("admin-wake"))
	mux.HandleFunc("POST /api/admin/mcp/token", s.adminHandler("mcp-token"))
	mux.HandleFunc("POST /api/admin/mcp/revoke", s.adminHandler("mcp-revoke"))
	mux.HandleFunc("GET /api/admin/mcp/cert", s.adminHandler("mcp-cert"))
}

func (s *console) adminGuard(w http.ResponseWriter, r *http.Request) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.guard(w, r)
}

func (s *console) adminHandler(command string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.adminGuard(w, r) {
			return
		}
		if command == "mcp-cert" {
			w.Header().Set("Content-Type", "application/x-pem-file")
			w.Header().Set("Content-Disposition", `attachment; filename="abolt-cert.pem"`)
			w.Write(s.publicCert)
			return
		}
		args, ok := adminArgs(w, r, command)
		if !ok {
			return
		}
		if command == "mcp-token" || command == "mcp-revoke" {
			s.adminToken(w, r, command)
			return
		}
		// Reading a POST body can outlive a login. Never hold mu across an RPC.
		if r.Method == http.MethodPost && !s.adminGuard(w, r) {
			return
		}
		data, err := s.bridge.call(r.Context(), args...)
		if !s.adminGuard(w, r) {
			return
		}
		if err != nil {
			reportBridgeError(w, err)
			return
		}
		if command == "admin-info" {
			s.adminOverview(w, data)
			return
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Write(data)
	}
}

// Only the registered command and validated, canonical arguments reach the bridge.
func adminArgs(w http.ResponseWriter, r *http.Request, command string) ([]string, bool) {
	invalid := func(message string) ([]string, bool) {
		writeError(w, http.StatusBadRequest, message)
		return nil, false
	}
	switch command {
	case "admin-info":
		return []string{command}, true
	case "admin-logs":
		q, err := url.ParseQuery(r.URL.RawQuery)
		if err != nil || len(q["target"]) > 1 || len(q["lines"]) > 1 {
			return invalid("Invalid log query")
		}
		target, lines := "all", 80
		if q.Has("target") {
			target = q.Get("target")
		}
		if target != "all" && target != "bridge" && target != "agent" && target != "panel" {
			return invalid("Invalid log target")
		}
		if q.Has("lines") {
			lines, err = strconv.Atoi(q.Get("lines"))
			if err != nil || lines < 1 || lines > 300 {
				return invalid("Log lines must be in 1..300")
			}
		}
		return []string{command, target, strconv.Itoa(lines)}, true
	case "admin-unattended":
		var req struct {
			Enabled *bool `json:"enabled"`
			Idle    int   `json:"idle_timeout_sec"`
		}
		if !readJSON(w, r, 256, &req) {
			return nil, false
		}
		if req.Enabled == nil {
			return invalid("Missing enabled flag")
		}
		if !*req.Enabled {
			return []string{command, "off"}, true
		}
		if req.Idle == 0 {
			req.Idle = 180
		}
		if req.Idle < 30 || req.Idle > 1800 {
			return invalid("Idle timeout must be in 30..1800 seconds")
		}
		return []string{command, "on", strconv.Itoa(req.Idle)}, true
	case "admin-startup-black", "admin-notifications":
		var req struct {
			Enabled *bool `json:"enabled"`
		}
		if !readJSON(w, r, 256, &req) {
			return nil, false
		}
		if req.Enabled == nil {
			return invalid("Missing enabled flag")
		}
		if *req.Enabled {
			return []string{command, "on"}, true
		}
		return []string{command, "off"}, true
	case "admin-lock-policy":
		var req struct {
			Policy string `json:"policy"`
		}
		if !readJSON(w, r, 256, &req) {
			return nil, false
		}
		if req.Policy != "strict" && req.Policy != "swipe" {
			return invalid("Invalid lock policy")
		}
		return []string{command, req.Policy}, true
	case "admin-panel-off":
		var req struct {
			Seconds int `json:"seconds"`
		}
		if !readJSON(w, r, 256, &req) {
			return nil, false
		}
		if req.Seconds < 5 || req.Seconds > 120 {
			return invalid("Panel timeout must be in 5..120 seconds")
		}
		return []string{command, strconv.Itoa(req.Seconds)}, true
	case "admin-wake":
		var req struct {
			Workspace string `json:"workspace"`
		}
		if !readJSON(w, r, 256, &req) {
			return nil, false
		}
		if req.Workspace == "" {
			return []string{command}, true
		}
		if !workspaceID(req.Workspace) {
			return invalid("Invalid workspace")
		}
		return []string{command, req.Workspace}, true
	default:
		var empty *struct{}
		if !readJSON(w, r, 256, &empty) {
			return nil, false
		}
		if empty == nil {
			return invalid("Expected an empty JSON object")
		}
		return []string{command}, true
	}
}

func (s *console) mcpEndpoints() map[string]any {
	publicURL := ""
	if s.publicOrigin != "" {
		publicURL = s.publicOrigin + "/mcp"
	}
	return map[string]any{
		"url": "https://" + s.address + "/mcp", "public_url": publicURL, "tls_sha256": s.fingerprint,
	}
}

func (s *console) adminOverview(w http.ResponseWriter, data []byte) {
	var info map[string]json.RawMessage
	if json.Unmarshal(data, &info) != nil || info == nil {
		writeError(w, http.StatusServiceUnavailable, "Android bridge unavailable")
		return
	}
	mcp := s.mcpEndpoints()
	s.mu.Lock()
	mcp["enabled"] = s.screens.digest != nil
	mcp["ai_owner"] = s.owner("ai").Mode
	mcp["human_owner"] = s.owner("human").Mode
	webEnabled := len(s.web.record) == verifierBytes
	s.mu.Unlock()
	info["mcp"], _ = json.Marshal(mcp)
	info["web_token_enabled"], _ = json.Marshal(webEnabled)
	info["configured_public_origin"], _ = json.Marshal(s.publicOrigin)
	writeJSON(w, http.StatusOK, info)
}

func (s *console) adminToken(w http.ResponseWriter, r *http.Request, command string) {
	s.mu.Lock()
	if !s.guard(w, r) {
		s.mu.Unlock()
		return
	}
	token, err := s.updateMCPTokenLocked("web", command)
	s.mu.Unlock()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if command == "mcp-revoke" {
		writeJSON(w, http.StatusOK, map[string]bool{"mcp_enabled": false})
		return
	}
	result := s.mcpEndpoints()
	result["mcp_enabled"] = true
	result["token"] = token
	writeJSON(w, http.StatusOK, result)
}
