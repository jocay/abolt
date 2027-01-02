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
	if code := post("/api/pair", "code", "12345-67890").Code; code != 404 && code != 405 {
		t.Fatalf("unexpected pairing endpoint status %d", code)
	}
	password := "临时测试 Web-Token 01 "
	if login(password).Code != 403 {
		t.Fatal("enabled without local setup")
	}
	set := func(password string) {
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
	set(password)
	s.web.file.Close()
	s.web = open()
	for _, invalid := range []string{"", strings.Repeat(" ", 12), strings.TrimSpace(password)} {
		if login(invalid).Code != 403 {
			t.Fatal("accepted blank password or changed whitespace")
		}
	}
	w := login(password)
	if w.Code != 200 {
		t.Fatalf("login status %d", w.Code)
	}
	cookies := w.Result().Cookies()
	if len(cookies) != 1 || !cookies[0].HttpOnly || !cookies[0].Secure ||
		cookies[0].SameSite != http.SameSiteStrictMode || cookies[0].Value == password ||
		cookies[0].Value == "" || cookies[0].Value != s.token {
		t.Fatal("bad session cookie")
	}
	newPassword := "临时测试 Web-Token 02 "
	set(newPassword)
	if s.token != "" {
		t.Fatal("password rotation did not revoke session")
	}
	for i := 0; i < 5; i++ {
		if login(password).Code != 403 {
			t.Fatal("unexpected failed login response")
		}
	}
	if login(newPassword).Code != 429 {
		t.Fatal("missing cooldown")
	}
	s.web.retryAt = time.Time{}
	if login(newPassword).Code != 200 || s.token == "" {
		t.Fatal("login failed after cooldown")
	}
	var result bytes.Buffer
	s.manageWebToken(&result, "web-token off")
	if s.token != "" {
		t.Fatal("disabling password did not revoke session")
	}
	s.web.file.Close()
	s.web = open()
	if login(newPassword).Code != 403 {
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

func TestVideoSettings(t *testing.T) {
	if defaultVideo != (videoSettings{Size: 720, FPS: 30, Bitrate: 2_000_000, Latency: "stable"}) {
		t.Fatalf("unexpected video defaults: %+v", defaultVideo)
	}
	for _, tc := range []struct {
		size   int
		levels [4]string // 30, 60, 90, 120 FPS
	}{
		{540, [4]string{"1f", "20", "28", "28"}},
		{720, [4]string{"1f", "20", "2a", "2a"}},
		{1080, [4]string{"28", "2a", "33", "33"}},
		{1440, [4]string{"32", "33", "34", "34"}},
	} {
		for i, fps := range []int{30, 60, 90, 120} {
			v := defaultVideo
			v.Size, v.FPS = tc.size, fps
			want := "profile-level-id=42e0" + tc.levels[i]
			if got := v.codec().SDPFmtpLine; !strings.HasSuffix(got, want) {
				t.Errorf("%dp%d: got %q, want %s", v.Size, fps, got, want)
			}
			for _, v.Latency = range []string{"stable", "low", "ultra"} {
				for v.Bitrate = 500_000; v.Bitrate <= 30_000_000; v.Bitrate += 500_000 {
					if !v.valid() {
						t.Fatalf("rejected valid video settings: %+v", v)
					}
				}
			}
		}
	}
	for _, v := range []videoSettings{
		{900, 30, 2_000_000, "stable"},
		{2160, 30, 2_000_000, "stable"},
		{720, 45, 2_000_000, "stable"},
		{720, 144, 2_000_000, "stable"},
		{720, 30, 0, "stable"},
		{720, 30, 750_000, "stable"},
		{720, 30, 30_500_000, "stable"},
		{720, 30, 2_000_000, "fast"},
	} {
		if v.valid() {
			t.Errorf("accepted invalid video settings: %+v", v)
		}
	}
}
