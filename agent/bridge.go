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
	"image/jpeg"
	"io"
	"strconv"
	"net"
	"syscall"
	"time"
)

const maxBridgePayload = 10 << 20 // Full-size RGBA PNG plus bounded accessibility metadata.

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
	maxDeadline := time.Now().Add(70 * time.Second)
	deadline := time.Now().Add(14 * time.Second)
	if d, ok := ctx.Deadline(); ok {
		if d.After(maxDeadline) {
			deadline = maxDeadline
		} else {
			deadline = d
		}
	}
	if err := conn.SetDeadline(deadline); err != nil { return fail(err) }
	return conn, nil
}

type bridgeRejection string
func (e bridgeRejection) Error() string { return string(e) }

type bridgeTransportError struct{ err error }
func (e bridgeTransportError) Error() string { return e.err.Error() }
func (e bridgeTransportError) Unwrap() error { return e.err }

func wrapTransportError(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	var rejected bridgeRejection
	if errors.As(err, &rejected) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil {
		return err
	}
	return bridgeTransportError{err: err}
}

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
	if err := ctx.Err(); err != nil { return nil, err }
	var message bytes.Buffer
	message.Write(b.key)
	binary.Write(&message, binary.BigEndian, uint32(len(args)))
	for _, arg := range args { if err := writeJavaUTF(&message, arg); err != nil { return nil, err } }
	conn, err := b.open(ctx, "bridge")
	if err != nil { return nil, wrapTransportError(ctx, err) }
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	if err := ctx.Err(); err != nil { return nil, err }
	if _, err := message.WriteTo(conn); err != nil { return nil, wrapTransportError(ctx, err) }
	reply, err := readReply(conn)
	return reply, wrapTransportError(ctx, err)
}

// One RPC carries a length-prefixed JSON observation and optional JPEG or PNG.
// This avoids a second bridge round trip and double base64 encoding.
func (b bridge) observe(ctx context.Context, ws, mode string, readOnly bool, filter, query, imageFormat string) (meta []byte, snapshot string, img []byte, mime string, err error) {
	return b.observeAccess(ctx, ws, mode, strconv.FormatBool(readOnly), readOnly, filter, query, imageFormat)
}

func (b bridge) observeManual(ctx context.Context, ws, mode, filter, query, imageFormat string) (meta []byte, snapshot string, img []byte, mime string, err error) {
	return b.observeAccess(ctx, ws, mode, "manual", false, filter, query, imageFormat)
}

func (b bridge) observeAccess(ctx context.Context, ws, mode, access string, readOnly bool, filter, query, imageFormat string) (meta []byte, snapshot string, img []byte, mime string, err error) {
	data, err := b.call(ctx, "ai-observe", ws, mode, access, filter, query, imageFormat)
	if err != nil { return nil, "", nil, "", err }
	bad := errors.New("invalid observation from bridge")
	if len(data) < 4 { return nil, "", nil, "", bad }
	n := int(binary.BigEndian.Uint32(data))
	if n <= 0 || n > len(data)-4 { return nil, "", nil, "", bad }
	meta, img = data[4:4+n], data[4+n:]
	var obs struct {
		geometry
		Workspace  string `json:"workspace_id"`
		Snapshot   string `json:"snapshot_id"`
		ReadOnly   bool   `json:"read_only"`
		ImageError string `json:"image_error"`
		ImageMIME  string `json:"image_mime"`
	}
	if json.Unmarshal(meta, &obs) != nil || obs.Workspace != ws || obs.ReadOnly != readOnly || (obs.Snapshot == "") != readOnly || obs.ID == "" {
		return nil, "", nil, "", bad
	}
	mime = obs.ImageMIME
	if mime == "" {
		mime = "image/png"
	}
	switch {
	case mode == "controls" || (mode == "both" && obs.ImageError != ""):
		if len(img) != 0 { return nil, "", nil, "", bad }
	case mime == "image/png":
		if len(img) < 24 || !bytes.HasPrefix(img, []byte("\x89PNG\r\n\x1a\n")) ||
			int(binary.BigEndian.Uint32(img[16:20])) != obs.Width || int(binary.BigEndian.Uint32(img[20:24])) != obs.Height {
			return nil, "", nil, "", bad
		}
	case mime == "image/jpeg":
		// JPEG may be downscaled while the metadata retains logical display coordinates.
		size, err := jpeg.DecodeConfig(bytes.NewReader(img))
		if err != nil || size.Width <= 0 || size.Height <= 0 || size.Width > obs.Width || size.Height > obs.Height {
			return nil, "", nil, "", bad
		}
	default:
		return nil, "", nil, "", bad
	}
	return meta, obs.Snapshot, img, mime, nil
}

