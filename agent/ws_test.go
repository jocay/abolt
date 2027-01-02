package main

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// Buffer input and output independently, including the part of a frame already
// read by net/http at hijack time.
type wsWire struct {
	net.Conn
	bytes.Buffer
	closed     int
	cleared    bool
	writeUntil time.Time
}

func (w *wsWire) Write(b []byte) (int, error)        { return w.Buffer.Write(b) }
func (w *wsWire) Close() error                       { w.closed++; return nil }
func (w *wsWire) SetDeadline(d time.Time) error      { w.cleared = d.IsZero(); return nil }
func (w *wsWire) SetWriteDeadline(d time.Time) error { w.writeUntil = d; return nil }
func (w *wsWire) SetReadDeadline(time.Time) error    { return nil }
func (w *wsWire) Read(b []byte) (int, error)         { return w.Buffer.Read(b) }

type wsHijacker struct {
	*httptest.ResponseRecorder
	wire  *wsWire
	input []byte
}

func (w *wsHijacker) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return w.wire, bufio.NewReadWriter(bufio.NewReader(bytes.NewReader(w.input)), bufio.NewWriter(w.wire)), nil
}

func wsRequest(path string) *http.Request {
	r := httptest.NewRequest("GET", "https://phone.example"+path, nil)
	r.Header.Set("Connection", "keep-alive, UpGrade")
	r.Header.Set("Upgrade", "WebSocket")
	r.Header.Set("Sec-WebSocket-Version", "13")
	r.Header.Set("Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==")
	return r
}

func clientFrame(first byte, data []byte) []byte {
	raw := []byte{first}
	switch {
	case len(data) < 126:
		raw = append(raw, 0x80|byte(len(data)))
	case len(data) <= 65535:
		raw = binary.BigEndian.AppendUint16(append(raw, 0xfe), uint16(len(data)))
	default:
		raw = binary.BigEndian.AppendUint64(append(raw, 0xff), uint64(len(data)))
	}
	mask := []byte{0x37, 0xfa, 0x21, 0x3d}
	raw = append(raw, mask...)
	for i, b := range data {
		raw = append(raw, b^mask[i%4])
	}
	return raw
}

func wsPair(frames ...[]byte) (*wsConn, *wsWire) {
	wire := &wsWire{}
	return &wsConn{conn: wire, reader: bufio.NewReader(bytes.NewReader(bytes.Join(frames, nil)))}, wire
}

func serverFrame(t *testing.T, r io.Reader, opcode byte) []byte {
	t.Helper()
	var header [8]byte
	read := func(data []byte) {
		if _, err := io.ReadFull(r, data); err != nil {
			t.Fatal(err)
		}
	}
	read(header[:2])
	if header[0] != 0x80|opcode || header[1]&128 != 0 {
		t.Fatalf("invalid server header: %x", header[:2])
	}
	n := uint64(header[1])
	switch n {
	case 126:
		read(header[:2])
		n = uint64(binary.BigEndian.Uint16(header[:]))
		if n < 126 {
			t.Fatal("non-minimal 16-bit length")
		}
	case 127:
		read(header[:])
		n = binary.BigEndian.Uint64(header[:])
		if n <= 65535 {
			t.Fatal("non-minimal 64-bit length")
		}
	}
	if n > 1<<20 {
		t.Fatalf("unexpected payload size %d", n)
	}
	data := make([]byte, n)
	read(data)
	return data
}

func TestWSHandshake(t *testing.T) {
	for name, change := range map[string]func(*http.Request){
		"method":      func(r *http.Request) { r.Method = "POST" },
		"connection":  func(r *http.Request) { r.Header.Set("Connection", "not-upgrade") },
		"upgrade":     func(r *http.Request) { r.Header.Set("Upgrade", "h2c") },
		"version":     func(r *http.Request) { r.Header.Set("Sec-WebSocket-Version", "12") },
		"missing key": func(r *http.Request) { r.Header.Del("Sec-WebSocket-Key") },
		"short key":   func(r *http.Request) { r.Header.Set("Sec-WebSocket-Key", "YQ==") },
		"duplicate":   func(r *http.Request) { r.Header.Add("Sec-WebSocket-Key", r.Header.Get("Sec-WebSocket-Key")) },
		"body":        func(r *http.Request) { r.ContentLength = 1 },
	} {
		t.Run(name, func(t *testing.T) {
			r := wsRequest("/")
			change(r)
			w := &wsHijacker{httptest.NewRecorder(), &wsWire{}, nil}
			if _, err := upgradeWS(w, r); err == nil || w.Code != 400 || w.wire.cleared {
				t.Fatal("accepted invalid handshake")
			}
		})
	}
	w := &wsHijacker{httptest.NewRecorder(), &wsWire{}, clientFrame(0x81, []byte("hello"))}
	c, err := upgradeWS(w, wsRequest("/"))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if !w.wire.cleared || !strings.HasPrefix(w.wire.String(), "HTTP/1.1 101 Switching Protocols\r\n") ||
		!strings.Contains(w.wire.String(), "Sec-WebSocket-Accept: s3pPLMBiTxaQ9kYGzzhZRbK+xOo=\r\n\r\n") {
		t.Fatalf("bad upgrade: %q", w.wire.String())
	}
	if op, payload, err := c.ReadMessage(0); err != nil || op != wsText || string(payload) != "hello" {
		t.Fatal("lost buffered message")
	}
}

