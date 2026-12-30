// The Android build also matches the linux build tag for Unix socket credentials.
//go:build linux

package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"syscall"
	"time"
	"unicode/utf16"
)

const maxBridgePayload = 8 << 20

type bridge struct{ key []byte }

func (b bridge) open(ctx context.Context, name string) (*net.UnixConn, error) {
	dialer := net.Dialer{Timeout: 2 * time.Second}
	raw, err := dialer.DialContext(ctx, "unix", "@abolt."+name)
	if err != nil { return nil, err }
	conn := raw.(*net.UnixConn)
	fail := func(err error) (*net.UnixConn, error) { conn.Close(); return nil, err }
	fd, err := conn.SyscallConn()
	if err != nil { return fail(err) }
	var peer *syscall.Ucred
	var peerErr error
	if err := fd.Control(func(s uintptr) {
		peer, peerErr = syscall.GetsockoptUcred(int(s), syscall.SOL_SOCKET, syscall.SO_PEERCRED)
	}); err != nil { return fail(err) }
	if peerErr != nil || peer == nil || peer.Uid != 0 { return fail(errors.New("bridge peer is not root")) }
	deadline := time.Now().Add(14 * time.Second)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) { deadline = d }
	if err := conn.SetDeadline(deadline); err != nil { return fail(err) }
	return conn, nil
}

// DataOutputStream.writeUTF uses modified UTF-8, including surrogate pairs and an escaped NUL.
func writeJavaUTF(dst *bytes.Buffer, s string) error {
	encoded := make([]byte, 0, len(s))
	for _, c := range utf16.Encode([]rune(s)) {
		switch {
		case c > 0 && c <= 0x7f:
			encoded = append(encoded, byte(c))
		case c <= 0x7ff:
			encoded = append(encoded, byte(0xc0|(c>>6)), byte(0x80|(c&0x3f)))
		default:
			encoded = append(encoded, byte(0xe0|(c>>12)), byte(0x80|((c>>6)&0x3f)), byte(0x80|(c&0x3f)))
		}
	}
	if len(encoded) > 65535 { return errors.New("bridge argument is too long") }
	binary.Write(dst, binary.BigEndian, uint16(len(encoded)))
	dst.Write(encoded)
	return nil
}

type bridgeRejection string
func (e bridgeRejection) Error() string { return string(e) }

func readReply(r io.Reader) ([]byte, error) {
	var header [5]byte
	if _, err := io.ReadFull(r, header[:]); err != nil { return nil, err }
	size := binary.BigEndian.Uint32(header[1:])
	if size > maxBridgePayload || header[0] > 1 { return nil, errors.New("invalid bridge response") }
	data := make([]byte, size)
	if _, err := io.ReadFull(r, data); err != nil { return nil, err }
	if header[0] == 0 { return nil, bridgeRejection(data) }
	return data, nil
}

func (b bridge) call(ctx context.Context, args ...string) ([]byte, error) {
	var message bytes.Buffer
	message.Write(b.key)
	binary.Write(&message, binary.BigEndian, uint32(len(args)))
	for _, arg := range args { if err := writeJavaUTF(&message, arg); err != nil { return nil, err } }
	conn, err := b.open(ctx, "bridge")
	if err != nil { return nil, err }
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	if _, err := message.WriteTo(conn); err != nil { return nil, err }
	return readReply(conn)
}

type geometry struct {
	ID string `json:"geometry_id"`
	Width int `json:"width"`
	Height int `json:"height"`
	Rotation int `json:"rotation"`
}

type videoSource struct {
	conn *net.UnixConn
	reader *bufio.Reader
	geometry
}

func (b bridge) video(ctx context.Context, ws string, video videoSettings) (*videoSource, error) {
	var request bytes.Buffer
	request.Write(b.key)
	if video != defaultVideo {
		if err := writeJavaUTF(&request, "video/2"); err != nil { return nil, err }
	}
	if err := writeJavaUTF(&request, ws); err != nil { return nil, err }
	if video != defaultVideo {
		fields := [3]int32{int32(video.Size), int32(video.FPS), int32(video.Bitrate)}
		if err := binary.Write(&request, binary.BigEndian, fields); err != nil { return nil, err }
	}
	conn, err := b.open(ctx, "video")
	if err != nil { return nil, err }
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	fail := func(err error) (*videoSource, error) { conn.Close(); return nil, err }
	if _, err := request.WriteTo(conn); err != nil { return fail(err) }
	source := &videoSource{conn: conn, reader: bufio.NewReader(conn)}
	reply, err := readReply(source.reader)
	if err != nil { return fail(err) }
	if err := json.Unmarshal(reply, &source.geometry); err != nil { return fail(err) }
	short, long := video.Size, video.Size*16/9
	if source.ID == "" || !((source.Width == short && source.Height == long) || (source.Width == long && source.Height == short)) {
		return fail(errors.New("bridge returned invalid geometry"))
	}
	return source, nil
}

func (s *videoSource) next() (int64, []byte, error) {
	if err := s.conn.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil { return 0, nil, err }
	var head [12]byte
	if _, err := io.ReadFull(s.reader, head[:4]); err != nil { return 0, nil, err }
	size := binary.BigEndian.Uint32(head[:4])
	if size == 0 { return 0, nil, nil }
	if size > maxBridgePayload { return 0, nil, fmt.Errorf("invalid video access unit length %d", size) }
	if _, err := io.ReadFull(s.reader, head[4:]); err != nil { return 0, nil, err }
	data := make([]byte, size)
	_, err := io.ReadFull(s.reader, data)
	return int64(binary.BigEndian.Uint64(head[4:])), data, err
}
