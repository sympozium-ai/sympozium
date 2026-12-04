package main

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/openai/openai-go/v3/responses"
	"go.opentelemetry.io/otel/trace"
)

func TestResolveOpenAIAPIMode(t *testing.T) {
	cases := []struct {
		name       string
		envMode    string
		envBaseURL string
		provider   string
		baseURL    string
		model      string
		wantResp   bool
		wantClean  string
	}{
		{
			name:      "openai gpt-5.6-terra defaults to responses",
			provider:  "openai",
			baseURL:   "https://api.openai.com/v1",
			model:     "gpt-5.6-terra",
			wantResp:  true,
			wantClean: "https://api.openai.com/v1",
		},
		{
			name:      "openai gpt-5 empty baseURL defaults to responses",
			provider:  "openai",
			model:     "gpt-5",
			wantResp:  true,
			wantClean: "",
		},
		{
			name:      "openai gpt-5-mini via custom gateway stays chat unless opted in",
			provider:  "openai",
			baseURL:   "http://sympozium-harness-gateway.sympozium-system.svc:8080/runs/ns/run/v1",
			model:     "gpt-5-mini",
			wantResp:  false,
			wantClean: "http://sympozium-harness-gateway.sympozium-system.svc:8080/runs/ns/run/v1",
		},
		{
			name:      "openai gpt-5.6-terra via custom chat proxy stays chat by default",
			provider:  "openai",
			baseURL:   "https://gateway.internal/v1",
			model:     "gpt-5.6-terra",
			wantResp:  false,
			wantClean: "https://gateway.internal/v1",
		},
		{
			name:       "openai gpt-5.6-terra with custom OPENAI_BASE_URL stays chat by default",
			envBaseURL: "https://gateway.internal/v1",
			provider:   "openai",
			model:      "gpt-5.6-terra",
			wantResp:   false,
			wantClean:  "",
		},
		{
			name:       "openai gpt-5.6-terra with official OPENAI_BASE_URL defaults to responses",
			envBaseURL: "https://api.openai.com/v1",
			provider:   "openai",
			model:      "gpt-5.6-terra",
			wantResp:   true,
			wantClean:  "",
		},
		{
			name:      "openai gpt-5-mini via custom gateway with OPENAI_API_MODE=responses uses responses",
			envMode:   "responses",
			provider:  "openai",
			baseURL:   "https://gateway.internal/v1",
			model:     "gpt-5-mini",
			wantResp:  true,
			wantClean: "https://gateway.internal/v1",
		},
		{
			name:      "openai gpt-5-mini via custom gateway with /responses suffix uses responses",
			provider:  "openai",
			baseURL:   "https://gateway.internal/v1/responses",
			model:     "gpt-5-mini",
			wantResp:  true,
			wantClean: "https://gateway.internal/v1",
		},
		{
			name:      "openai prefixed gpt-5 model defaults to responses",
			provider:  "openai",
			model:     "openai/gpt-5.2",
			wantResp:  true,
			wantClean: "",
		},
		{
			name:      "openai responses-only o3-pro defaults to responses",
			provider:  "openai",
			model:     "o3-pro",
			wantResp:  true,
			wantClean: "",
		},
		{
			name:      "openai o1-pro and codex-mini-latest default to responses",
			provider:  "openai",
			model:     "codex-mini-latest",
			wantResp:  true,
			wantClean: "",
		},
		{
			name:      "openai gpt-4o stays on chat completions",
			provider:  "openai",
			baseURL:   "https://api.openai.com/v1",
			model:     "gpt-4o",
			wantResp:  false,
			wantClean: "https://api.openai.com/v1",
		},
		{
			name:      "openai gpt-50 does not false-match gpt-5",
			provider:  "openai",
			model:     "gpt-50",
			wantResp:  false,
			wantClean: "",
		},
		{
			name:      "custom provider pointing directly at api.openai.com with gpt-5 uses responses",
			provider:  "custom",
			baseURL:   "https://api.openai.com/v1",
			model:     "gpt-5.6-terra",
			wantResp:  true,
			wantClean: "https://api.openai.com/v1",
		},
		{
			name:      "custom provider with custom router stays chat unless opted in",
			provider:  "custom",
			baseURL:   "https://router.internal/v1",
			model:     "gpt-5.6-terra",
			wantResp:  false,
			wantClean: "https://router.internal/v1",
		},
		{
			name:      "explicit trailing /v1/responses URL selects responses and strips suffix",
			provider:  "custom",
			baseURL:   "https://gateway.internal/v1/responses",
			model:     "gpt-5.2",
			wantResp:  true,
			wantClean: "https://gateway.internal/v1",
		},
		{
			name:      "explicit trailing /responses/ URL strips suffix cleanly",
			provider:  "github-copilot",
			baseURL:   "https://copilot-proxy.local/responses/",
			model:     "gpt-4.1",
			wantResp:  true,
			wantClean: "https://copilot-proxy.local",
		},
		{
			name:      "non-segment responses suffix does not false-match",
			provider:  "custom",
			baseURL:   "https://gateway.internal/my-responses",
			model:     "gpt-4.1",
			wantResp:  false,
			wantClean: "https://gateway.internal/my-responses",
		},
		{
			name:      "env OPENAI_API_MODE=responses forces responses for custom provider",
			envMode:   "responses",
			provider:  "custom",
			baseURL:   "https://router.internal/v1",
			model:     "gpt-4.1",
			wantResp:  true,
			wantClean: "https://router.internal/v1",
		},
		{
			name:      "env OPENAI_API_MODE=responses also strips trailing /responses",
			envMode:   "responses",
			provider:  "custom",
			baseURL:   "https://router.internal/v1/responses",
			model:     "gpt-5.6-terra",
			wantResp:  true,
			wantClean: "https://router.internal/v1",
		},
		{
			name:      "env OPENAI_API_MODE=chat forces chat completions for gpt-5 on api.openai.com",
			envMode:   "chat",
			provider:  "openai",
			baseURL:   "https://api.openai.com/v1",
			model:     "gpt-5.6-terra",
			wantResp:  false,
			wantClean: "https://api.openai.com/v1",
		},
		{
			name:      "env OPENAI_API_MODE=chat_completions forces chat completions",
			envMode:   "chat_completions",
			provider:  "openai",
			model:     "gpt-5.2",
			wantResp:  false,
			wantClean: "",
		},
		{
			name:      "unknown OPENAI_API_MODE falls back to auto",
			envMode:   "bogus",
			provider:  "openai",
			model:     "gpt-5.6-terra",
			wantResp:  true,
			wantClean: "",
		},
		{
			name:      "ollama and openrouter stay on chat completions by default",
			provider:  "openrouter",
			model:     "openai/gpt-5",
			wantResp:  false,
			wantClean: "",
		},
		{
			name:      "azure-openai stays on chat completions by default",
			provider:  "azure-openai",
			baseURL:   "https://my-resource.openai.azure.com",
			model:     "gpt-5",
			wantResp:  false,
			wantClean: "https://my-resource.openai.azure.com",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("OPENAI_API_MODE", tc.envMode)
			t.Setenv("OPENAI_BASE_URL", tc.envBaseURL)
			gotResp, gotClean := resolveOpenAIAPIMode(tc.provider, tc.baseURL, tc.model)
			if gotResp != tc.wantResp || gotClean != tc.wantClean {
				t.Errorf("resolveOpenAIAPIMode(%q, %q, %q) = (%v, %q), want (%v, %q)",
					tc.provider, tc.baseURL, tc.model, gotResp, gotClean, tc.wantResp, tc.wantClean)
			}
		})
	}
}

