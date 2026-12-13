package mcpbridge

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

// mockMCPServer creates a test HTTP server that implements the MCP protocol.
func mockMCPServer(t *testing.T, tools []MCPTool, callHandler func(params MCPToolCallParams) (*MCPToolCallResult, *JSONRPCError)) *httptest.Server {
	t.Helper()

	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}

		var req JSONRPCRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}

		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Mcp-Session-Id", "test-session-123")

		var result any
		var rpcErr *JSONRPCError

		switch req.Method {
		case "initialize":
			result = MCPInitializeResult{
				ProtocolVersion: "2025-03-26",
				ServerInfo:      MCPImplementation{Name: "test-server", Version: "1.0"},
			}

		case "notifications/initialized":
			// Notification — no response needed, but we return 200
			w.WriteHeader(http.StatusOK)
			return

		case "tools/list":
			result = MCPToolsListResult{Tools: tools}

		case "tools/call":
			if callHandler != nil {
				paramsBytes, _ := json.Marshal(req.Params)
				var params MCPToolCallParams
				json.Unmarshal(paramsBytes, &params)
				result, rpcErr = callHandler(params)
			} else {
				result = MCPToolCallResult{
					Content: []MCPContent{{Type: "text", Text: "default response"}},
				}
			}

		default:
			rpcErr = &JSONRPCError{Code: -32601, Message: "method not found"}
		}

		resp := JSONRPCResponse{
			JSONRPC: "2.0",
			ID:      &req.ID,
		}

		if rpcErr != nil {
			resp.Error = rpcErr
		} else {
			resultBytes, _ := json.Marshal(result)
			resp.Result = resultBytes
		}

		json.NewEncoder(w).Encode(resp)
	}))
}

func TestClientDiscoverTools(t *testing.T) {
	tools := []MCPTool{
		{
			Name:        "diagnose_gateway",
			Description: "Diagnose a Gateway API resource",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"namespace": map[string]any{"type": "string"},
				},
			},
		},
		{
			Name:        "list_routes",
			Description: "List HTTP routes",
			InputSchema: map[string]any{"type": "object"},
		},
	}

	srv := mockMCPServer(t, tools, nil)
	defer srv.Close()

	client := NewClient(ServerConfig{
		Name:        "test",
		URL:         srv.URL,
		ToolsPrefix: "test",
		Timeout:     10,
		Transport:   "streamable-http",
	})

	discovered, err := client.DiscoverTools(context.Background())
	if err != nil {
		t.Fatalf("DiscoverTools failed: %v", err)
	}

	if len(discovered) != 2 {
		t.Fatalf("expected 2 tools, got %d", len(discovered))
	}

	if discovered[0].Name != "diagnose_gateway" {
		t.Errorf("tool[0].Name = %q, want %q", discovered[0].Name, "diagnose_gateway")
	}
	if discovered[1].Description != "List HTTP routes" {
		t.Errorf("tool[1].Description = %q, want %q", discovered[1].Description, "List HTTP routes")
	}

	// Verify session ID was captured
	if client.sessionID != "test-session-123" {
		t.Errorf("sessionID = %q, want %q", client.sessionID, "test-session-123")
	}
}

func TestClientSendsInitializedNotification(t *testing.T) {
	var receivedInitialized bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req JSONRPCRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}

		w.Header().Set("Content-Type", "application/json")

		switch req.Method {
		case "initialize":
			resp := JSONRPCResponse{
				JSONRPC: "2.0",
				ID:      &req.ID,
			}
			result, _ := json.Marshal(MCPInitializeResult{
				ProtocolVersion: "2025-03-26",
				ServerInfo:      MCPImplementation{Name: "test", Version: "1.0"},
			})
			resp.Result = result
			json.NewEncoder(w).Encode(resp)

		case "notifications/initialized":
			receivedInitialized = true
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer srv.Close()

	client := NewClient(ServerConfig{Name: "test", URL: srv.URL, Timeout: 10})
	if err := client.initialize(context.Background()); err != nil {
		t.Fatalf("initialize failed: %v", err)
	}

	if !receivedInitialized {
		t.Fatal("server did not receive notifications/initialized")
	}
}

