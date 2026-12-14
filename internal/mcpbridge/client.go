package mcpbridge

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
)

var clientTracer = otel.Tracer("sympozium.ai/mcp-client")

// MaxResponseSize is the default maximum response body size (1MB).
const MaxResponseSize = 1 << 20

// maxToolsListPages bounds cursor-based tools/list pagination against runaway servers.
const maxToolsListPages = 100

var utf8BOM = []byte{0xEF, 0xBB, 0xBF}

// Client communicates with a single MCP server via JSON-RPC 2.0 Streamable HTTP.
type Client struct {
	serverConfig ServerConfig
	httpClient   *http.Client
	mu           sync.Mutex // protects sessionID
	sessionID    string
	nextID       atomic.Int64
}

// NewClient creates an MCP client for the given server configuration.
func NewClient(cfg ServerConfig) *Client {
	return &Client{
		serverConfig: cfg,
		httpClient: &http.Client{
			Timeout: time.Duration(cfg.Timeout) * time.Second,
		},
	}
}

// DiscoverTools initializes the MCP session and lists available tools.
// If initialize fails, it falls back to listing tools directly (some servers
// like Dynatrace MCP do not implement the initialize handshake over stdio).
func (c *Client) DiscoverTools(ctx context.Context) ([]MCPTool, error) {
	if err := c.initialize(ctx); err != nil {
		log.Printf("WARNING: initialize failed for %q, trying tools/list directly: %v", c.serverConfig.Name, err)
	}
	return c.listTools(ctx)
}

// CallTool invokes a tool on the MCP server and returns the result.
func (c *Client) CallTool(ctx context.Context, name string, arguments json.RawMessage, meta map[string]any) (*MCPToolCallResult, error) {
	return c.callTool(ctx, name, arguments, meta)
}

// initialize sends the MCP initialize request to establish a session.
func (c *Client) initialize(ctx context.Context) error {
	params := MCPInitializeParams{
		ProtocolVersion: "2024-11-05",
		Capabilities:    MCPCapabilities{},
		ClientInfo: MCPImplementation{
			Name:    "sympozium-mcp-bridge",
			Version: "1.0.0",
		},
	}

	var result MCPInitializeResult
	if err := c.call(ctx, "initialize", params, &result); err != nil {
		return err
	}

	// Send initialized notification (no response expected) to complete the MCP handshake.
	// MCP-spec-compliant servers (e.g. Python mcp SDK) will not process tools/list
	// until they receive this notification.
	if err := c.notify(ctx, "notifications/initialized"); err != nil {
		log.Printf("WARNING: notifications/initialized failed for %q: %v", c.serverConfig.Name, err)
	}

	return nil
}

// listTools sends tools/list requests, following nextCursor pagination until exhausted.
func (c *Client) listTools(ctx context.Context) ([]MCPTool, error) {
	var all []MCPTool
	var cursor string
	seenCursors := make(map[string]struct{})

	for range maxToolsListPages {
		var params any
		if cursor != "" {
			params = map[string]string{"cursor": cursor}
		}
		var result MCPToolsListResult
		if err := c.call(ctx, "tools/list", params, &result); err != nil {
			return nil, err
		}
		all = append(all, result.Tools...)
		if result.NextCursor == "" {
			return all, nil
		}
		if _, dup := seenCursors[result.NextCursor]; dup {
			return nil, fmt.Errorf("tools/list pagination loop detected (duplicate cursor %q)", result.NextCursor)
		}
		seenCursors[result.NextCursor] = struct{}{}
		cursor = result.NextCursor
	}
	return nil, fmt.Errorf("tools/list pagination exceeded %d pages", maxToolsListPages)
}