func TestOpenAIResponsesApplySampling(t *testing.T) {
	nan := math.NaN()
	cases := []struct {
		name       string
		sampling   samplingConfig
		latched    bool
		wantEffort string
		wantMaxOut float64
		wantTemp   *float64
		absent     []string
	}{
		{
			name:     "defaults send nothing",
			sampling: samplingOf("", 0, nan),
			absent:   []string{"reasoning", "max_output_tokens", "max_tokens", "max_completion_tokens", "temperature"},
		},
		{
			name:       "sets nested reasoning effort, max_output_tokens, and temperature",
			sampling:   samplingOf("high", 4000, 0.2),
			wantEffort: "high",
			wantMaxOut: 4000,
			wantTemp:   ptrFloat(0.2),
			absent:     []string{"reasoning_effort", "max_tokens", "max_completion_tokens"},
		},
		{
			name:     "latched run stops sending reasoning",
			sampling: samplingOf("medium", 0, nan),
			latched:  true,
			absent:   []string{"reasoning", "reasoning_effort"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := &openaiResponsesProvider{
				sampling:             tc.sampling,
				reasoningUnsupported: tc.latched,
			}
			params := responses.ResponseNewParams{Model: "gpt-5.6-terra"}
			p.applySampling(&params)
			body := wireJSON(t, params)

			if tc.wantEffort != "" {
				r, ok := body["reasoning"].(map[string]any)
				if !ok || r["effort"] != tc.wantEffort {
					t.Errorf("reasoning = %v, want {effort: %q}", body["reasoning"], tc.wantEffort)
				}
			}
			if tc.wantMaxOut > 0 && body["max_output_tokens"] != tc.wantMaxOut {
				t.Errorf("max_output_tokens = %v, want %v", body["max_output_tokens"], tc.wantMaxOut)
			}
			if tc.wantTemp != nil && body["temperature"] != *tc.wantTemp {
				t.Errorf("temperature = %v, want %v", body["temperature"], *tc.wantTemp)
			}
			for _, k := range tc.absent {
				if v, ok := body[k]; ok {
					t.Errorf("%s = %v, want absent", k, v)
				}
			}
		})
	}
}