func TestClientCallTool(t *testing.T) {
	callHandler := func(params MCPToolCallParams) (*MCPToolCallResult, *JSONRPCError) {
		if params.Name != "my_tool" {
			return nil, &JSONRPCError{Code: -1, Message: "unknown tool"}
		}
		return &MCPToolCallResult{
			Content: []MCPContent{
				{Type: "text", Text: "tool result: success"},
			},
		}, nil
	}

	srv := mockMCPServer(t, nil, callHandler)
	defer srv.Close()

	client := NewClient(ServerConfig{
		Name:    "test",
		URL:     srv.URL,
		Timeout: 10,
	})

	// Initialize first
	if err := client.initialize(context.Background()); err != nil {
		t.Fatalf("initialize failed: %v", err)
	}

	args := json.RawMessage(`{"key":"value"}`)
	result, err := client.CallTool(context.Background(), "my_tool", args, nil)
	if err != nil {
		t.Fatalf("CallTool failed: %v", err)
	}

	if result.IsError {
		t.Error("expected success, got isError=true")
	}
	if len(result.Content) != 1 || result.Content[0].Text != "tool result: success" {
		t.Errorf("unexpected result content: %+v", result.Content)
	}
}

func TestClientCallToolWithMeta(t *testing.T) {
	var receivedMeta map[string]any

	callHandler := func(params MCPToolCallParams) (*MCPToolCallResult, *JSONRPCError) {
		receivedMeta = params.Meta
		return &MCPToolCallResult{
			Content: []MCPContent{{Type: "text", Text: "ok"}},
		}, nil
	}

	srv := mockMCPServer(t, nil, callHandler)
	defer srv.Close()

	client := NewClient(ServerConfig{Name: "test", URL: srv.URL, Timeout: 10})
	_ = client.initialize(context.Background())

	meta := map[string]any{"traceparent": "00-abc123-def456-01"}
	_, err := client.CallTool(context.Background(), "tool", nil, meta)
	if err != nil {
		t.Fatalf("CallTool failed: %v", err)
	}

	if receivedMeta == nil {
		t.Fatal("meta not received by server")
	}
	if receivedMeta["traceparent"] != "00-abc123-def456-01" {
		t.Errorf("traceparent = %v, want %q", receivedMeta["traceparent"], "00-abc123-def456-01")
	}
}

func TestClientCallToolError(t *testing.T) {
	callHandler := func(params MCPToolCallParams) (*MCPToolCallResult, *JSONRPCError) {
		return &MCPToolCallResult{
			Content: []MCPContent{{Type: "text", Text: "something went wrong"}},
			IsError: true,
		}, nil
	}

	srv := mockMCPServer(t, nil, callHandler)
	defer srv.Close()

	client := NewClient(ServerConfig{Name: "test", URL: srv.URL, Timeout: 10})
	_ = client.initialize(context.Background())

	result, err := client.CallTool(context.Background(), "tool", nil, nil)
	if err != nil {
		t.Fatalf("CallTool failed: %v", err)
	}

	if !result.IsError {
		t.Error("expected isError=true")
	}
}

func TestClientJSONRPCError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		resp := JSONRPCResponse{
			JSONRPC: "2.0",
			ID:      intPtr(1),
			Error:   &JSONRPCError{Code: -32600, Message: "invalid request"},
		}
		json.NewEncoder(w).Encode(resp)
	}))
	defer srv.Close()

	client := NewClient(ServerConfig{Name: "test", URL: srv.URL, Timeout: 10})
	err := client.initialize(context.Background())
	if err == nil {
		t.Fatal("expected error from JSON-RPC error response")
	}
	if !contains(err.Error(), "invalid request") {
		t.Errorf("error %q does not contain 'invalid request'", err.Error())
	}
}