type geometry struct {
	ID string `json:"geometry_id"`
	Width int `json:"width"`
	Height int `json:"height"`
	Rotation int `json:"rotation"`
}

type videoSource struct {
	conn net.Conn
	reader *bufio.Reader
	scratch []byte // Owned by the single synchronous read/packetize/write loop.
	header [16]byte
	profiled bool
	queueUs uint32
	geometry
}

func (b bridge) video(ctx context.Context, ws string, video videoSettings, readOnly bool) (*videoSource, error) {
	var request bytes.Buffer
	request.Write(b.key)
	if err := writeJavaUTF(&request, "video/4"); err != nil { return nil, err }
	if err := writeJavaUTF(&request, ws); err != nil { return nil, err }
	fields := [3]int32{int32(video.Size), int32(video.FPS), int32(video.Bitrate)}
	if err := binary.Write(&request, binary.BigEndian, fields); err != nil { return nil, err }
	if err := writeJavaUTF(&request, video.Latency); err != nil { return nil, err }
	if readOnly {
		request.WriteByte(1)
	} else {
		request.WriteByte(0)
	}
	conn, err := b.open(ctx, "video")
	if err != nil { return nil, err }
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	fail := func(err error) (*videoSource, error) { conn.Close(); return nil, err }
	if _, err := request.WriteTo(conn); err != nil { return fail(err) }
	source := &videoSource{conn: conn, reader: bufio.NewReader(conn), profiled: true}
	reply, err := readReply(source.reader)
	if err != nil { return fail(err) }
	if err := json.Unmarshal(reply, &source.geometry); err != nil { return fail(err) }
	short, long := min(source.Width, source.Height), max(source.Width, source.Height)
	valid := short == video.Size && long == video.Size*16/9
	if readOnly {
		// Spectators follow the existing display without resizing it.
		valid = short > 0 && long <= 2560
	}
	if source.ID == "" || !valid {
		return fail(errors.New("bridge returned invalid geometry"))
	}
	return source, nil
}

func (s *videoSource) frameBuffer(n int) []byte {
	// Never pin a multi-megabyte keyframe for the lifetime of an idle session.
	const maxRetained = 512 << 10
	if n > maxRetained { return make([]byte, n) }
	if cap(s.scratch) < n {
		s.scratch = make([]byte, min(maxRetained, max(n, max(16<<10, 2*cap(s.scratch)))))
	}
	return s.scratch[:n:n]
}

func (s *videoSource) next() (int64, []byte, error) {
	if err := s.conn.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil { return 0, nil, err }
	head := s.header[:]
	if _, err := io.ReadFull(s.reader, head[:4]); err != nil { return 0, nil, err }
	size := binary.BigEndian.Uint32(head[:4])
	if size == 0 { return 0, nil, nil }
	if size > maxBridgePayload { return 0, nil, fmt.Errorf("invalid video access unit length %d", size) }
	end := 12
	if s.profiled { end = 16 }
	if _, err := io.ReadFull(s.reader, head[4:end]); err != nil { return 0, nil, err }
	if s.profiled { s.queueUs = binary.BigEndian.Uint32(head[12:]) }
	data := s.frameBuffer(int(size))
	_, err := io.ReadFull(s.reader, data)
	return int64(binary.BigEndian.Uint64(head[4:])), data, err
}

type audioSource struct {
	conn net.Conn
	reader *bufio.Reader
}

func (b bridge) audio(ctx context.Context) (*audioSource, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	conn, err := b.open(ctx, "audio")
	if err != nil { return nil, err }
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	fail := func(err error) (*audioSource, error) { conn.Close(); return nil, err }
	var request bytes.Buffer
	request.Write(b.key)
	if err := writeJavaUTF(&request, "audio/1"); err != nil { return fail(err) }
	if _, err := request.WriteTo(conn); err != nil { return fail(err) }
	source := &audioSource{conn: conn, reader: bufio.NewReader(conn)}
	reply, err := readReply(source.reader)
	if err != nil { return fail(err) }
	var format struct {
		Codec string `json:"codec"`
		Rate int `json:"sample_rate"`
		Channels int `json:"channels"`
	}
	if json.Unmarshal(reply, &format) != nil || format.Codec != "opus" || format.Rate != 48000 || format.Channels != 2 {
		return fail(errors.New("invalid audio format"))
	}
	return source, nil
}