// Regression test for #608: OpenAI gpt-5.x reasoning models with function tools
// route through /v1/responses, send store=false and
// include=["reasoning.encrypted_content"], preserve reasoning (including
// encrypted_content) + function_call output items ahead of function_call_output
// across multiple tool turns, and honour THINKING_MODE and MAX_TOKENS.
func TestCallOpenAI_GPT5WithToolsUsesResponsesAPI(t *testing.T) {
	t.Setenv("OPENAI_API_MODE", "responses")
	t.Setenv("THINKING_MODE", "high")
	t.Setenv("MAX_TOKENS", "4096")

	dir, err := os.MkdirTemp("/tmp", "sympozium-responses-test-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	file1 := filepath.Join(dir, "note1.txt")
	file2 := filepath.Join(dir, "note2.txt")
	if err := os.WriteFile(file1, []byte("sympozium-one"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file2, []byte("sympozium-two"), 0o644); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var paths []string
	var bodies []map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		paths = append(paths, r.URL.Path)
		bodies = append(bodies, body)
		call := len(bodies)
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		switch call {
		case 1:
			args, _ := json.Marshal(map[string]string{"path": file1})
			json.NewEncoder(w).Encode(map[string]any{
				"id":     "resp_1",
				"object": "response",
				"status": "completed",
				"model":  "gpt-5.6-terra-2026-08",
				"output": []map[string]any{
					{
						"id":                "rs_1",
						"type":              "reasoning",
						"encrypted_content": "gAAAAAB_enc_turn_1",
						"summary":           []map[string]any{{"type": "summary_text", "text": "Read the first file."}},
					},
					{
						"id":        "fc_1",
						"type":      "function_call",
						"call_id":   "call_read_1",
						"name":      "read_file",
						"arguments": string(args),
						"status":    "completed",
					},
				},
				"usage": map[string]any{
					"input_tokens":         100,
					"input_tokens_details": map[string]int{"cached_tokens": 40},
					"output_tokens":        25,
					"total_tokens":         125,
				},
			})
		case 2:
			args, _ := json.Marshal(map[string]string{"path": file2})
			json.NewEncoder(w).Encode(map[string]any{
				"id":     "resp_2",
				"object": "response",
				"status": "completed",
				"model":  "gpt-5.6-terra-2026-08",
				"output": []map[string]any{
					{
						"id":                "rs_2",
						"type":              "reasoning",
						"encrypted_content": "gAAAAAB_enc_turn_2",
						"summary":           []map[string]any{{"type": "summary_text", "text": "Now read the second file."}},
					},
					{
						"id":        "fc_2",
						"type":      "function_call",
						"call_id":   "call_read_2",
						"name":      "read_file",
						"arguments": string(args),
						"status":    "completed",
					},
				},
				"usage": map[string]any{
					"input_tokens":         150,
					"input_tokens_details": map[string]int{"cached_tokens": 80},
					"output_tokens":        20,
					"total_tokens":         170,
				},
			})
		default:
			json.NewEncoder(w).Encode(openAIResponsesText("files say sympozium-one and sympozium-two", "gpt-5.6-terra-2026-08", 200, 12))
		}
	}))
	defer srv.Close()

	tools := []ToolDef{{
		Name:        "read_file",
		Description: "Read a file from disk",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"path": map[string]any{"type": "string"},
			},
			"required": []string{"path"},
		},
	}}

	text, inTok, outTok, toolCalls, err := callOpenAI(
		t.Context(), "openai", "sk-test", srv.URL+"/v1", "gpt-5.6-terra",
		"You are helpful.", "Read "+file1+" and "+file2, tools, nil,
	)
	if err != nil {
		t.Fatalf("callOpenAI failed: %v", err)
	}
	if text != "files say sympozium-one and sympozium-two" {
		t.Errorf("text = %q, want %q", text, "files say sympozium-one and sympozium-two")
	}
	if inTok != 450 || outTok != 57 || toolCalls != 2 {
		t.Errorf("stats = (in=%d, out=%d, tools=%d), want (450, 57, 2)", inTok, outTok, toolCalls)
	}
	if len(paths) != 3 {
		t.Fatalf("requests = %d (%v), want 3", len(paths), paths)
	}
	for i, path := range paths {
		if path != "/v1/responses" {
			t.Errorf("request %d path = %q, want /v1/responses", i+1, path)
		}
		if storeVal, ok := bodies[i]["store"].(bool); !ok || storeVal {
			t.Errorf("request %d store = %v (present=%v), want false", i+1, bodies[i]["store"], ok)
		}
		if _, hasPrev := bodies[i]["previous_response_id"]; hasPrev {
			t.Errorf("request %d unexpectedly set previous_response_id", i+1)
		}
		inc, _ := bodies[i]["include"].([]any)
		if len(inc) != 1 || inc[0] != "reasoning.encrypted_content" {
			t.Errorf("request %d include = %v, want [reasoning.encrypted_content]", i+1, bodies[i]["include"])
		}
	}

	first := bodies[0]
	if first["instructions"] != "You are helpful." {
		t.Errorf("instructions = %v, want system prompt", first["instructions"])
	}
	if first["max_output_tokens"] != 4096.0 {
		t.Errorf("max_output_tokens = %v, want 4096", first["max_output_tokens"])
	}
	if reasoning, _ := first["reasoning"].(map[string]any); reasoning["effort"] != "high" {
		t.Errorf("reasoning = %v, want {effort: high}", first["reasoning"])
	}
	wireTools, _ := first["tools"].([]any)
	if len(wireTools) != 1 {
		t.Fatalf("tools count = %d, want 1", len(wireTools))
	}
	tool0, _ := wireTools[0].(map[string]any)
	if tool0["type"] != "function" || tool0["name"] != "read_file" || tool0["strict"] != false {
		t.Errorf("tool[0] = %v, want function read_file with strict=false", tool0)
	}

	// Third request must carry the full stateless multi-turn history:
	// [user, reasoning_1(enc), fc_1, fco_1, reasoning_2(enc), fc_2, fco_2].
	thirdInput, _ := bodies[2]["input"].([]any)
	if len(thirdInput) != 7 {
		t.Fatalf("third turn input has %d items (%v), want 7", len(thirdInput), thirdInput)
	}
	item0, _ := thirdInput[0].(map[string]any)
	item1, _ := thirdInput[1].(map[string]any)
	item2, _ := thirdInput[2].(map[string]any)
	item3, _ := thirdInput[3].(map[string]any)
	item4, _ := thirdInput[4].(map[string]any)
	item5, _ := thirdInput[5].(map[string]any)
	item6, _ := thirdInput[6].(map[string]any)

	if item0["role"] != "user" {
		t.Errorf("input[0] = %v, want user message", item0)
	}
	if item1["type"] != "reasoning" || item1["id"] != "rs_1" || item1["encrypted_content"] != "gAAAAAB_enc_turn_1" {
		t.Errorf("input[1] = %v, want reasoning rs_1 with encrypted_content preserved", item1)
	}
	if item2["type"] != "function_call" || item2["call_id"] != "call_read_1" {
		t.Errorf("input[2] = %v, want function_call call_read_1", item2)
	}
	if item3["type"] != "function_call_output" || item3["call_id"] != "call_read_1" {
		t.Errorf("input[3] = %v, want function_call_output call_read_1", item3)
	}
	if outStr, _ := item3["output"].(string); !strings.Contains(outStr, "sympozium-one") {
		t.Errorf("input[3].output = %q, want file1 content", outStr)
	}
	if item4["type"] != "reasoning" || item4["id"] != "rs_2" || item4["encrypted_content"] != "gAAAAAB_enc_turn_2" {
		t.Errorf("input[4] = %v, want reasoning rs_2 with encrypted_content preserved", item4)
	}
	if item5["type"] != "function_call" || item5["call_id"] != "call_read_2" {
		t.Errorf("input[5] = %v, want function_call call_read_2", item5)
	}
	if item6["type"] != "function_call_output" || item6["call_id"] != "call_read_2" {
		t.Errorf("input[6] = %v, want function_call_output call_read_2", item6)
	}
	if outStr, _ := item6["output"].(string); !strings.Contains(outStr, "sympozium-two") {
		t.Errorf("input[6].output = %q, want file2 content", outStr)
	}
}