func TestClientHTTPError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "internal error", http.StatusInternalServerError)
	}))
	defer srv.Close()

	client := NewClient(ServerConfig{Name: "test", URL: srv.URL, Timeout: 10})
	err := client.initialize(context.Background())
	if err == nil {
		t.Fatal("expected error from HTTP 500")
	}
	if !contains(err.Error(), "HTTP 500") {
		t.Errorf("error %q does not contain 'HTTP 500'", err.Error())
	}
}

func TestClientAuth(t *testing.T) {
	var receivedAuth string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		resp := JSONRPCResponse{
			JSONRPC: "2.0",
			ID:      intPtr(1),
			Result:  json.RawMessage(`{"protocolVersion":"2025-03-26","serverInfo":{"name":"test","version":"1.0"}}`),
		}
		json.NewEncoder(w).Encode(resp)
	}))
	defer srv.Close()

	t.Setenv("TEST_MCP_TOKEN", "my-secret-token")

	client := NewClient(ServerConfig{
		Name:    "test",
		URL:     srv.URL,
		Timeout: 10,
		Auth:    &AuthConfig{Type: "bearer", SecretKey: "TEST_MCP_TOKEN"},
	})

	_ = client.initialize(context.Background())

	if receivedAuth != "Bearer my-secret-token" {
		t.Errorf("Authorization = %q, want %q", receivedAuth, "Bearer my-secret-token")
	}
}

func TestClientResponseSizeLimit(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		// Write more than MaxResponseSize
		big := make([]byte, MaxResponseSize+100)
		for i := range big {
			big[i] = 'x'
		}
		w.Write(big)
	}))
	defer srv.Close()

	client := NewClient(ServerConfig{Name: "test", URL: srv.URL, Timeout: 10})
	err := client.initialize(context.Background())
	if err == nil {
		t.Fatal("expected error for oversized response")
	}
	if !contains(err.Error(), "maximum size") {
		t.Errorf("error %q does not mention maximum size", err.Error())
	}
}

func intPtr(i int64) *int64 { return &i }

func TestClientSSESkipsNotificationsAndMatchesRequestID(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req JSONRPCRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		fmt.Fprintf(w, ": keepalive\n\n")
		fmt.Fprintf(w, "event: message\ndata: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/progress\",\"params\":{\"progress\":50}}\n\n")
		fmt.Fprintf(w, "event: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":99,\"method\":\"ping\"}\n\n")
		fmt.Fprintf(w, "event: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":999,\"result\":{\"content\":[{\"type\":\"text\",\"text\":\"wrong\"}]}}\n\n")
		fmt.Fprintf(w, "event: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":%d,\"result\":{\"content\":[{\"type\":\"text\",\"text\":\"real answer\"}]}}\n\n", req.ID)
	}))
	defer srv.Close()

	client := NewClient(ServerConfig{Name: "test", URL: srv.URL, Timeout: 10})
	result, err := client.CallTool(context.Background(), "my_tool", nil, nil)
	if err != nil {
		t.Fatalf("CallTool failed: %v", err)
	}
	if len(result.Content) != 1 || result.Content[0].Text != "real answer" {
		t.Fatalf("unexpected result content: %+v", result.Content)
	}
}

func TestClientSSEMultilineAndNoSpaceDataAndCRLF(t *testing.T) {
	t.Run("multiline CRLF without trailing blank line", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req JSONRPCRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, "bad request", http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprintf(w, "data:{\"jsonrpc\":\"2.0\",\"method\":\"notifications/message\",\"params\":{}}\r\n\r\n")
			fmt.Fprintf(w, "event: message\r\ndata: {\r\ndata:   \"jsonrpc\": \"2.0\",\r\ndata:   \"id\": %d,\r\ndata:   \"result\": {\"content\":[{\"type\":\"text\",\"text\":\"multiline-ok\"}]}\r\ndata: }", req.ID)
		}))
		defer srv.Close()

		client := NewClient(ServerConfig{Name: "test", URL: srv.URL, Timeout: 10})
		result, err := client.CallTool(context.Background(), "my_tool", nil, nil)
		if err != nil {
			t.Fatalf("CallTool failed: %v", err)
		}
		if len(result.Content) != 1 || result.Content[0].Text != "multiline-ok" {
			t.Fatalf("unexpected result content: %+v", result.Content)
		}
	})

	t.Run("no space after data colon", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req JSONRPCRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, "bad request", http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprintf(w, "data:{\"jsonrpc\":\"2.0\",\"id\":%d,\"result\":{\"content\":[{\"type\":\"text\",\"text\":\"nospace-ok\"}]}}\n\n", req.ID)
		}))
		defer srv.Close()

		client := NewClient(ServerConfig{Name: "test", URL: srv.URL, Timeout: 10})
		result, err := client.CallTool(context.Background(), "my_tool", nil, nil)
		if err != nil {
			t.Fatalf("CallTool failed: %v", err)
		}
		if len(result.Content) != 1 || result.Content[0].Text != "nospace-ok" {
			t.Fatalf("unexpected result content: %+v", result.Content)
		}
	})
}