func (s *audioSource) next() (int64, []byte, error) {
	if err := s.conn.SetReadDeadline(time.Now().Add(5*time.Second)); err != nil { return 0, nil, err }
	var head [8]byte
	if _, err := io.ReadFull(s.reader, head[:4]); err != nil { return 0, nil, err }
	size := binary.BigEndian.Uint32(head[:4])
	if size == 0 { return 0, nil, nil }
	if size > 4096 { return 0, nil, errors.New("invalid Opus packet length") }
	if _, err := io.ReadFull(s.reader, head[:]); err != nil { return 0, nil, err }
	opus := make([]byte, size)
	_, err := io.ReadFull(s.reader, opus)
	return int64(binary.BigEndian.Uint64(head[:])), opus, err
}

const maxUpload = 256 << 20
const fileTimeout = 3 * time.Minute

type fileConn struct {
	*net.UnixConn
	stop func() bool
}

func (c *fileConn) Close() error {
	c.stop()
	return c.UnixConn.Close()
}

func (b bridge) openFile(ctx context.Context, timeout time.Duration) (*fileConn, error) {
	conn, err := b.open(ctx, "file")
	if err != nil { return nil, err }
	deadline := time.Now().Add(min(timeout, fileTimeout))
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) { deadline = d }
	if err := conn.SetDeadline(deadline); err != nil {
		conn.Close()
		return nil, err
	}
	return &fileConn{conn, context.AfterFunc(ctx, func() { conn.Close() })}, nil
}

func (b bridge) fileRequest(ctx context.Context, op, name string, size int64) (*fileConn, []byte, error) {
	var request bytes.Buffer
	request.Write(b.key)
	if err := writeJavaUTF(&request, op); err != nil { return nil, nil, err }
	if op != "list" {
		if !validFileName(name) { return nil, nil, errors.New("invalid filename") }
		if err := writeJavaUTF(&request, name); err != nil { return nil, nil, err }
	}
	timeout := 14*time.Second
	if op == "upload" || op == "download" { timeout = fileTimeout }
	if op == "upload" {
		if size < 0 || size > maxUpload { return nil, nil, errors.New("invalid upload size") }
		if err := binary.Write(&request, binary.BigEndian, size); err != nil { return nil, nil, err }
	}
	conn, err := b.openFile(ctx, timeout)
	if err != nil { return nil, nil, err }
	if _, err := request.WriteTo(conn); err != nil {
		conn.Close()
		return nil, nil, err
	}
	data, err := readReply(conn)
	if err != nil {
		conn.Close()
		return nil, nil, err
	}
	return conn, data, nil
}

func (b bridge) fileList(ctx context.Context) ([]byte, error) {
	conn, data, err := b.fileRequest(ctx, "list", "", 0)
	if conn != nil { conn.Close() }
	return data, err
}

func (b bridge) fileDelete(ctx context.Context, name string) ([]byte, error) {
	conn, data, err := b.fileRequest(ctx, "delete", name, 0)
	if conn != nil { conn.Close() }
	return data, err
}

func (b bridge) fileUpload(ctx context.Context, name string, size int64, r io.Reader) ([]byte, error) {
	conn, data, err := b.fileRequest(ctx, "upload", name, size)
	if err != nil { return nil, err }
	defer conn.Close()
	var ready struct{ Ready bool }
	if json.Unmarshal(data, &ready) != nil || !ready.Ready { return nil, errors.New("invalid upload handshake") }
	if _, err := io.CopyN(conn, r, size); err != nil { return nil, err }
	return readReply(conn)
}

func (b bridge) fileDownload(ctx context.Context, name string) (int64, io.ReadCloser, error) {
	conn, data, err := b.fileRequest(ctx, "download", name, 0)
	if err != nil { return 0, nil, err }
	var meta struct {
		Name string
		Size *int64
	}
	if json.Unmarshal(data, &meta) != nil || meta.Name != name || meta.Size == nil || *meta.Size < 0 {
		conn.Close()
		return 0, nil, errors.New("invalid download metadata")
	}
	return *meta.Size, conn, nil
}