// callTool sends a tools/call request.
func (c *Client) callTool(ctx context.Context, name string, arguments json.RawMessage, meta map[string]any) (*MCPToolCallResult, error) {
	params := MCPToolCallParams{
		Name:      name,
		Arguments: arguments,
		Meta:      meta,
	}

	var result MCPToolCallResult
	if err := c.call(ctx, "tools/call", params, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

// call sends a JSON-RPC 2.0 request and unmarshals the result.
func (c *Client) call(ctx context.Context, method string, params any, result any) error {
	ctx, span := clientTracer.Start(ctx, "mcp.jsonrpc",
		trace.WithAttributes(
			attribute.String("mcp.method", method),
			attribute.String("mcp.server", c.serverConfig.Name),
		),
	)
	defer span.End()

	id := c.nextID.Add(1)
	req := JSONRPCRequest{
		JSONRPC: "2.0",
		ID:      id,
		Method:  method,
		Params:  params,
	}

	body, err := json.Marshal(req)
	if err != nil {
		return fmt.Errorf("marshalling request: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.serverConfig.URL, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("creating HTTP request: %w", err)
	}

	c.applyRequestHeaders(ctx, httpReq)

	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, "http request failed")
		return fmt.Errorf("HTTP request to %s: %w", c.serverConfig.URL, err)
	}
	defer resp.Body.Close()

	c.captureSessionID(resp)

	// Read response with size limit
	limited := io.LimitReader(resp.Body, MaxResponseSize+1)
	respBody, err := io.ReadAll(limited)
	if err != nil {
		return fmt.Errorf("reading response: %w", err)
	}
	if len(respBody) > MaxResponseSize {
		return fmt.Errorf("response exceeds maximum size (%d bytes)", MaxResponseSize)
	}

	span.SetAttributes(attribute.Int("http.status_code", resp.StatusCode))

	if resp.StatusCode != http.StatusOK {
		// Truncate error body to avoid leaking large/sensitive responses into logs
		errBody := string(respBody)
		if len(errBody) > 512 {
			errBody = errBody[:512] + "...(truncated)"
		}
		err := fmt.Errorf("HTTP %d from %s: %s", resp.StatusCode, c.serverConfig.URL, errBody)
		span.RecordError(err)
		span.SetStatus(codes.Error, fmt.Sprintf("HTTP %d", resp.StatusCode))
		return err
	}

	// Handle SSE responses (Content-Type: text/event-stream) as well as plain JSON
	// responses that may carry a leading UTF-8 BOM or whitespace.
	trimmedBody := bytes.TrimSpace(bytes.TrimPrefix(respBody, utf8BOM))
	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	var rpcResp JSONRPCResponse
	if strings.Contains(ct, "text/event-stream") || (len(trimmedBody) > 0 && trimmedBody[0] != '{' && trimmedBody[0] != '[') {
		events := parseSSEEvents(respBody)
		matched, err := selectSSEJSONRPCResponse(events, id)
		if err != nil {
			preview := string(trimmedBody)
			if len(preview) > 200 {
				preview = preview[:200]
			}
			return fmt.Errorf("%w: %s", err, preview)
		}
		rpcResp = *matched
	} else {
		if err := json.Unmarshal(trimmedBody, &rpcResp); err != nil {
			return fmt.Errorf("parsing JSON-RPC response: %w", err)
		}
	}

	if rpcResp.Error != nil {
		err := fmt.Errorf("JSON-RPC error %d: %s", rpcResp.Error.Code, rpcResp.Error.Message)
		span.RecordError(err)
		span.SetStatus(codes.Error, "jsonrpc error")
		return err
	}

	if result != nil && rpcResp.Result != nil {
		if err := json.Unmarshal(rpcResp.Result, result); err != nil {
			return fmt.Errorf("parsing result: %w", err)
		}
	}

	return nil
}

// notify sends a JSON-RPC 2.0 notification (no id, no response expected).
func (c *Client) notify(ctx context.Context, method string) error {
	type notification struct {
		JSONRPC string `json:"jsonrpc"`
		Method  string `json:"method"`
	}

	body, err := json.Marshal(notification{JSONRPC: "2.0", Method: method})
	if err != nil {
		return err
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.serverConfig.URL, bytes.NewReader(body))
	if err != nil {
		return err
	}

	c.applyRequestHeaders(ctx, httpReq)

	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	c.captureSessionID(resp)

	// Drain bounded body to enable connection reuse and capture any error preview.
	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, MaxResponseSize))
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		errBody := string(respBody)
		if len(errBody) > 512 {
			errBody = errBody[:512] + "...(truncated)"
		}
		return fmt.Errorf("HTTP %d from %s: %s", resp.StatusCode, c.serverConfig.URL, errBody)
	}
	return nil
}

