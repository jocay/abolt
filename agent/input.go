//go:build linux

package main

import (
	"bytes"
	"context"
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

func (p *stream) inputCall(ctx context.Context, b bridge, args []string) ([]byte, error) {
	if err := p.ctx.Err(); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	i := &p.input
	if err := inputFrame(&i.frame, args, p.workspace, p.source.ID); err != nil {
		return nil, err
	}
	fresh := i.conn == nil
	if fresh {
		if time.Now().Before(i.retryAfter) {
			i.fallbacks.Add(1)
			return b.call(ctx, args...)
		}
		conn, err := b.open(ctx, "input")
		if err != nil {
			// No input bytes have been sent. Older bridges can still use the original RPC.
			i.retryAfter = time.Now().Add(10 * time.Second)
			i.fallbacks.Add(1)
			return b.call(ctx, args...)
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
		i.drop()
		return nil, err
	}
	if fresh {
		var hello bytes.Buffer
		hello.Write(b.key)
		for _, field := range []string{p.workspace, p.source.ID} {
			if err := writeJavaUTF(&hello, field); err != nil {
				i.drop()
				return nil, err
			}
		}
		if _, err := hello.WriteTo(conn); err != nil {
			i.drop()
			return nil, err
		}
		if _, err := readReply(conn); err != nil {
			i.drop()
			return nil, err
		}
		i.connections.Add(1)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := p.ctx.Err(); err != nil {
		return nil, err
	}
	// A partial write or a missing acknowledgement is ambiguous. Never replay it.
	if _, err := i.frame.WriteTo(conn); err != nil {
		i.drop()
		return nil, err
	}
	data, err := readReply(conn)
	if err == nil {
		i.confirmed.Add(1)
	}
	var rejected bridgeRejection
	if err != nil && !errors.As(err, &rejected) {
		i.drop()
	}
	return data, err
}