func TestClientSSEOnlyNotificationsReturnsError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "event: message\ndata: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/progress\",\"params\":{\"progress\":1}}\n\n")
	}))
	defer srv.Close()

	client := NewClient(ServerConfig{Name: "test", URL: srv.URL, Timeout: 10})
	if _, err := client.CallTool(context.Background(), "my_tool", nil, nil); err == nil {
		t.Fatal("expected error when SSE stream contains only notifications and no matching response")
	}
}

func TestClientJSONWithLeadingWhitespaceAndBOM(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req JSONRPCRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, "\xef\xbb\xbf\n  {\"jsonrpc\":\"2.0\",\"id\":%d,\"result\":{\"content\":[{\"type\":\"text\",\"text\":\"trimmed-ok\"}]}}\n", req.ID)
	}))
	defer srv.Close()

	client := NewClient(ServerConfig{Name: "test", URL: srv.URL, Timeout: 10})
	result, err := client.CallTool(context.Background(), "my_tool", nil, nil)
	if err != nil {
		t.Fatalf("CallTool failed on JSON with leading BOM/whitespace: %v", err)
	}
	if len(result.Content) != 1 || result.Content[0].Text != "trimmed-ok" {
		t.Fatalf("unexpected result content: %+v", result.Content)
	}
}