func TestCallOpenAI_OpenAIProviderCustomGatewayDefaultsToChatCompletions(t *testing.T) {
	t.Setenv("OPENAI_API_MODE", "")
	t.Setenv("OPENAI_BASE_URL", "")

	var gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{
			"id":      "chatcmpl_1",
			"object":  "chat.completion",
			"created": 1700000000,
			"model":   "gpt-5.6-terra",
			"choices": []map[string]any{{
				"index":         0,
				"finish_reason": "stop",
				"message":       map[string]any{"role": "assistant", "content": "gateway-ok"},
			}},
			"usage": map[string]int{"prompt_tokens": 10, "completion_tokens": 4, "total_tokens": 14},
		})
	}))
	defer srv.Close()

	text, _, _, _, err := callOpenAI(
		t.Context(), "openai", "sk-test", srv.URL+"/v1", "gpt-5.6-terra",
		"You are helpful.", "hello", nil, nil,
	)
	if err != nil {
		t.Fatalf("callOpenAI failed: %v", err)
	}
	if text != "gateway-ok" {
		t.Errorf("text = %q, want gateway-ok", text)
	}
	if gotPath != "/v1/chat/completions" {
		t.Errorf("request path = %q, want /v1/chat/completions for custom gateway without explicit opt-in", gotPath)
	}
}