func TestWSMaskedAndExtendedLengths(t *testing.T) {
	for _, n := range []int{0, 1, 125, 126, 65535, 65536, 90000} {
		payload := bytes.Repeat([]byte{0xa7}, n)
		c, wire := wsPair(clientFrame(0x82, payload))
		op, got, err := c.ReadMessage(90000)
		if err != nil || op != wsBinary || !bytes.Equal(payload, got) {
			t.Fatalf("read %d: %v", n, err)
		}
		now := time.Now()
		if err := c.WriteBinary(got); err != nil {
			t.Fatal(err)
		}
		if wire.writeUntil.Before(now.Add(5*time.Second)) || wire.writeUntil.After(time.Now().Add(5*time.Second)) {
			t.Fatal("wrong write deadline")
		}
		if !bytes.Equal(payload, serverFrame(t, wire, wsBinary)) || wire.Len() != 0 {
			t.Fatalf("write %d", n)
		}
	}
}

func TestWSFragmentsAndPing(t *testing.T) {
	data := []byte("你好")
	c, wire := wsPair(clientFrame(1, data[:1]), clientFrame(0x89, []byte("ping")), clientFrame(0, data[1:3]),
		clientFrame(0x8a, nil), clientFrame(0x80, data[3:]))
	op, got, err := c.ReadMessage(int64(len(data)))
	if err != nil || op != wsText || !bytes.Equal(got, data) {
		t.Fatal(op, got, err)
	}
	if string(serverFrame(t, wire, wsPong)) != "ping" || wire.Len() != 0 {
		t.Fatal("missing pong")
	}
	if c.WritePing(make([]byte, 126)) == nil || c.WritePing([]byte("test")) != nil || string(serverFrame(t, wire, wsPing)) != "test" {
		t.Fatal("invalid ping handling")
	}
}

func TestWSRejectedFrames(t *testing.T) {
	for _, tc := range []struct {
		name  string
		frame []byte
		code  uint16
	}{
		{"unmasked", []byte{0x81, 0}, 1002},
		{"reserved", []byte{0xc1, 128}, 1002},
		{"unknown", []byte{0x83, 128}, 1002},
		{"short extended", []byte{0x82, 254, 0, 1}, 1002},
		{"negative length", []byte{0x82, 255, 128, 0, 0, 0, 0, 0, 0, 0}, 1002},
		{"unexpected continuation", clientFrame(0x80, nil), 1002},
		{"interrupted", append(clientFrame(2, nil), clientFrame(0x81, nil)...), 1002},
		{"fragmented control", clientFrame(9, nil), 1002},
		{"oversize ping", clientFrame(0x89, make([]byte, 126)), 1002},
		{"message limit", clientFrame(0x82, make([]byte, 65537)), 1009},
		{"fragment limit", append(clientFrame(2, make([]byte, 65536)), clientFrame(0x80, []byte{1})...), 1009},
		{"bad UTF-8", clientFrame(0x81, []byte{255}), 1007},
		{"one-byte close", clientFrame(0x88, []byte{1}), 1002},
		{"reserved close", clientFrame(0x88, []byte{3, 238}), 1002},
		{"bad close reason", clientFrame(0x88, []byte{3, 232, 255}), 1007},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, wire := wsPair(tc.frame)
			if _, _, err := c.ReadMessage(0); err == nil || wire.closed != 1 {
				t.Fatal("accepted invalid frame")
			}
			got := serverFrame(t, wire, wsClose)
			if len(got) < 2 || binary.BigEndian.Uint16(got) != tc.code {
				t.Fatalf("bad close: %x", got)
			}
		})
	}
}

func TestWSClose(t *testing.T) {
	for _, payload := range [][]byte{nil, {3, 232, 'o', 'k'}} {
		c, wire := wsPair(clientFrame(0x88, payload))
		if op, _, err := c.ReadMessage(0); op != wsClose || !errors.Is(err, io.EOF) {
			t.Fatal(op, err)
		}
		if !bytes.Equal(serverFrame(t, wire, wsClose), payload) {
			t.Fatal("wrong close reply")
		}
		c.Close()
		c.Close()
		if wire.closed != 1 || c.WriteText(nil) == nil {
			t.Fatal("close not final")
		}
	}
}

func TestWSConcurrentWrites(t *testing.T) {
	c, wire := wsPair()
	var wg sync.WaitGroup
	for i := 0; i < 64; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := c.WriteBinary(bytes.Repeat([]byte{byte(i)}, 1024)); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	seen := map[byte]bool{}
	for range 64 {
		frame := serverFrame(t, wire, wsBinary)
		if len(frame) != 1024 || seen[frame[0]] || !bytes.Equal(frame, bytes.Repeat(frame[:1], 1024)) {
			t.Fatal("interleaved write")
		}
		seen[frame[0]] = true
	}
	if wire.Len() != 0 {
		t.Fatal("unexpected bytes")
	}
}

func TestWSRealUpgrade(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgradeWS(w, r)
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		op, data, err := conn.ReadMessage(0)
		if err != nil || op != wsText || string(data) != "first" {
			t.Errorf("unexpected message %d %q %v", op, data, err)
			return
		}
		if err := conn.WriteText([]byte("ready")); err != nil {
			t.Error(err)
		}
	}))
	defer server.Close()
	client, err := net.DialTimeout("tcp", server.Listener.Addr().String(), 3*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	client.SetDeadline(time.Now().Add(3 * time.Second))
	request := "GET / HTTP/1.1\r\nHost: phone.example\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n" +
		"Sec-WebSocket-Version: 13\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n\r\n"
	if _, err := client.Write(append([]byte(request), clientFrame(0x81, []byte("first"))...)); err != nil {
		t.Fatal(err)
	}
	reader := bufio.NewReader(client)
	resp, err := http.ReadResponse(reader, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 101 || string(serverFrame(t, reader, wsText)) != "ready" {
		t.Fatal("HTTP upgrade did not preserve the first frame")
	}
}
