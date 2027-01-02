package main

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type fakeInvoker struct {
	calls  int
	closed bool
	fn     func(ctx context.Context, params *mcp.CallToolParams) (*mcp.CallToolResult, error)
}

func (f *fakeInvoker) CallTool(ctx context.Context, params *mcp.CallToolParams) (*mcp.CallToolResult, error) {
	f.calls++
	return f.fn(ctx, params)
}

func (f *fakeInvoker) Close() error {
	f.closed = true
	return nil
}

func TestReadOnlyReconnectsWithBackoff(t *testing.T) {
	dials := 0
	var first, second *fakeInvoker
	mgr := newRemoteManager(func(ctx context.Context) (remoteInvoker, *mcp.InitializeResult, error) {
		dials++
		switch dials {
		case 1:
			first = &fakeInvoker{fn: func(ctx context.Context, params *mcp.CallToolParams) (*mcp.CallToolResult, error) {
				return nil, io.EOF // simulate service restart mid-call
			}}
			return first, &mcp.InitializeResult{Instructions: "ok"}, nil
		case 2:
			return nil, nil, errors.New("dial tcp: connection refused") // still restarting
		default:
			second = &fakeInvoker{fn: func(ctx context.Context, params *mcp.CallToolParams) (*mcp.CallToolResult, error) {
				return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: `{"can_act":true}`}}}, nil
			}}
			return second, &mcp.InitializeResult{Instructions: "ok"}, nil
		}
	}, []time.Duration{time.Millisecond, time.Millisecond, time.Millisecond})

	res, err := mgr.callTool(context.Background(), "get_workspace", map[string]string{"workspace": "ai"})
	if err != nil {
		t.Fatalf("expected read-only recovery, got %v", err)
	}
	if res == nil || len(res.Content) != 1 {
		t.Fatalf("unexpected result: %+v", res)
	}
	if !first.closed || dials != 3 || first.calls != 1 || second.calls != 1 {
		t.Fatalf("unexpected reconnect state: dials=%d first.closed=%t first.calls=%d second.calls=%d",
			dials, first.closed, first.calls, second.calls)
	}
}

func TestWriteNeverReplaysOnDisconnect(t *testing.T) {
	dials := 0
	writeCalls := 0
	var first, second *fakeInvoker
	mgr := newRemoteManager(func(ctx context.Context) (remoteInvoker, *mcp.InitializeResult, error) {
		dials++
		if dials == 1 {
			first = &fakeInvoker{fn: func(ctx context.Context, params *mcp.CallToolParams) (*mcp.CallToolResult, error) {
				if params.Name == "act_on_control" {
					writeCalls++
					return nil, errors.New("read tcp: connection reset by peer")
				}
				return &mcp.CallToolResult{}, nil
			}}
			return first, &mcp.InitializeResult{}, nil
		}
		second = &fakeInvoker{fn: func(ctx context.Context, params *mcp.CallToolParams) (*mcp.CallToolResult, error) {
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: `{"ok":true}`}}}, nil
		}}
		return second, &mcp.InitializeResult{}, nil
	}, []time.Duration{time.Millisecond, time.Millisecond})

	_, err := mgr.callTool(context.Background(), "act_on_control", map[string]any{"workspace": "ai"})
	if err == nil || !strings.Contains(err.Error(), "write_result_uncertain") {
		t.Fatalf("expected write_result_uncertain error, got %v", err)
	}
	if writeCalls != 1 {
		t.Fatalf("write was replayed: writeCalls=%d", writeCalls)
	}
	if !first.closed {
		t.Fatal("broken session was not closed after write transport failure")
	}

	// Next read-only call should seamlessly dial a fresh session to inspect actual state.
	if _, err := mgr.callTool(context.Background(), "observe", map[string]any{"workspace": "ai"}); err != nil {
		t.Fatalf("expected subsequent observe to recover, got %v", err)
	}
	if dials != 2 || second == nil || second.calls != 1 {
		t.Fatalf("unexpected recovery calls: dials=%d second=%+v", dials, second)
	}
}

func TestAuthFailureDoesNotRetry(t *testing.T) {
	dials := 0
	mgr := newRemoteManager(func(ctx context.Context) (remoteInvoker, *mcp.InitializeResult, error) {
		dials++
		return nil, nil, errors.New("HTTP 401 Unauthorized: MCP credential required")
	}, []time.Duration{time.Millisecond, time.Millisecond, time.Millisecond})

	_, err := mgr.callTool(context.Background(), "get_workspace", map[string]string{"workspace": "ai"})
	if err == nil || !isAuthFailure(err) {
		t.Fatalf("expected auth failure, got %v", err)
	}
	if dials != 1 {
		t.Fatalf("auth failure should not retry, dials=%d", dials)
	}
}

func TestToolClassification(t *testing.T) {
	for _, name := range []string{"get_workspace", "get_diagnostics", "list_apps", "observe", "wait_for_handback"} {
		if !isReadOnlyTool(name) {
			t.Errorf("expected %s to be read-only", name)
		}
	}
	for _, name := range []string{"launch_app", "act_on_control", "inject_gesture", "request_help", "unknown"} {
		if isReadOnlyTool(name) {
			t.Errorf("expected %s to be non-read-only", name)
		}
	}
}