func TestOpenAIResponses_BaseURLTrailingResponsesSuffix(t *testing.T) {
	for _, tc := range []struct {
		name     string
		suffix   string
		wantPath string
	}{
		{name: "/v1/responses", suffix: "/v1/responses", wantPath: "/v1/responses"},
		{name: "/responses", suffix: "/responses", wantPath: "/responses"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var gotPath string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotPath = r.URL.Path
				w.Header().Set("Content-Type", "application/json")
				json.NewEncoder(w).Encode(openAIResponsesText("ok", "gpt-5", 10, 5))
			}))
			defer srv.Close()

			text, _, _, _, err := callOpenAI(
				t.Context(), "custom", "key", srv.URL+tc.suffix, "gpt-5", "sys", "hi", nil, nil,
			)
			if err != nil {
				t.Fatalf("callOpenAI: %v", err)
			}
			if text != "ok" {
				t.Errorf("text = %q, want ok", text)
			}
			if gotPath != tc.wantPath {
				t.Errorf("request path = %q, want %q", gotPath, tc.wantPath)
			}
		})
	}
}

func TestOpenAIResponses_ReplaceToolResults(t *testing.T) {
	p, err := newOpenAIResponsesProvider("openai", "key", "http://127.0.0.1:1", "gpt-5.6-terra", "sys", "task", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	p.AddToolResults([]ToolResult{
		{CallID: "call-1", Content: "big output one"},
		{CallID: "call-2", Content: "big output two"},
	})

	p.ReplaceToolResults(nil) // no-op
	p.ReplaceToolResults(map[string]string{"call-1": "[elided]", "unknown": "ignored"})

	var seen int
	for _, item := range p.input {
		out := item.OfFunctionCallOutput
		if out == nil {
			continue
		}
		seen++
		got := out.Output.OfString.Or("")
		switch out.CallID {
		case "call-1":
			if got != "[elided]" {
				t.Errorf("call-1 output = %q, want [elided]", got)
			}
		case "call-2":
			if got != "big output two" {
				t.Errorf("call-2 should be untouched, got %q", got)
			}
		default:
			t.Errorf("unexpected call_id %q", out.CallID)
		}
	}
	if seen != 2 {
		t.Errorf("found %d function_call_output items, want 2", seen)
	}
}

func TestOpenAIResponses_ResetContextAndAddUserMessage(t *testing.T) {
	var mu sync.Mutex
	var inputs [][]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		rawIn, _ := body["input"].([]any)
		mu.Lock()
		inputs = append(inputs, rawIn)
		turn := len(inputs)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if turn == 1 {
			json.NewEncoder(w).Encode(openAIResponsesText("attempt 1", "gpt-5", 10, 5))
			return
		}
		json.NewEncoder(w).Encode(openAIResponsesText("attempt 2", "gpt-5", 20, 8))
	}))
	defer srv.Close()

	p, err := newOpenAIResponsesProvider("openai", "key", srv.URL, "gpt-5", "sys", "initial task", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.input) != 1 {
		t.Fatalf("seed input len = %d, want 1", len(p.input))
	}

	res1, err := p.Chat(t.Context())
	if err != nil || res1.Text != "attempt 1" {
		t.Fatalf("turn 1: text=%q err=%v", res1.Text, err)
	}
	// Simulate in-place gate retry injecting a new user turn after a terminal reply.
	p.AddUserMessage("please refine")
	res2, err := p.Chat(t.Context())
	if err != nil || res2.Text != "attempt 2" {
		t.Fatalf("turn 2: text=%q err=%v", res2.Text, err)
	}
	if len(inputs) != 2 || len(inputs[1]) != 3 {
		t.Fatalf("second turn input = %v, want [user, assistant, user]", inputs)
	}
	if m1, _ := inputs[1][1].(map[string]any); m1["role"] != "assistant" || m1["content"] != "attempt 1" {
		t.Errorf("input[1] = %v, want assistant 'attempt 1'", m1)
	}
	if m2, _ := inputs[1][2].(map[string]any); m2["role"] != "user" || m2["content"] != "please refine" {
		t.Errorf("input[2] = %v, want user 'please refine'", m2)
	}

	p.ResetContext()
	if len(p.input) != 1 {
		t.Fatalf("post-reset input len = %d, want 1", len(p.input))
	}
}