func (c *Client) applyRequestHeaders(ctx context.Context, req *http.Request) {
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")

	c.mu.Lock()
	sid := c.sessionID
	c.mu.Unlock()
	if sid != "" {
		req.Header.Set("Mcp-Session-Id", sid)
	}

	c.applyAuth(req)

	for k, v := range c.serverConfig.Headers {
		req.Header.Set(k, v)
	}

	otel.GetTextMapPropagator().Inject(ctx, propagation.HeaderCarrier(req.Header))
}

func (c *Client) captureSessionID(resp *http.Response) {
	if newSID := resp.Header.Get("Mcp-Session-Id"); newSID != "" {
		c.mu.Lock()
		c.sessionID = newSID
		c.mu.Unlock()
	}
}

// parseSSEEvents splits an SSE stream into event data payloads per the W3C SSE spec:
// CRLF/LF/CR line breaks, optional single space after "data:", multi-line data
// joined with "\n", comments ignored, and events flushed on blank lines or EOF.
func parseSSEEvents(body []byte) []string {
	text := string(bytes.TrimPrefix(body, utf8BOM))
	text = strings.ReplaceAll(text, "\r\n", "\n")
	text = strings.ReplaceAll(text, "\r", "\n")

	var events []string
	var dataLines []string
	hasData := false

	flush := func() {
		if hasData {
			events = append(events, strings.Join(dataLines, "\n"))
			dataLines = nil
			hasData = false
		}
	}

	for _, line := range strings.Split(text, "\n") {
		if line == "" {
			flush()
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		field, val, hasColon := strings.Cut(line, ":")
		if !hasColon {
			field, val = line, ""
		} else {
			val = strings.TrimPrefix(val, " ")
		}
		if field == "data" {
			dataLines = append(dataLines, val)
			hasData = true
		}
	}
	flush()
	return events
}

// selectSSEJSONRPCResponse selects the JSON-RPC response matching reqID from
// parsed SSE event payloads, skipping server notifications and server-initiated
// requests. Falls back to an id-less JSON-RPC response (e.g. an error with null id)
// only if no exact reqID match is present.
func selectSSEJSONRPCResponse(events []string, reqID int64) (*JSONRPCResponse, error) {
	type rpcEnvelope struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      *int64          `json:"id"`
		Method  string          `json:"method,omitempty"`
		Result  json.RawMessage `json:"result,omitempty"`
		Error   *JSONRPCError   `json:"error,omitempty"`
	}

	var fallback *JSONRPCResponse
	var parseErr error

	for _, raw := range events {
		payload := bytes.TrimSpace([]byte(raw))
		if len(payload) == 0 || payload[0] != '{' {
			continue
		}
		var env rpcEnvelope
		if err := json.Unmarshal(payload, &env); err != nil {
			if parseErr == nil {
				parseErr = err
			}
			continue
		}
		// Notifications and server-initiated requests carry a method and are not responses.
		if env.Method != "" {
			continue
		}
		resp := &JSONRPCResponse{
			JSONRPC: env.JSONRPC,
			ID:      env.ID,
			Result:  env.Result,
			Error:   env.Error,
		}
		if env.ID != nil {
			if *env.ID == reqID {
				return resp, nil
			}
			continue
		}
		if fallback == nil && (len(env.Result) > 0 || env.Error != nil) {
			fallback = resp
		}
	}

	if fallback != nil {
		return fallback, nil
	}
	if parseErr != nil {
		return nil, fmt.Errorf("parsing JSON-RPC SSE response: %w", parseErr)
	}
	return nil, fmt.Errorf("SSE response contained no matching JSON-RPC response")
}

// applyAuth adds authentication headers to the request.
func (c *Client) applyAuth(req *http.Request) {
	if c.serverConfig.Auth == nil {
		return
	}

	token := os.Getenv(c.serverConfig.Auth.SecretKey)
	if token == "" {
		log.Printf("WARNING: auth env var %q is empty for server %q", c.serverConfig.Auth.SecretKey, c.serverConfig.Name)
		return
	}

	switch c.serverConfig.Auth.Type {
	case "bearer":
		req.Header.Set("Authorization", "Bearer "+token)
	case "header":
		req.Header.Set(c.serverConfig.Auth.HeaderName, token)
	}
}
