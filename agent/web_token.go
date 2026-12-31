//go:build linux

package main

import (
	"bytes"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/crypto/argon2"
	"golang.org/x/term"
)

// Token login uses a persistent password verifier. It never accepts an MCP
// credential or the browser's temporary session cookie as a password.
const (
	webTokenVersion = 1 // Argon2id, 19 MiB, two passes, one lane
	saltBytes       = 16
	verifierBytes   = 1 + saltBytes + 32
)

type webLogin struct {
	file        *os.File
	record      []byte
	epoch       uint64 // fence a running verification on revoke, rotation or pair
	viaPassword bool
	checking    bool
	failures    int
	retryAt     time.Time
}

func openWebLogin(dir string) (webLogin, error) {
	f, err := os.OpenFile(filepath.Join(dir, "web-token.bin"), os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		return webLogin{}, err
	}
	data, err := io.ReadAll(io.LimitReader(f, verifierBytes+1))
	if err != nil {
		f.Close()
		return webLogin{}, err
	}
	if len(data) != verifierBytes || data[0] != webTokenVersion {
		data = nil
	}
	return webLogin{file: f, record: data}, nil
}

func validPassword(password []byte) bool {
	n := utf8.RuneCount(password)
	return n >= 12 && n <= 128 && utf8.Valid(password) && len(bytes.TrimSpace(password)) != 0 &&
		bytes.IndexFunc(password, unicode.IsControl) < 0
}

func passwordKey(password, salt []byte) []byte {
	return argon2.IDKey(password, salt, 2, 19*1024, 1, 32)
}

func newVerifier(password []byte) ([]byte, error) {
	if !validPassword(password) {
		return nil, errors.New("use 12 to 128 characters without control characters")
	}
	buf := make([]byte, 1+saltBytes, verifierBytes)
	buf[0] = webTokenVersion
	if _, err := rand.Read(buf[1:]); err != nil {
		return nil, err
	}
	return append(buf, passwordKey(password, buf[1:])...), nil
}

func checkPassword(record, password []byte) bool {
	if len(record) != verifierBytes || record[0] != webTokenVersion || !validPassword(password) {
		return false
	}
	key := passwordKey(password, record[1:1+saltBytes])
	defer clear(key)
	return subtle.ConstantTimeCompare(record[1+saltBytes:], key) == 1
}

func promptPassword() ([]byte, error) {
	fd := int(os.Stdin.Fd())
	if !term.IsTerminal(fd) {
		return nil, errors.New("open an interactive root terminal to set the password")
	}
	read := func(prompt string) ([]byte, error) {
		fmt.Fprint(os.Stderr, prompt)
		value, err := term.ReadPassword(fd)
		fmt.Fprintln(os.Stderr)
		return value, err
	}
	first, err := read("New web password (12-128 characters): ")
	if err != nil {
		return nil, err
	}
	defer clear(first)
	second, err := read("Repeat web password: ")
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(first, second) {
		clear(second)
		return nil, errors.New("passwords do not match")
	}
	return second, nil
}

// Local root hashes the secret before opening the management socket. No
// password is passed as a command argument, logged, or sent to another UID.
func webTokenCLI(action string) error {
	var password []byte
	switch action {
	case "status", "off":
		return localClient("web-token " + action)
	case "set":
		value, err := promptPassword()
		if err != nil {
			return err
		}
		password = value
	case "generate":
		value, err := randomHex(24)
		if err != nil {
			return err
		}
		password = []byte(value)
	default:
		return errors.New("usage: abolt web-token set|generate|status|off")
	}
	defer clear(password)
	verifier, err := newVerifier(password)
	if err != nil {
		return err
	}
	if err := localClient("web-token set " + hex.EncodeToString(verifier)); err != nil {
		return err
	}
	if action == "generate" {
		fmt.Printf("Web token (shown once): %s\n", password)
	}
	return nil
}

// Only the existing root-authenticated socket can change the verifier.
func (s *console) manageWebToken(w io.Writer, cmd string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v := &s.web
	if cmd != "web-token status" {
		var next []byte
		if cmd != "web-token off" {
			value, ok := strings.CutPrefix(cmd, "web-token set ")
			decoded, err := hex.DecodeString(value)
			if !ok || err != nil || len(decoded) != verifierBytes || decoded[0] != webTokenVersion {
				fmt.Fprintln(w, "error: invalid verifier")
				return
			}
			next = decoded
		}
		v.epoch++
		v.record = nil
		v.failures = 0
		v.retryAt = time.Time{}
		if v.viaPassword {
			s.endBrowserLocked()
		}
		if err := storeState(v.file, next); err != nil {
			fmt.Fprintln(w, "error: web password disabled in memory; disk update failed, retry before restarting")
			return
		}
		v.record = next
	}
	fmt.Fprintf(w, "URL: https://%s\nTLS SHA-256: %s\nWeb token enabled: %t\n", s.address, s.fingerprint, v.record != nil)
}

func (s *console) passwordLogin(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Password string `json:"password"`
	}
	if !readJSON(w, r, 2048, &input) {
		return
	}
	const denied = "Invalid password or token login disabled"
	s.mu.Lock()
	v := &s.web
	if v.record == nil {
		s.mu.Unlock()
		writeError(w, 403, denied)
		return
	}
	if wait := time.Until(v.retryAt); wait > 0 || v.checking {
		s.mu.Unlock()
		w.Header().Set("Retry-After", strconv.Itoa(max(1, int(wait/time.Second)+1)))
		writeError(w, 429, "Web token login temporarily limited")
		return
	}
	epoch, record := v.epoch, v.record
	v.checking = true
	s.mu.Unlock()

	// Limit concurrent Argon2 work to one calculation without blocking
	// streaming, one-time pairing, revocation or lease heartbeats.
	ok := checkPassword(record, []byte(input.Password))
	s.mu.Lock()
	defer s.mu.Unlock()
	v.checking = false
	if v.epoch != epoch {
		writeError(w, 409, "Login state changed")
		return
	}
	if !ok {
		v.failures++
		if v.failures >= 5 {
			v.retryAt = time.Now().Add(time.Minute)
			v.failures = 0
		}
		writeError(w, 403, denied)
		return
	}
	if r.Context().Err() != nil {
		return
	}
	v.failures = 0
	v.retryAt = time.Time{}
	s.startBrowserLocked(w, true)
}