func TestOpenAIResponses_PromptStatelessStatefulAndSchema(t *testing.T) {
	var mu sync.Mutex
	var bodies []map[string]any
	failNext := false

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		bodies = append(bodies, body)
		shouldFail := failNext
		failNext = false
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		if shouldFail {
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(map[string]any{"error": map[string]string{
				"message": "bad prompt", "param": "input", "type": "invalid_request_error",
			}})
			return
		}
		if body["text"] != nil {
			json.NewEncoder(w).Encode(openAIResponsesText(`{"ok":true}`, "gpt-5", 15, 6))
			return
		}
		json.NewEncoder(w).Encode(openAIResponsesText("answer", "gpt-5", 10, 4))
	}))
	defer srv.Close()

	p, err := newOpenAIResponsesProvider("openai", "key", srv.URL, "gpt-5", "sys", "initial", nil, nil)
	if err != nil {
		t.Fatal(err)
	}

	if _, _, _, _, err := p.Prompt(t.Context(), "   ", false, nil); err == nil {
		t.Fatal("expected error for blank prompt")
	}

	// Stateless prompt with schema leaves p.input untouched.
	schema := json.RawMessage(`{"type":"json_schema","name":"check_result","schema":{"type":"object","properties":{"ok":{"type":"boolean"}},"required":["ok"],"additionalProperties":false}}`)
	text, parsed, inTok, outTok, err := p.Prompt(t.Context(), "return json", false, schema)
	if err != nil {
		t.Fatalf("stateless Prompt: %v", err)
	}
	if text != `{"ok":true}` || string(parsed) != `{"ok":true}` || inTok != 15 || outTok != 6 {
		t.Fatalf("stateless result = (%q, %q, %d, %d)", text, string(parsed), inTok, outTok)
	}
	if len(p.input) != 1 {
		t.Fatalf("stateless Prompt mutated input len to %d, want 1", len(p.input))
	}
	textCfg, _ := bodies[0]["text"].(map[string]any)
	formatCfg, _ := textCfg["format"].(map[string]any)
	if formatCfg["type"] != "json_schema" || formatCfg["name"] != "check_result" || formatCfg["strict"] != true {
		t.Errorf("text.format = %v, want json_schema check_result strict=true", formatCfg)
	}

	// Failed stateful prompt rolls back the appended user turn.
	mu.Lock()
	failNext = true
	mu.Unlock()
	if _, _, _, _, err := p.Prompt(t.Context(), "bad prompt", true, nil); err == nil {
		t.Fatal("expected error on 400")
	}
	if len(p.input) != 1 {
		t.Fatalf("failed stateful Prompt left orphan turn: len=%d, want 1", len(p.input))
	}

	// Successful stateful prompt appends user + assistant turns.
	text, _, _, _, err = p.Prompt(t.Context(), "follow up", true, nil)
	if err != nil || text != "answer" {
		t.Fatalf("stateful Prompt: text=%q err=%v", text, err)
	}
	if len(p.input) != 3 {
		t.Fatalf("stateful Prompt input len = %d, want 3 (initial + user + assistant)", len(p.input))
	}
	for i, body := range bodies {
		if storeVal, ok := body["store"].(bool); !ok || storeVal {
			t.Errorf("Prompt request %d store = %v (present=%v), want false", i+1, body["store"], ok)
		}
	}
}

