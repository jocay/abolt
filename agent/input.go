//go:build linux

package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"net"
	"sync/atomic"
	"time"
)

// Owned by one stream, serialized by console.inputLock for both WebRTC and
// HTTPS. Cancellation closes the socket directly, never taking that lock.
type inputPipe struct {
	conn        *net.UnixConn
	stop        func() bool
	retryAfter  time.Time
	frame       bytes.Buffer
	compact     bool
	connections atomic.Uint64
	confirmed   atomic.Uint64
	fallbacks   atomic.Uint64
}

func (i *inputPipe) drop() {
	if i.conn != nil {
		i.stop()
		i.conn.Close()
		i.conn, i.stop = nil, nil
	}
}

// The browser carries a 32-bit sequence before the motion opcode. Each
// ordered channel is already bound to one immutable stream and geometry.
var motionNames = [...]string{"down", "move", "up", "cancel"}

func decodeMotion(raw []byte, geometry string) (inputEvent, uint32, bool) {
	if len(raw) != 9 && len(raw) != 13 {
		return inputEvent{}, 0, false
	}
	sequence, op := binary.BigEndian.Uint32(raw), raw[4]
	if sequence == 0 || op < 5 || op > 9 || (op == 9) != (len(raw) == 13) {
		return inputEvent{}, 0, false
	}
	xy := make([]int, (len(raw)-5)/2)
	for j := range xy {
		xy[j] = int(int16(binary.BigEndian.Uint16(raw[5+2*j:])))
	}
	e := inputEvent{Action: "scroll", Geometry: geometry, Points: xy}
	if op != 9 {
		e.Action, e.Value = "pointer", motionNames[op-5]
	}
	return e, sequence, true
}

func (i *inputPipe) motion(e inputEvent) {
	i.frame.Reset()
	if e.Action == "scroll" {
		i.frame.WriteByte(9)
	} else {
		for index, phase := range motionNames {
			if phase == e.Value {
				i.frame.WriteByte(byte(index + 5))
				break
			}
		}
	}
	for _, point := range e.Points {
		i.frame.WriteByte(byte(point >> 8))
		i.frame.WriteByte(byte(point))
	}
}

func (p *stream) inputCall(ctx context.Context, b bridge, args []string, event inputEvent) (data []byte, err error) {
	if err := p.ctx.Err(); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	started := time.Now()
	defer func() { p.metrics.input.add(time.Since(started)) }()
	i := &p.input
	fallback := func() ([]byte, error) {
		i.fallbacks.Add(1)
		legacy, problem := event.arguments(p, true)
		if problem != "" {
			return nil, errors.New(problem)
		}
		return b.call(ctx, legacy...)
	}
	// Do not apply queued events after a transport failure, including an
	// unconfirmed DOWN. A normal negative reply keeps the protocol in sync.
	defer func() {
		var rejected bridgeRejection
		if err != nil && !errors.As(err, &rejected) {
			i.drop()
			p.close()
		}
	}()
	fresh := i.conn == nil
	if fresh {
		if time.Now().Before(i.retryAfter) {
			return fallback()
		}
		conn, err := b.open(ctx, "input")
		if err != nil {
			// No input bytes have been sent. Older bridges can still use the original RPC.
			i.retryAfter = time.Now().Add(10 * time.Second)
			return fallback()
		}
		i.conn = conn
		i.stop = context.AfterFunc(p.ctx, func() { conn.Close() })
	}
	conn := i.conn
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer func() {
		if !stop() {
			i.drop()
		}
	}()
	deadline := time.Now().Add(3 * time.Second)
	if limit, ok := ctx.Deadline(); ok && limit.Before(deadline) {
		deadline = limit
	}
	if err := conn.SetDeadline(deadline); err != nil {
		return nil, err
	}
	if fresh {
		var hello bytes.Buffer
		hello.Write(b.key)
		for _, field := range []string{p.workspace, p.source.ID} {
			if err := writeJavaUTF(&hello, field); err != nil {
				return nil, err
			}
		}
		if _, err := hello.WriteTo(conn); err != nil {
			return nil, err
		}
		features, err := readReply(conn)
		if err != nil {
			i.drop()
			return nil, err
		}
		i.compact = len(features) == 1 && features[0] == 2
		i.connections.Add(1)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := p.ctx.Err(); err != nil {
		return nil, err
	}
	// A nil argument vector represents a validated high-frequency motion.
	if args == nil && i.compact {
		i.motion(event)
	} else {
		if args == nil {
			args, _ = event.arguments(p, true)
		}
		if err := inputFrame(&i.frame, args, p.workspace, p.source.ID); err != nil {
			return nil, err
		}
	}
	// A partial write or a missing acknowledgement is ambiguous. Never replay it.
	if _, err := i.frame.WriteTo(conn); err != nil {
		return nil, err
	}
	data, err = readReply(conn)
	if err == nil {
		i.confirmed.Add(1)
	}
	return data, err
}
