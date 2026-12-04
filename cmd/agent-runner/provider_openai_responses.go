package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"net/http"
	"net/url"
	"strings"

	"github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/responses"
	"github.com/openai/openai-go/v3/shared"
)

// openaiResponsesProvider adapts OpenAI's Responses API (/v1/responses) to the
// LLMProvider interface.
//
// OpenAI's gpt-5.x reasoning models reject function tools paired with reasoning
// on /v1/chat/completions, and several OpenAI-compatible gateways expose GPT
// models only on /responses. Keeping the Responses API as its own LLMProvider
// preserves its native wire shape (nested reasoning.effort, max_output_tokens,
// item-list input, reasoning + function_call round-trips, and
// function_call_output replies) without complicating Chat Completions.
type openaiResponsesProvider struct {
	client      openai.Client
	provider    string
	model       string
	system      string
	initialTask string
	input       responses.ResponseInputParam
	tools       []responses.ToolUnionParam
	toolsBytes  int
	sampling    samplingConfig
	// reasoningUnsupported latches once the backend rejects the reasoning
	// parameter so later requests in the run stop sending it.
	reasoningUnsupported bool
	// includeUnsupported latches once a non-OpenAI Responses gateway rejects
	// include=["reasoning.encrypted_content"] so later turns omit include.
	includeUnsupported bool
}

// resolveOpenAIAPIMode decides whether to route through the OpenAI Responses
// API instead of Chat Completions, and returns the baseURL with any trailing
// "/responses" path segment removed so the SDK does not double it.
//
// Precedence:
//  1. Explicit OPENAI_API_MODE env var ("responses" or "chat"/"chat_completions").
//  2. A baseURL whose path ends in "/responses" (explicit Responses endpoint,
//     such as a custom gateway or Copilot proxy).
//  3. OpenAI Responses-native models (gpt-5 family, o1-pro, o3-pro,
//     codex-mini-latest) only when the request targets OpenAI's hosted API
//     (api.openai.com, or provider == "openai" with no custom baseURL).
func resolveOpenAIAPIMode(provider, baseURL, model string) (bool, string) {
	cleanBase, hasResponsesSuffix := stripResponsesSuffix(baseURL)

	switch mode := strings.ToLower(strings.TrimSpace(getEnv("OPENAI_API_MODE", ""))); mode {
	case "", "auto":
		// Fall through to endpoint/model detection.
	case "responses":
		if hasResponsesSuffix {
			return true, cleanBase
		}
		return true, baseURL
	case "chat", "chat_completions", "chat-completions":
		return false, baseURL
	default:
		log.Printf("WARNING: unknown OPENAI_API_MODE %q; using auto detection (want auto, responses, or chat)", mode)
	}

	if hasResponsesSuffix {
		return true, cleanBase
	}

	if isOpenAIDestination(provider, baseURL) && isOpenAIResponsesModel(model) {
		return true, baseURL
	}

	return false, baseURL
}

// isOpenAIDestination reports whether the request targets OpenAI's hosted API
// directly: either baseURL (or an SDK-level OPENAI_BASE_URL when baseURL is
// empty) points at api.openai.com, or provider is "openai" with no custom base
// URL so the SDK defaults to https://api.openai.com/v1. Custom gateways using
// provider == "openai" with a non-OpenAI baseURL stay on Chat Completions
// unless explicitly opted in via OPENAI_API_MODE=responses or a .../responses
// base URL.
func isOpenAIDestination(provider, baseURL string) bool {
	effectiveBase := strings.TrimSpace(baseURL)
	if effectiveBase == "" {
		effectiveBase = strings.TrimSpace(getEnv("OPENAI_BASE_URL", ""))
	}
	if effectiveBase == "" {
		return strings.EqualFold(provider, "openai")
	}
	return isOpenAIHost(effectiveBase)
}

