// abolt-mcp exposes a phone's authenticated HTTPS MCP tools over local stdio.
// The desktop client never needs the Android root shell or a browser cookie.
package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const clientVersion = "0.4.4-p4.4"

var defaultBackoff = []time.Duration{
	400 * time.Millisecond,
	1000 * time.Millisecond,
	2000 * time.Millisecond,
}

type authenticated struct {
	http.RoundTripper
	token string
}

func (a authenticated) RoundTrip(r *http.Request) (*http.Response, error) {
	req := r.Clone(r.Context())
	req.Header.Set("Authorization", "Bearer "+a.token)
	return a.RoundTripper.RoundTrip(req)
}

func isReadOnlyTool(name string) bool {
	switch name {
	case "get_workspace", "get_diagnostics", "list_apps", "observe", "wait_for_handback", "wait_for_text":
		return true
	default:
		return false
	}
}

func isAuthFailure(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "401") ||
		strings.Contains(msg, "403") ||
		strings.Contains(msg, "unauthorized") ||
		strings.Contains(msg, "mcp credential") ||
		strings.Contains(msg, "invalid origin")
}

func isRetryableTransportError(err error) bool {
	if err == nil || isAuthFailure(err) {
		return false
	}
	if errors.Is(err, context.Canceled) {
		return false
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return true
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		return true
	}
	msg := strings.ToLower(err.Error())
	for _, needle := range []string{
		"connection refused", "connection reset", "broken pipe", "eof",
		"timeout", "timed out", "no route to host", "network is unreachable",
		"client is closing", "connection closed", "session closed",
		"tls handshake", "bad gateway", "service unavailable", "502", "503", "504",
	} {
		if strings.Contains(msg, needle) {
			return true
		}
	}
	return false
}

type remoteInvoker interface {
	CallTool(ctx context.Context, params *mcp.CallToolParams) (*mcp.CallToolResult, error)
	Close() error
}

type remoteManager struct {
	mu      sync.Mutex
	dial    func(ctx context.Context) (remoteInvoker, *mcp.InitializeResult, error)
	backoff []time.Duration
	session remoteInvoker
	initRes *mcp.InitializeResult
}

func newRemoteManager(dial func(ctx context.Context) (remoteInvoker, *mcp.InitializeResult, error), backoff []time.Duration) *remoteManager {
	if len(backoff) == 0 {
		backoff = defaultBackoff
	}
	return &remoteManager{dial: dial, backoff: backoff}
}

func (m *remoteManager) close() {
	m.mu.Lock()
	s := m.session
	m.session = nil
	m.mu.Unlock()
	if s != nil {
		_ = s.Close()
	}
}

func (m *remoteManager) drop(target remoteInvoker) {
	m.mu.Lock()
	if m.session == target {
		m.session = nil
	}
	m.mu.Unlock()
	if target != nil {
		_ = target.Close()
	}
}

func sleepContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (m *remoteManager) ensureSession(ctx context.Context) (remoteInvoker, *mcp.InitializeResult, error) {
	m.mu.Lock()
	if m.session != nil {
		s, res := m.session, m.initRes
		m.mu.Unlock()
		return s, res, nil
	}
	m.mu.Unlock()

	var lastErr error
	attempts := len(m.backoff) + 1
	for attempt := 0; attempt < attempts; attempt++ {
		if attempt > 0 {
			if err := sleepContext(ctx, m.backoff[attempt-1]); err != nil {
				return nil, nil, lastErr
			}
		}
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}
		s, res, err := m.dial(ctx)
		if err == nil {
			m.mu.Lock()
			if m.session != nil {
				// Another goroutine connected concurrently; keep the existing session.
				existing, existingRes := m.session, m.initRes
				m.mu.Unlock()
				_ = s.Close()
				return existing, existingRes, nil
			}
			m.session = s
			m.initRes = res
			m.mu.Unlock()
			return s, res, nil
		}
		lastErr = err
		if !isRetryableTransportError(err) {
			return nil, nil, err
		}
	}
	return nil, nil, lastErr
}

func (m *remoteManager) callTool(ctx context.Context, name string, args any) (*mcp.CallToolResult, error) {
	readOnly := isReadOnlyTool(name)
	maxAttempts := 1
	if readOnly {
		maxAttempts = len(m.backoff) + 1
	}

	var lastErr error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if attempt > 0 {
			if err := sleepContext(ctx, m.backoff[attempt-1]); err != nil {
				return nil, lastErr
			}
		}
		session, _, err := m.ensureSession(ctx)
		if err != nil {
			if !readOnly {
				return nil, fmt.Errorf("phone_unreachable: could not connect before executing %s (%w); write was not sent, check connection and get_workspace", name, err)
			}
			return nil, err
		}

		res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
		if err == nil {
			return res, nil
		}
		if !isRetryableTransportError(err) {
			return nil, err
		}
		m.drop(session)
		lastErr = err
		if !readOnly {
			// Never replay a write after the request was transmitted on an interrupted connection.
			return nil, fmt.Errorf("write_result_uncertain: connection interrupted while executing %s; do NOT replay blindly — call get_workspace and observe to verify actual screen state and ownership", name)
		}
		if ctx.Err() != nil {
			return nil, err
		}
	}
	return nil, lastErr
}

