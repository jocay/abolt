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
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type authenticated struct {
	http.RoundTripper
	token string
}

func (a authenticated) RoundTrip(r *http.Request) (*http.Response, error) {
	req := r.Clone(r.Context())
	req.Header.Set("Authorization", "Bearer "+a.token)
	return a.RoundTripper.RoundTrip(req)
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
	pem, err := os.ReadFile(os.Getenv("ABOLT_MCP_CERT"))
	if err != nil {
		return nil, errors.New("set ABOLT_MCP_CERT to the path of the exported public PEM certificate")
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(pem) {
		return nil, errors.New("invalid phone certificate")
	}
	client := &http.Client{
		Timeout:       25 * time.Second,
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
	id := &mcp.Implementation{Name: "abolt-desktop", Version: "0.3.3-p2.3"}
	logger := slog.New(slog.DiscardHandler)
	client := mcp.NewClient(id, &mcp.ClientOptions{Logger: logger})
	remote, err := client.Connect(ctx, transport, nil)
	if err != nil {
		return fmt.Errorf("connect to abolt: %w", err)
	}
	defer remote.Close()
	if doctor {
		// No snapshot, app launch or input. Keep stdout machine-readable.
		result := make(map[string]json.RawMessage)
		for _, ws := range []string{"human", "ai"} {
			res, err := remote.CallTool(ctx, &mcp.CallToolParams{
				Name: "get_diagnostics", Arguments: map[string]string{"workspace": ws},
			})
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
	local := mcp.NewServer(id, &mcp.ServerOptions{Logger: logger, Instructions: remote.InitializeResult().Instructions})
	for tool, err := range remote.Tools(ctx, nil) {
		if err != nil {
			return err
		}
		local.AddTool(tool, func(call context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			args := req.Params.Arguments
			if len(args) == 0 {
				args = json.RawMessage("{}")
			}
			return remote.CallTool(call, &mcp.CallToolParams{Name: tool.Name, Arguments: args})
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