// stripResponsesSuffix trims a trailing "/responses" path segment from baseURL
// when present. The OpenAI SDK appends "responses" relative to the base URL, so
// passing ".../v1/responses" verbatim would otherwise post to
// ".../v1/responses/responses".
func stripResponsesSuffix(baseURL string) (string, bool) {
	raw := strings.TrimSpace(baseURL)
	if raw == "" {
		return "", false
	}
	u, err := url.Parse(raw)
	if err != nil {
		return baseURL, false
	}
	trimmedPath := strings.TrimRight(u.Path, "/")
	if !strings.HasSuffix(strings.ToLower(trimmedPath), "/responses") {
		return baseURL, false
	}
	u.Path = trimmedPath[:len(trimmedPath)-len("/responses")]
	return u.String(), true
}

// isOpenAIHost reports whether baseURL targets OpenAI's hosted API directly.
func isOpenAIHost(baseURL string) bool {
	raw := strings.TrimSpace(baseURL)
	if raw == "" {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	return strings.EqualFold(u.Hostname(), "api.openai.com")
}

// isOpenAIResponsesModel reports whether model belongs to an OpenAI model
// family that requires or natively targets /v1/responses (notably gpt-5.x
// reasoning models with function tools, plus Responses-only models).
func isOpenAIResponsesModel(model string) bool {
	m := strings.ToLower(strings.TrimSpace(model))
	m = strings.TrimPrefix(m, "openai/")
	switch {
	case m == "gpt-5", strings.HasPrefix(m, "gpt-5."), strings.HasPrefix(m, "gpt-5-"):
		return true
	case m == "o1-pro", strings.HasPrefix(m, "o1-pro-"):
		return true
	case m == "o3-pro", strings.HasPrefix(m, "o3-pro-"):
		return true
	case m == "codex-mini-latest":
		return true
	default:
		return false
	}
}

func newOpenAIResponsesProvider(provider, apiKey, baseURL, model, systemPrompt, task string, tools []ToolDef, headers map[string]string) (*openaiResponsesProvider, error) {
	client, err := newOpenAIClient(provider, apiKey, baseURL, model, headers, false)
	if err != nil {
		return nil, err
	}

	var respTools []responses.ToolUnionParam
	for _, t := range tools {
		params := t.Parameters
		if params == nil {
			params = map[string]any{
				"type":       "object",
				"properties": map[string]any{},
			}
		}
		// strict=false matches Chat Completions tool definitions: built-in,
		// MCP, and sidecar tools carry optional parameters without setting
		// additionalProperties=false on every schema.
		tool := responses.ToolParamOfFunction(t.Name, params, false)
		if t.Description != "" {
			tool.OfFunction.Description = openai.String(t.Description)
		}
		respTools = append(respTools, tool)
	}

	p := &openaiResponsesProvider{
		client:      client,
		provider:    provider,
		model:       model,
		system:      systemPrompt,
		initialTask: task,
		tools:       respTools,
		toolsBytes:  jsonBytes(respTools),
		sampling:    samplingFromEnv(),
	}
	p.ResetContext()
	return p, nil
}

func (p *openaiResponsesProvider) Name() string  { return p.provider }
func (p *openaiResponsesProvider) Model() string { return p.model }

// applySampling sets nested reasoning.effort, max_output_tokens, and
// temperature on a Responses API request.
func (p *openaiResponsesProvider) applySampling(params *responses.ResponseNewParams) {
	if effort := openaiReasoningEffort(p.sampling.thinking); effort != "" && !p.reasoningUnsupported {
		params.Reasoning = shared.ReasoningParam{Effort: effort}
	}
	if p.sampling.maxTokens > 0 {
		params.MaxOutputTokens = openai.Int(p.sampling.maxTokens)
	}
	if !math.IsNaN(p.sampling.temperature) {
		params.Temperature = openai.Float(p.sampling.temperature)
	}
}

// createResponse sends a Responses API request. If a backend rejects the
// reasoning parameter or include=["reasoning.encrypted_content"] (for example
// a non-reasoning model or a Responses-only gateway), it latches that for the
// rest of the run and retries without the unsupported field.
func (p *openaiResponsesProvider) createResponse(ctx context.Context, params responses.ResponseNewParams) (*responses.Response, error) {
	for attempt := 0; attempt < 3; attempt++ {
		resp, err := p.client.Responses.New(ctx, params)
		if err == nil {
			return resp, nil
		}
		if params.Reasoning.Effort != "" && isResponsesReasoningUnsupportedErr(err) {
			log.Printf("openai-responses: model %q rejected reasoning; retrying without it for the rest of this run", p.model)
			p.reasoningUnsupported = true
			params.Reasoning = shared.ReasoningParam{}
			continue
		}
		if len(params.Include) > 0 && isResponsesIncludeUnsupportedErr(err) {
			log.Printf("openai-responses: backend for %q rejected include=%v; retrying without include for the rest of this run", p.model, params.Include)
			p.includeUnsupported = true
			params.Include = nil
			continue
		}
		return nil, err
	}
	return p.client.Responses.New(ctx, params)
}

// isResponsesIncludeUnsupportedErr reports whether err is a 400 rejecting
// the Responses API include=["reasoning.encrypted_content"] parameter.
func isResponsesIncludeUnsupportedErr(err error) bool {
	var apiErr *openai.Error
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusBadRequest {
		return false
	}
	if apiErr.Param == "include" || strings.HasPrefix(apiErr.Param, "include[") {
		return true
	}
	msg := strings.ToLower(apiErr.Message)
	if msg == "" {
		msg = strings.ToLower(apiErr.Error())
	}
	if strings.Contains(msg, "reasoning.encrypted_content") {
		return true
	}
	return strings.Contains(msg, "include") &&
		(strings.Contains(msg, "not supported") || strings.Contains(msg, "unsupported") ||
			strings.Contains(msg, "unrecognized") || strings.Contains(msg, "unknown"))
}

// isResponsesReasoningUnsupportedErr reports whether err is a 400 rejecting
// the Responses API reasoning parameter.
func isResponsesReasoningUnsupportedErr(err error) bool {
	var apiErr *openai.Error
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusBadRequest {
		return false
	}
	if apiErr.Param == "reasoning" || apiErr.Param == "reasoning.effort" {
		return true
	}
	msg := strings.ToLower(apiErr.Message)
	if msg == "" {
		msg = strings.ToLower(apiErr.Error())
	}
	return strings.Contains(msg, "reasoning") &&
		(strings.Contains(msg, "not supported") || strings.Contains(msg, "unsupported") ||
			strings.Contains(msg, "unrecognized"))
}

func (p *openaiResponsesProvider) Chat(ctx context.Context) (ChatResult, error) {
	params := responses.ResponseNewParams{
		Model: shared.ResponsesModel(p.model),
		Input: responses.ResponseNewParamsInputUnion{
			OfInputItemList: p.input,
		},
		// Sympozium replays full conversation history client-side; disable
		// server-side response retention (which /v1/responses enables by
		// default) and request encrypted reasoning content so reasoning items
		// round-trip across stateless multi-turn tool calls.
		Store: openai.Bool(false),
	}
	if !p.includeUnsupported {
		params.Include = []responses.ResponseIncludable{
			responses.ResponseIncludableReasoningEncryptedContent,
		}
	}
	if p.system != "" {
		params.Instructions = openai.String(p.system)
	}
	p.applySampling(&params)
	if len(p.tools) > 0 {
		params.Tools = p.tools
	}

	if detailedLog.Enabled() {
		detailedLog.LogLLM("request", map[string]any{
			"provider":       p.provider,
			"api":            "responses",
			"model":          p.model,
			"messages_count": len(p.input),
			"tools_count":    len(p.tools),
			"tools_bytes":    p.toolsBytes,
			"messages_bytes": jsonBytes(p.input),
		})
	}

	resp, err := p.createResponse(ctx, params)
	if err != nil {
		return ChatResult{}, formatOpenAIError(err)
	}

	result := ChatResult{
		InputTokens:       int(resp.Usage.InputTokens),
		CachedInputTokens: int(resp.Usage.InputTokensDetails.CachedTokens),
		OutputTokens:      int(resp.Usage.OutputTokens),
		ResponseModel:     string(resp.Model),
	}
	if resp.Status == responses.ResponseStatusFailed || resp.Error.Message != "" {
		return result, fmt.Errorf("OpenAI response failed (%s): %s", resp.Error.Code, resp.Error.Message)
	}

	text := resp.OutputText()
	result.Text = text

	for _, item := range resp.Output {
		if item.Type != "function_call" {
			continue
		}
		fc := item.AsFunctionCall()
		callID := fc.CallID
		if callID == "" {
			callID = fc.ID
		}
		result.ToolCalls = append(result.ToolCalls, ToolCall{
			ID:    callID,
			Name:  fc.Name,
			Input: fc.Arguments,
		})
	}
	result.FinishReason = responsesFinishReason(resp, len(result.ToolCalls) > 0)

	if len(result.ToolCalls) > 0 {
		// Preserve output items in original order. On /v1/responses, OpenAI
		// requires any reasoning item emitted alongside a function_call to be
		// echoed back ahead of the function_call and its function_call_output.
		for _, item := range resp.Output {
			switch item.Type {
			case "reasoning":
				r := item.AsReasoning().ToParam()
				p.input = append(p.input, responses.ResponseInputItemUnionParam{OfReasoning: &r})
			case "message":
				m := item.AsMessage().ToParam()
				p.input = append(p.input, responses.ResponseInputItemUnionParam{OfOutputMessage: &m})
			case "function_call":
				fc := item.AsFunctionCall().ToParam()
				p.input = append(p.input, responses.ResponseInputItemUnionParam{OfFunctionCall: &fc})
			}
		}
	} else if text != "" {
		// Record the terminal assistant reply so a follow-up AddUserMessage
		// (e.g. in-place gate retry) preserves conversational history without
		// relying on server-side response state.
		p.input = append(p.input, responses.ResponseInputItemParamOfMessage(text, responses.EasyInputMessageRoleAssistant))
	}

	return result, nil
}

func (p *openaiResponsesProvider) AddToolResults(results []ToolResult) {
	for _, r := range results {
		p.input = append(p.input, responses.ResponseInputItemParamOfFunctionCallOutput(r.CallID, r.Content))
	}
}

// ReplaceToolResults rewrites function_call_output items in place, keyed by
// call_id, preserving the call_id linkage required by the Responses API.
func (p *openaiResponsesProvider) ReplaceToolResults(replacements map[string]string) {
	if len(replacements) == 0 {
		return
	}
	for i := range p.input {
		out := p.input[i].OfFunctionCallOutput
		if out == nil {
			continue
		}
		stub, ok := replacements[out.CallID]
		if !ok {
			continue
		}
		p.input[i] = responses.ResponseInputItemParamOfFunctionCallOutput(out.CallID, stub)
	}
}

// AddUserMessage appends a user turn so the next Chat call sees it.
func (p *openaiResponsesProvider) AddUserMessage(text string) {
	if text == "" {
		return
	}
	p.input = append(p.input, responses.ResponseInputItemParamOfMessage(text, responses.EasyInputMessageRoleUser))
}

// ResetContext rebuilds the input slice to the seed state so the next Chat or
// Prompt call behaves as if the conversation just began.
func (p *openaiResponsesProvider) ResetContext() {
	if p.initialTask != "" {
		p.input = responses.ResponseInputParam{
			responses.ResponseInputItemParamOfMessage(p.initialTask, responses.EasyInputMessageRoleUser),
		}
		return
	}
	p.input = nil
}

// Prompt issues a single Responses API call on behalf of a sidecar, matching
// openaiProvider.Prompt semantics for useContext isolation, error rollback,
// and structured json_schema output via text.format.
func (p *openaiResponsesProvider) Prompt(ctx context.Context, prompt string, useContext bool, schema json.RawMessage) (string, []byte, int, int, error) {
	if strings.TrimSpace(prompt) == "" {
		return "", nil, 0, 0, fmt.Errorf("prompt is empty")
	}

	var saved responses.ResponseInputParam
	rollbackUserTurn := false
	if !useContext {
		saved = p.input
		p.input = responses.ResponseInputParam{
			responses.ResponseInputItemParamOfMessage(prompt, responses.EasyInputMessageRoleUser),
		}
		defer func() { p.input = saved }()
	} else {
		rollbackUserTurn = true
		p.input = append(p.input, responses.ResponseInputItemParamOfMessage(prompt, responses.EasyInputMessageRoleUser))
		defer func() {
			if rollbackUserTurn && len(p.input) > 0 {
				p.input = p.input[:len(p.input)-1]
			}
		}()
	}

	params := responses.ResponseNewParams{
		Model: shared.ResponsesModel(p.model),
		Input: responses.ResponseNewParamsInputUnion{
			OfInputItemList: p.input,
		},
		Store: openai.Bool(false),
	}
	if p.system != "" {
		params.Instructions = openai.String(p.system)
	}
	p.applySampling(&params)

	if len(schema) > 0 {
		var format struct {
			Type   string          `json:"type"`
			Name   string          `json:"name"`
			Schema json.RawMessage `json:"schema"`
			Strict *bool           `json:"strict,omitempty"`
		}
		if err := json.Unmarshal(schema, &format); err == nil && format.Type == "json_schema" {
			var schemaObj map[string]any
			if err := json.Unmarshal(format.Schema, &schemaObj); err == nil {
				cfg := responses.ResponseFormatTextConfigParamOfJSONSchema(format.Name, schemaObj)
				cfg.OfJSONSchema.Strict = openai.Bool(format.Strict == nil || *format.Strict)
				params.Text = responses.ResponseTextConfigParam{Format: cfg}
			}
		}
	}

	resp, err := p.createResponse(ctx, params)
	if err != nil {
		return "", nil, 0, 0, formatOpenAIError(err)
	}

	inTok := int(resp.Usage.InputTokens)
	outTok := int(resp.Usage.OutputTokens)
	if resp.Status == responses.ResponseStatusFailed || resp.Error.Message != "" {
		return "", nil, inTok, outTok, fmt.Errorf("OpenAI response failed (%s): %s", resp.Error.Code, resp.Error.Message)
	}

	text := resp.OutputText()

	if useContext {
		p.input = append(p.input, responses.ResponseInputItemParamOfMessage(text, responses.EasyInputMessageRoleAssistant))
		rollbackUserTurn = false
	}

	var parsed []byte
	if len(schema) > 0 {
		trimmed := strings.TrimSpace(text)
		if json.Valid([]byte(trimmed)) {
			parsed = []byte(trimmed)
		} else {
			return text, nil, inTok, outTok, fmt.Errorf(
				"schema requested but model output was not valid JSON: %.200s", text)
		}
	}
	return text, parsed, inTok, outTok, nil
}

func formatOpenAIError(err error) error {
	var apiErr *openai.Error
	if errors.As(err, &apiErr) {
		return fmt.Errorf("OpenAI API error (HTTP %d): %s",
			apiErr.StatusCode, truncate(apiErr.Error(), 500))
	}
	return fmt.Errorf("OpenAI API error: %w", err)
}

func responsesFinishReason(resp *responses.Response, hasToolCalls bool) string {
	if hasToolCalls {
		return "tool_calls"
	}
	if resp.Status == responses.ResponseStatusIncomplete && resp.IncompleteDetails.Reason != "" {
		return resp.IncompleteDetails.Reason
	}
	if resp.Status == responses.ResponseStatusCompleted {
		return "stop"
	}
	return string(resp.Status)
}