func TestOpenAIResponses_OtherBadRequestIsNotRetried(t *testing.T) {
	t.Setenv("THINKING_MODE", "high")
	var mu sync.Mutex
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls++
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]any{"error": map[string]string{
			"message": "Invalid 'input': string too long.", "param": "input", "type": "invalid_request_error",
		}})
	}))
	defer srv.Close()

	p, err := newOpenAIResponsesProvider("openai", "key", srv.URL, "gpt-5.6-terra", "sys", "task", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.Chat(t.Context()); err == nil {
		t.Fatal("Chat succeeded on 400, want error")
	}
	if calls != 1 {
		t.Fatalf("requests = %d, want 1", calls)
	}
	if p.reasoningUnsupported {
		t.Fatal("unrelated 400 latched reasoningUnsupported")
	}
}

func TestOpenAIResponses_ReasoningRejectedDegradesOncePerRun(t *testing.T) {
	t.Setenv("THINKING_MODE", "high")
	var mu sync.Mutex
	var sentReasoning []bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		_, withReasoning := body["reasoning"]
		mu.Lock()
		sentReasoning = append(sentReasoning, withReasoning)
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		if withReasoning {
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(map[string]any{"error": map[string]string{
				"message": "Unsupported parameter: 'reasoning.effort' is not supported with this model.",
				"param":   "reasoning.effort",
				"type":    "invalid_request_error",
			}})
			return
		}
		json.NewEncoder(w).Encode(openAIResponsesText("ok", "gpt-4.1", 10, 5))
	}))
	defer srv.Close()

	p, err := newOpenAIResponsesProvider("openai", "key", srv.URL, "gpt-4.1", "sys", "task", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	for turn := 1; turn <= 2; turn++ {
		if res, err := p.Chat(t.Context()); err != nil || res.Text != "ok" {
			t.Fatalf("turn %d: text=%q err=%v, want ok", turn, res.Text, err)
		}
	}
	want := []bool{true, false, false}
	if len(sentReasoning) != len(want) {
		t.Fatalf("requests sent reasoning = %v, want %v", sentReasoning, want)
	}
	for i := range want {
		if sentReasoning[i] != want[i] {
			t.Fatalf("requests sent reasoning = %v, want %v", sentReasoning, want)
		}
	}
}

