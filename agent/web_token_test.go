//go:build linux

package main

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestWebTokenLifecycle(t *testing.T) {
	dir := t.TempDir()
	open := func() webLogin {
		v, err := openWebLogin(dir)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	s := &console{web: open(), screens: &workspaces{}, address: "127.0.0.1:8443"}
	defer func() { s.web.file.Close() }()
	routes := s.routes()
	post := func(path, key, value string) *httptest.ResponseRecorder {
		body, _ := json.Marshal(map[string]string{key: value})
		r := httptest.NewRequest(http.MethodPost, "https://"+s.address+path, bytes.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Origin", "https://"+s.address)
		w := httptest.NewRecorder()
		routes.ServeHTTP(w, r)
		return w
	}
	login := func(password string) *httptest.ResponseRecorder { return post("/api/web-token", "password", password) }
	password := "临时测试 Web-Token 01 "
	if login(password).Code != 403 {
		t.Fatal("enabled without local setup")
	}
	set := func() {
		record, err := newVerifier([]byte(password))
		if err != nil {
			t.Fatal(err)
		}
		var response bytes.Buffer
		s.manageWebToken(&response, "web-token set "+hex.EncodeToString(record))
		if !strings.Contains(response.String(), "enabled: true") || strings.Contains(response.String(), password) {
			t.Fatal("unexpected local response")
		}
	}
	set()
	s.web.file.Close()
	s.web = open()
	if login(strings.TrimSpace(password)).Code != 403 {
		t.Fatal("password whitespace changed")
	}
	w := login(password)
	if w.Code != 200 {
		t.Fatalf("login status %d", w.Code)
	}
	cookies := w.Result().Cookies()
	if len(cookies) != 1 || !cookies[0].HttpOnly || !cookies[0].Secure ||
		cookies[0].SameSite != http.SameSiteStrictMode || cookies[0].Value == password {
		t.Fatal("bad session cookie")
	}
	set()
	if s.token != "" {
		t.Fatal("password rotation did not revoke session")
	}
	for i := 0; i < 5; i++ {
		if login("invalid").Code != 403 {
			t.Fatal("unexpected failed login response")
		}
	}
	if login(password).Code != 429 {
		t.Fatal("missing cooldown")
	}
	s.code, s.codeExpiry = "1234567890", time.Now().Add(time.Minute)
	if post("/api/pair", "code", "12345-67890").Code != 200 {
		t.Fatal("cooldown blocked pairing")
	}
	paired := s.token
	var result bytes.Buffer
	s.manageWebToken(&result, "web-token off")
	if paired == "" || s.token != paired {
		t.Fatal("disabling token revoked independent pair session")
	}
	s.web.file.Close()
	s.web = open()
	if login(password).Code != 403 {
		t.Fatal("disabled token survived restart")
	}
}

func TestWebPasswordLimits(t *testing.T) {
	for _, v := range []string{"", strings.Repeat("a", 11), strings.Repeat(" ", 16), strings.Repeat("屏", 129), "a-long-password\n"} {
		if validPassword([]byte(v)) {
			t.Fatal("invalid password accepted")
		}
	}
	if !validPassword([]byte(strings.Repeat("屏", 12))) {
		t.Fatal("valid Unicode rejected")
	}
}
