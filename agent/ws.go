package main

import (
	"bufio"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	wsText         = 1
	wsBinary       = 2
	wsClose        = 8
	wsPing         = 9
	wsPong         = 10
	wsWriteTimeout = 5 * time.Second
)

// One reader, any number of writers. Keep the hijacker's reader since it can
// already contain part of the first frame.
type wsConn struct {
	conn      net.Conn
	reader    *bufio.Reader
	writeMu   sync.Mutex
	sentClose bool
	closeOnce sync.Once
	closeErr  error
}

func validWSRequest(r *http.Request) bool {
	if r.Method != http.MethodGet || r.ProtoMajor != 1 || r.ProtoMinor < 1 ||
		r.ContentLength != 0 || len(r.TransferEncoding) != 0 ||
		len(r.Header.Values("Upgrade")) != 1 || !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") ||
		len(r.Header.Values("Sec-WebSocket-Version")) != 1 || r.Header.Get("Sec-WebSocket-Version") != "13" ||
		len(r.Header.Values("Sec-WebSocket-Key")) != 1 {
		return false
	}
	nonce, err := base64.StdEncoding.DecodeString(r.Header.Get("Sec-WebSocket-Key"))
	if err != nil || len(nonce) != 16 {
		return false
	}
	for _, header := range r.Header.Values("Connection") {
		for _, token := range strings.Split(header, ",") {
			if strings.EqualFold(strings.TrimSpace(token), "upgrade") {
				return true
			}
		}
	}
	return false
}