func TestOpenAIResponses_FailedResponseStatusReturnsError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{
			"id":     "resp_fail",
			"object": "response",
			"status": "failed",
			"model":  "gpt-5.6-terra",
			"error":  map[string]string{"code": "server_error", "message": "model execution failed"},
			"output": []any{},
			"usage":  map[string]int{"input_tokens": 12, "output_tokens": 0, "total_tokens": 12},
		})
	}))
	defer srv.Close()

	p, err := newOpenAIResponsesProvider("openai", "key", srv.URL, "gpt-5.6-terra", "sys", "task", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	res, err := p.Chat(t.Context())
	if err == nil {
		t.Fatal("expected error for failed response status")
	}
	if !strings.Contains(err.Error(), "model execution failed") {
		t.Errorf("error = %v, want message from response.error", err)
	}
	if res.InputTokens != 12 {
		t.Errorf("InputTokens = %d, want 12 preserved on failed response", res.InputTokens)
	}
}

func TestOpenAIResponses_IncludeRejectedDegradesOncePerRun(t *testing.T) {
	var mu sync.Mutex
	var sentInclude []bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if storeVal, ok := body["store"].(bool); !ok || storeVal {
			t.Errorf("store = %v (present=%v), want false", body["store"], ok)
		}
		_, withInclude := body["include"]
		mu.Lock()
		sentInclude = append(sentInclude, withInclude)
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		if withInclude {
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(map[string]any{"error": map[string]string{
				"message": "Unsupported value 'reasoning.encrypted_content' in include.",
				"param":   "include",
				"type":    "invalid_request_error",
			}})
			return
		}
		json.NewEncoder(w).Encode(openAIResponsesText("ok", "gpt-5.6-terra", 10, 5))
	}))
	defer srv.Close()

	p, err := newOpenAIResponsesProvider("openai", "key", srv.URL, "gpt-5.6-terra", "sys", "task", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	for turn := 1; turn <= 2; turn++ {
		if res, err := p.Chat(t.Context()); err != nil || res.Text != "ok" {
			t.Fatalf("turn %d: text=%q err=%v, want ok", turn, res.Text, err)
		}
	}
	want := []bool{true, false, false}
	if len(sentInclude) != len(want) {
		t.Fatalf("requests sent include = %v, want %v", sentInclude, want)
	}
	for i := range want {
		if sentInclude[i] != want[i] {
			t.Fatalf("requests sent include = %v, want %v", sentInclude, want)
		}
	}
}

func TestOpenAIResponses_PropagatesTraceparentAndHeaders(t *testing.T) {
	t.Setenv("OPENAI_API_MODE", "responses")
	var gotPath, gotTraceparent, gotCustom string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotTraceparent = r.Header.Get("traceparent")
		gotCustom = r.Header.Get("X-Route-Tag")
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(openAIResponsesText("hi", "gpt-5.6-terra", 5, 2))
	}))
	defer srv.Close()

	sc := newSpanContext("0123456789abcdef0123456789abcdef", "0123456789abcdef")
	ctx := trace.ContextWithSpanContext(context.Background(), sc)

	_, _, _, _, err := callOpenAI(
		ctx, "openai", "test-key", srv.URL, "gpt-5.6-terra", "sys", "hi", nil,
		map[string]string{"X-Route-Tag": "reasoning"},
	)
	if err != nil {
		t.Fatalf("callOpenAI: %v", err)
	}
	if gotPath != "/responses" {
		t.Errorf("path = %q, want /responses", gotPath)
	}
	if !strings.Contains(gotTraceparent, sc.TraceID().String()) {
		t.Errorf("traceparent = %q, want trace id %s", gotTraceparent, sc.TraceID())
	}
	if gotCustom != "reasoning" {
		t.Errorf("X-Route-Tag = %q, want reasoning", gotCustom)
	}
}

func openAIResponsesText(text, model string, inTok, outTok int) map[string]any {
	return map[string]any{
		"id":     "resp_test",
		"object": "response",
		"status": "completed",
		"model":  model,
		"output": []map[string]any{{
			"id":     "msg_1",
			"type":   "message",
			"role":   "assistant",
			"status": "completed",
			"content": []map[string]any{{
				"type": "output_text",
				"text": text,
			}},
		}},
		"usage": map[string]any{
			"input_tokens":         inTok,
			"input_tokens_details": map[string]int{"cached_tokens": 0},
			"output_tokens":        outTok,
			"total_tokens":         inTok + outTok,
		},
	}
}