func TestClientDiscoverToolsPagination(t *testing.T) {
	var seenCursors []string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			JSONRPC string          `json:"jsonrpc"`
			ID      int64           `json:"id"`
			Method  string          `json:"method"`
			Params  json.RawMessage `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case "initialize":
			res, _ := json.Marshal(MCPInitializeResult{ProtocolVersion: "2025-03-26", ServerInfo: MCPImplementation{Name: "paged", Version: "1.0"}})
			_ = json.NewEncoder(w).Encode(JSONRPCResponse{JSONRPC: "2.0", ID: &req.ID, Result: res})
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			var p struct {
				Cursor string `json:"cursor"`
			}
			if len(req.Params) > 0 {
				_ = json.Unmarshal(req.Params, &p)
			}
			seenCursors = append(seenCursors, p.Cursor)
			var page MCPToolsListResult
			switch p.Cursor {
			case "":
				page = MCPToolsListResult{
					Tools:      []MCPTool{{Name: "tool_a", InputSchema: map[string]any{"type": "object"}}},
					NextCursor: "page-2",
				}
			case "page-2":
				page = MCPToolsListResult{
					Tools:      []MCPTool{{Name: "tool_b", InputSchema: map[string]any{"type": "object"}}},
					NextCursor: "page-3",
				}
			case "page-3":
				page = MCPToolsListResult{
					Tools: []MCPTool{{Name: "tool_c", InputSchema: map[string]any{"type": "object"}}},
				}
			default:
				http.Error(w, "unexpected cursor", http.StatusBadRequest)
				return
			}
			res, _ := json.Marshal(page)
			_ = json.NewEncoder(w).Encode(JSONRPCResponse{JSONRPC: "2.0", ID: &req.ID, Result: res})
		}
	}))
	defer srv.Close()

	client := NewClient(ServerConfig{Name: "paged", URL: srv.URL, Timeout: 10})
	tools, err := client.DiscoverTools(context.Background())
	if err != nil {
		t.Fatalf("DiscoverTools failed: %v", err)
	}
	if len(tools) != 3 || tools[0].Name != "tool_a" || tools[1].Name != "tool_b" || tools[2].Name != "tool_c" {
		t.Fatalf("got tools %+v, want [tool_a tool_b tool_c]", tools)
	}
	if len(seenCursors) != 3 || seenCursors[0] != "" || seenCursors[1] != "page-2" || seenCursors[2] != "page-3" {
		t.Fatalf("seenCursors = %#v, want [\"\" \"page-2\" \"page-3\"]", seenCursors)
	}
}

func TestClientDiscoverToolsPaginationLoopDetection(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req JSONRPCRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case "initialize":
			res, _ := json.Marshal(MCPInitializeResult{ProtocolVersion: "2025-03-26"})
			_ = json.NewEncoder(w).Encode(JSONRPCResponse{JSONRPC: "2.0", ID: &req.ID, Result: res})
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			res, _ := json.Marshal(MCPToolsListResult{
				Tools:      []MCPTool{{Name: "tool_a"}},
				NextCursor: "stuck",
			})
			_ = json.NewEncoder(w).Encode(JSONRPCResponse{JSONRPC: "2.0", ID: &req.ID, Result: res})
		}
	}))
	defer srv.Close()

	client := NewClient(ServerConfig{Name: "loop", URL: srv.URL, Timeout: 10})
	_, err := client.DiscoverTools(context.Background())
	if err == nil || !contains(err.Error(), "pagination loop") {
		t.Fatalf("expected pagination loop error, got %v", err)
	}
}

func TestClientNotifyAppliesCustomHeadersAndChecksStatus(t *testing.T) {
	var notifyHeader, notifyAuth, notifySession string
	notifyStatus := http.StatusAccepted

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req JSONRPCRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.Method == "notifications/initialized" {
			notifyHeader = r.Header.Get("X-Tenant-ID")
			notifyAuth = r.Header.Get("Authorization")
			notifySession = r.Header.Get("Mcp-Session-Id")
			w.WriteHeader(notifyStatus)
			if notifyStatus >= 400 {
				fmt.Fprint(w, "forbidden")
			}
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Mcp-Session-Id", "sid-42")
		res, _ := json.Marshal(MCPInitializeResult{ProtocolVersion: "2025-03-26"})
		_ = json.NewEncoder(w).Encode(JSONRPCResponse{JSONRPC: "2.0", ID: &req.ID, Result: res})
	}))
	defer srv.Close()

	t.Setenv("TEST_NOTIFY_TOKEN", "tok-notify")
	client := NewClient(ServerConfig{
		Name:    "test",
		URL:     srv.URL,
		Timeout: 10,
		Auth:    &AuthConfig{Type: "bearer", SecretKey: "TEST_NOTIFY_TOKEN"},
		Headers: map[string]string{"X-Tenant-ID": "tenant-7"},
	})

	if err := client.initialize(context.Background()); err != nil {
		t.Fatalf("initialize failed: %v", err)
	}
	if notifyHeader != "tenant-7" {
		t.Errorf("notify X-Tenant-ID = %q, want %q", notifyHeader, "tenant-7")
	}
	if notifyAuth != "Bearer tok-notify" {
		t.Errorf("notify Authorization = %q, want %q", notifyAuth, "Bearer tok-notify")
	}
	if notifySession != "sid-42" {
		t.Errorf("notify Mcp-Session-Id = %q, want %q", notifySession, "sid-42")
	}

	notifyStatus = http.StatusNoContent
	if err := client.notify(context.Background(), "notifications/initialized"); err != nil {
		t.Fatalf("notify should accept 204 No Content, got %v", err)
	}

	notifyStatus = http.StatusForbidden
	if err := client.notify(context.Background(), "notifications/initialized"); err == nil || !contains(err.Error(), "HTTP 403") {
		t.Fatalf("notify should return HTTP 403 error, got %v", err)
	}
}