func upgradeWS(w http.ResponseWriter, r *http.Request) (*wsConn, error) {
	if !validWSRequest(r) {
		http.Error(w, "Invalid WebSocket handshake", http.StatusBadRequest)
		return nil, errors.New("invalid websocket handshake")
	}
	conn, rw, err := http.NewResponseController(w).Hijack()
	if errors.Is(err, http.ErrNotSupported) {
		if h, ok := w.(http.Hijacker); ok {
			conn, rw, err = h.Hijack()
		}
	}
	if err != nil {
		http.Error(w, "WebSocket upgrade unavailable", http.StatusInternalServerError)
		return nil, err
	}
	if err = conn.SetDeadline(time.Time{}); err != nil {
		conn.Close()
		return nil, err
	}
	hash := sha1.Sum([]byte(r.Header.Get("Sec-WebSocket-Key") + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
	if err = conn.SetWriteDeadline(time.Now().Add(wsWriteTimeout)); err == nil {
		_, err = fmt.Fprintf(rw, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: %s\r\n\r\n", base64.StdEncoding.EncodeToString(hash[:]))
	}
	if err == nil {
		err = rw.Flush()
	}
	if err != nil {
		conn.Close()
		return nil, err
	}
	return &wsConn{conn: conn, reader: rw.Reader}, nil
}

func (c *wsConn) Close() error {
	c.closeOnce.Do(func() { c.closeErr = c.conn.Close() })
	return c.closeErr
}

func (c *wsConn) WriteText(data []byte) error {
	if !utf8.Valid(data) {
		return errors.New("invalid websocket text")
	}
	return c.writeFrame(wsText, data)
}
func (c *wsConn) WriteBinary(data []byte) error { return c.writeFrame(wsBinary, data) }
func (c *wsConn) WritePing(data []byte) error   { return c.writeFrame(wsPing, data) }

func validCloseCode(code uint16) bool {
	return code >= 3000 && code <= 4999 || code >= 1000 && code <= 1014 && code != 1004 && code != 1005 && code != 1006
}

func (c *wsConn) WriteClose(code uint16, reason string) error {
	if !validCloseCode(code) || len(reason) > 123 || !utf8.ValidString(reason) {
		return errors.New("invalid websocket close")
	}
	return c.writeFrame(wsClose, append(binary.BigEndian.AppendUint16(nil, code), reason...))
}

func (c *wsConn) writeFrame(opcode byte, data []byte) error {
	if opcode >= wsClose && len(data) > 125 {
		return errors.New("oversize websocket control frame")
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if c.sentClose {
		return net.ErrClosed
	}
	if opcode == wsClose {
		c.sentClose = true
	}
	var header [10]byte
	header[0] = 0x80 | opcode
	n := 2
	switch {
	case len(data) <= 125:
		header[1] = byte(len(data))
	case len(data) <= 65535:
		header[1], n = 126, 4
		binary.BigEndian.PutUint16(header[2:], uint16(len(data)))
	default:
		header[1], n = 127, 10
		binary.BigEndian.PutUint64(header[2:], uint64(len(data)))
	}
	err := c.conn.SetWriteDeadline(time.Now().Add(wsWriteTimeout))
	if err == nil {
		buffers := net.Buffers{header[:n]}
		if len(data) != 0 {
			buffers = append(buffers, data)
		}
		_, err = buffers.WriteTo(c.conn)
	}
	if err != nil {
		c.Close()
	}
	return err
}

func (c *wsConn) ReadMessage(maxBytes int64) (opcode byte, payload []byte, err error) {
	if maxBytes <= 0 {
		maxBytes = 64 << 10
	}
	defer func() {
		if err != nil {
			c.Close()
		}
	}()
	reject := func(code uint16, reason string) (byte, []byte, error) {
		_ = c.WriteClose(code, reason)
		return 0, nil, errors.New(reason)
	}
	var head [8]byte
	for {
		if _, err = io.ReadFull(c.reader, head[:2]); err != nil {
			return 0, nil, err
		}
		final, op := head[0]&0x80 != 0, head[0]&15
		size := uint64(head[1] & 127)
		if head[0]&0x70 != 0 || head[1]&0x80 == 0 {
			return reject(1002, "invalid frame flags or missing mask")
		}
		switch op {
		case 0:
			if opcode == 0 {
				return reject(1002, "unexpected continuation")
			}
		case wsText, wsBinary:
			if opcode != 0 {
				return reject(1002, "missing continuation")
			}
			opcode = op
		case wsClose, wsPing, wsPong:
			if !final || size > 125 {
				return reject(1002, "invalid control frame")
			}
		default:
			return reject(1002, "invalid opcode")
		}
		switch size {
		case 126:
			if _, err = io.ReadFull(c.reader, head[:2]); err != nil {
				return 0, nil, err
			}
			size = uint64(binary.BigEndian.Uint16(head[:]))
			if size < 126 {
				return reject(1002, "non-minimal frame length")
			}
		case 127:
			if _, err = io.ReadFull(c.reader, head[:]); err != nil {
				return 0, nil, err
			}
			size = binary.BigEndian.Uint64(head[:])
			if size <= 65535 || size>>63 != 0 {
				return reject(1002, "invalid frame length")
			}
		}
		if op < wsClose && size > uint64(maxBytes)-uint64(len(payload)) {
			return reject(1009, "message too large")
		}
		if _, err = io.ReadFull(c.reader, head[:4]); err != nil {
			return 0, nil, err
		}
		var frame []byte
		if op >= wsClose {
			frame = make([]byte, size)
		} else {
			start := len(payload)
			payload = append(payload, make([]byte, size)...)
			frame = payload[start:]
		}
		if _, err = io.ReadFull(c.reader, frame); err != nil {
			return 0, nil, err
		}
		for i := range frame {
			frame[i] ^= head[i%4]
		}
		switch op {
		case wsPing:
			if err = c.writeFrame(wsPong, frame); err != nil {
				return 0, nil, err
			}
		case wsPong:
			continue
		case wsClose:
			if len(frame) == 1 || len(frame) >= 2 && !validCloseCode(binary.BigEndian.Uint16(frame)) {
				return reject(1002, "invalid close code")
			}
			if len(frame) > 2 && !utf8.Valid(frame[2:]) {
				return reject(1007, "invalid close reason")
			}
			_ = c.writeFrame(wsClose, frame)
			return wsClose, frame, io.EOF
		default:
			if final {
				if opcode == wsText && !utf8.Valid(payload) {
					return reject(1007, "invalid UTF-8")
				}
				return opcode, payload, nil
			}
		}
	}
}