func phoneTransport() (*mcp.StreamableClientTransport, error) {
	endpoint, err := url.Parse(strings.TrimSpace(os.Getenv("ABOLT_MCP_URL")))
	if err != nil || endpoint.Scheme != "https" || endpoint.Hostname() == "" || endpoint.Path != "/mcp" ||
		endpoint.User != nil || endpoint.RawQuery != "" || endpoint.Fragment != "" {
		return nil, errors.New("set ABOLT_MCP_URL to the HTTPS /mcp address from abolt mcp-status")
	}
	token := strings.TrimSpace(os.Getenv("ABOLT_MCP_TOKEN"))
	if _, err := hex.DecodeString(token); err != nil || len(token) != 64 {
		return nil, errors.New("set ABOLT_MCP_TOKEN to the phone's 64-character MCP token")
	}
	var roots *x509.CertPool
	if path := os.Getenv("ABOLT_MCP_CERT"); path != "" {
		pem, err := os.ReadFile(path)
		if err != nil {
			return nil, errors.New("set ABOLT_MCP_CERT to the path of the exported public PEM certificate")
		}
		roots = x509.NewCertPool()
		if !roots.AppendCertsFromPEM(pem) {
			return nil, errors.New("invalid phone certificate")
		}
	} else if net.ParseIP(endpoint.Hostname()) != nil {
		return nil, errors.New("set ABOLT_MCP_CERT to the path of the exported public PEM certificate")
	}
	client := &http.Client{
		Timeout:       75 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Transport: authenticated{&http.Transport{TLSClientConfig: &tls.Config{
			MinVersion: tls.VersionTLS12, RootCAs: roots,
		}}, token},
	}
	return &mcp.StreamableClientTransport{
		Endpoint: endpoint.String(), HTTPClient: client, DisableStandaloneSSE: true, MaxRetries: -1,
	}, nil
}

func run(doctor bool) error {
	transport, err := phoneTransport()
	if err != nil {
		return err
	}
	ctx := context.Background()
	id := &mcp.Implementation{Name: "abolt-desktop", Version: clientVersion}
	logger := slog.New(slog.DiscardHandler)
	client := mcp.NewClient(id, &mcp.ClientOptions{Logger: logger})

	var initialTools []*mcp.Tool
	mgr := newRemoteManager(func(dialCtx context.Context) (remoteInvoker, *mcp.InitializeResult, error) {
		remote, err := client.Connect(dialCtx, transport, nil)
		if err != nil {
			return nil, nil, fmt.Errorf("connect to abolt: %w", err)
		}
		if len(initialTools) == 0 && !doctor {
			var list []*mcp.Tool
			for tool, iterErr := range remote.Tools(dialCtx, nil) {
				if iterErr != nil {
					_ = remote.Close()
					return nil, nil, iterErr
				}
				list = append(list, tool)
			}
			initialTools = list
		}
		return remote, remote.InitializeResult(), nil
	}, defaultBackoff)
	defer mgr.close()

	_, initRes, err := mgr.ensureSession(ctx)
	if err != nil {
		return err
	}
	if doctor {
		// No snapshot, app launch or input. Keep stdout machine-readable.
		result := make(map[string]json.RawMessage)
		for _, ws := range []string{"human", "ai"} {
			res, err := mgr.callTool(ctx, "get_diagnostics", map[string]string{"workspace": ws})
			if err != nil {
				return err
			}
			if res.IsError || len(res.Content) != 1 {
				return fmt.Errorf("diagnostics unavailable for %s", ws)
			}
			content, ok := res.Content[0].(*mcp.TextContent)
			if !ok || !json.Valid([]byte(content.Text)) {
				return errors.New("invalid phone diagnostics")
			}
			result[ws] = json.RawMessage(content.Text)
		}
		return json.NewEncoder(os.Stdout).Encode(result)
	}
	instructions := ""
	if initRes != nil {
		instructions = initRes.Instructions
	}
	local := mcp.NewServer(id, &mcp.ServerOptions{Logger: logger, Instructions: instructions})
	for _, tool := range initialTools {
		toolName := tool.Name
		local.AddTool(tool, func(call context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			args := req.Params.Arguments
			if len(args) == 0 {
				args = json.RawMessage("{}")
			}
			return mgr.callTool(call, toolName, args)
		})
	}
	return local.Run(ctx, &mcp.StdioTransport{})
}

func main() {
	doctor := flag.Bool("doctor", false, "print read-only diagnostics for both screens as JSON, then exit")
	flag.Parse()
	if err := run(*doctor); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
