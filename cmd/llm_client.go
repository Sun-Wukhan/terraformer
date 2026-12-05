// Copyright 2026 The Terraformer Authors.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//	http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// LLM access for `terraformer ask` is configured through the
// environment only (the pattern the K67 project uses): a key is never
// accepted as a flag, an argument or a config file value, and it is
// never printed, logged or included in the payload preview. Only the
// provider, model and endpoint host are ever shown to the user.
//
//	TERRAFORMER_LLM_PROVIDER  openai | anthropic | ollama | openai-compatible
//	TERRAFORMER_LLM_MODEL     model name (per-provider default below)
//	TERRAFORMER_LLM_BASE_URL  API root override (required for
//	                          openai-compatible; ollama defaults to
//	                          http://127.0.0.1:11434)
//	OPENAI_API_KEY            key for openai and openai-compatible
//	ANTHROPIC_API_KEY         key for anthropic
//
// With no explicit provider, openai wins when OPENAI_API_KEY is set,
// then anthropic when ANTHROPIC_API_KEY is set.

type llmConfig struct {
	Provider string
	Model    string
	BaseURL  string
	APIKey   string // secret: never render this anywhere
}

func resolveLLMConfig(getenv func(string) string) (llmConfig, error) {
	var cfg llmConfig
	cfg.Provider = strings.ToLower(strings.TrimSpace(getenv("TERRAFORMER_LLM_PROVIDER")))
	if cfg.Provider == "" {
		switch {
		case getenv("OPENAI_API_KEY") != "":
			cfg.Provider = "openai"
		case getenv("ANTHROPIC_API_KEY") != "":
			cfg.Provider = "anthropic"
		default:
			return cfg, fmt.Errorf("no LLM configured: set OPENAI_API_KEY (OpenAI) or ANTHROPIC_API_KEY (Anthropic), or set TERRAFORMER_LLM_PROVIDER=ollama for a local model; TERRAFORMER_LLM_PROVIDER also accepts openai, anthropic and openai-compatible")
		}
	}

	cfg.BaseURL = strings.TrimSpace(getenv("TERRAFORMER_LLM_BASE_URL"))
	cfg.Model = strings.TrimSpace(getenv("TERRAFORMER_LLM_MODEL"))

	switch cfg.Provider {
	case "openai", "openai-compatible":
		cfg.APIKey = getenv("OPENAI_API_KEY")
		if cfg.APIKey == "" {
			return cfg, fmt.Errorf("TERRAFORMER_LLM_PROVIDER=%s needs OPENAI_API_KEY set in the environment", cfg.Provider)
		}
		if cfg.Provider == "openai-compatible" && cfg.BaseURL == "" {
			return cfg, fmt.Errorf("TERRAFORMER_LLM_PROVIDER=openai-compatible needs TERRAFORMER_LLM_BASE_URL set to the provider's API root")
		}
		if cfg.BaseURL == "" {
			cfg.BaseURL = "https://api.openai.com/v1"
		}
		if cfg.Model == "" {
			cfg.Model = "gpt-4o-mini"
		}
	case "anthropic":
		cfg.APIKey = getenv("ANTHROPIC_API_KEY")
		if cfg.APIKey == "" {
			return cfg, fmt.Errorf("TERRAFORMER_LLM_PROVIDER=anthropic needs ANTHROPIC_API_KEY set in the environment")
		}
		if cfg.BaseURL == "" {
			cfg.BaseURL = "https://api.anthropic.com"
		}
		if cfg.Model == "" {
			cfg.Model = "claude-sonnet-4-5"
		}
	case "ollama":
		if cfg.BaseURL == "" {
			cfg.BaseURL = "http://127.0.0.1:11434"
		}
		if cfg.Model == "" {
			cfg.Model = "llama3.1"
		}
	default:
		return cfg, fmt.Errorf("unknown TERRAFORMER_LLM_PROVIDER %q: use openai, anthropic, ollama or openai-compatible", cfg.Provider)
	}
	return cfg, nil
}

// endpointHost renders scheme://host for the payload preview. It can
// never contain the API key: the key travels in a header, not the URL.
func (c llmConfig) endpointHost() string {
	u, err := url.Parse(c.BaseURL)
	if err != nil || u.Host == "" {
		return c.BaseURL
	}
	return u.Scheme + "://" + u.Host
}

// --- provider-neutral conversation model --------------------------------

type llmToolDef struct {
	Name        string
	Description string
	Schema      map[string]interface{}
}

type llmToolCall struct {
	ID   string
	Name string
	Args json.RawMessage
}

type llmToolResult struct {
	CallID  string
	Name    string
	Text    string
	IsError bool
}

// llmMessage is one conversation turn. A user turn is either plain
// text or a batch of tool results; an assistant turn is text and/or
// tool calls.
type llmMessage struct {
	Role        string // "user" or "assistant"
	Text        string
	ToolCalls   []llmToolCall
	ToolResults []llmToolResult
}

type llmUsage struct {
	PromptTokens     int
	CompletionTokens int
}

type llmResponse struct {
	Text      string
	ToolCalls []llmToolCall
	Usage     *llmUsage // nil when the API does not report usage
}

// llmClient is the small internal chat interface both provider
// implementations satisfy. requestPayload returns the exact JSON body
// Chat would send for the given conversation, so the payload preview
// shows the real payload (which never includes the API key: that goes
// in a header at send time).
type llmClient interface {
	Chat(ctx context.Context, msgs []llmMessage) (*llmResponse, error)
	requestPayload(msgs []llmMessage) ([]byte, error)
}

func newLLMClient(cfg llmConfig, system string, tools []llmToolDef) llmClient {
	hc := &http.Client{Timeout: 120 * time.Second}
	if cfg.Provider == "anthropic" {
		return &anthropicClient{cfg: cfg, system: system, tools: tools, http: hc}
	}
	return &openAIClient{cfg: cfg, system: system, tools: tools, http: hc}
}

// llmToolDefs exposes the MCP server's tools to the LLM, from the same
// definitions `terraformer mcp` serves, so the two surfaces cannot
// drift apart.
func llmToolDefs() []llmToolDef {
	defs := make([]llmToolDef, 0, len(mcpTools()))
	for _, t := range mcpTools() {
		s, _ := t.InputSchema.(map[string]interface{})
		defs = append(defs, llmToolDef{Name: t.Name, Description: t.Description, Schema: s})
	}
	return defs
}

func postJSON(ctx context.Context, hc *http.Client, endpoint string, headers map[string]string, body []byte) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("LLM request failed: %v", err)
	}
	defer resp.Body.Close()
	out, err := io.ReadAll(io.LimitReader(resp.Body, 4*1024*1024))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("LLM API at %s returned %s: %s", endpoint, resp.Status, truncateForError(string(out)))
	}
	return out, nil
}

func truncateForError(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > 400 {
		s = s[:400] + "..."
	}
	return s
}

// --- OpenAI-shaped client (openai, openai-compatible, ollama) -----------

type openAIClient struct {
	cfg    llmConfig
	system string
	tools  []llmToolDef
	http   *http.Client
}

func (c *openAIClient) endpoint() string {
	return strings.TrimSuffix(c.cfg.BaseURL, "/") + "/chat/completions"
}

type oaiToolCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type oaiMessage struct {
	Role       string        `json:"role"`
	Content    *string       `json:"content,omitempty"`
	ToolCalls  []oaiToolCall `json:"tool_calls,omitempty"`
	ToolCallID string        `json:"tool_call_id,omitempty"`
}

func (c *openAIClient) buildBody(msgs []llmMessage) ([]byte, error) {
	out := []oaiMessage{{Role: "system", Content: &c.system}}
	for _, m := range msgs {
		switch {
		case len(m.ToolResults) > 0:
			for _, r := range m.ToolResults {
				text := r.Text
				out = append(out, oaiMessage{Role: "tool", ToolCallID: r.CallID, Content: &text})
			}
		case m.Role == "assistant":
			am := oaiMessage{Role: "assistant"}
			if m.Text != "" {
				am.Content = &m.Text
			}
			for _, tc := range m.ToolCalls {
				oc := oaiToolCall{ID: tc.ID, Type: "function"}
				oc.Function.Name = tc.Name
				oc.Function.Arguments = string(normalizeArgs(tc.Args))
				am.ToolCalls = append(am.ToolCalls, oc)
			}
			out = append(out, am)
		default:
			text := m.Text
			out = append(out, oaiMessage{Role: "user", Content: &text})
		}
	}
	tools := make([]map[string]interface{}, 0, len(c.tools))
	for _, t := range c.tools {
		tools = append(tools, map[string]interface{}{
			"type": "function",
			"function": map[string]interface{}{
				"name":        t.Name,
				"description": t.Description,
				"parameters":  t.Schema,
			},
		})
	}
	return json.Marshal(map[string]interface{}{
		"model":    c.cfg.Model,
		"messages": out,
		"tools":    tools,
	})
}

func (c *openAIClient) requestPayload(msgs []llmMessage) ([]byte, error) {
	body, err := c.buildBody(msgs)
	if err != nil {
		return nil, err
	}
	var pretty bytes.Buffer
	if err := json.Indent(&pretty, body, "", "  "); err != nil {
		return body, nil
	}
	return pretty.Bytes(), nil
}

// normalizeArgs returns tool-call arguments as a JSON object: APIs
// variously hand back a JSON string, a raw object, or nothing.
func normalizeArgs(raw json.RawMessage) json.RawMessage {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return json.RawMessage("{}")
	}
	if raw[0] == '"' {
		var s string
		if err := json.Unmarshal(raw, &s); err == nil {
			if strings.TrimSpace(s) == "" {
				return json.RawMessage("{}")
			}
			return json.RawMessage(s)
		}
	}
	return raw
}

func (c *openAIClient) Chat(ctx context.Context, msgs []llmMessage) (*llmResponse, error) {
	body, err := c.buildBody(msgs)
	if err != nil {
		return nil, err
	}
	headers := map[string]string{}
	if c.cfg.APIKey != "" {
		headers["Authorization"] = "Bearer " + c.cfg.APIKey
	}
	raw, err := postJSON(ctx, c.http, c.endpoint(), headers, body)
	if err != nil {
		return nil, err
	}
	var parsed struct {
		Choices []struct {
			Message struct {
				Content   *string `json:"content"`
				ToolCalls []struct {
					ID       string `json:"id"`
					Function struct {
						Name      string          `json:"name"`
						Arguments json.RawMessage `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
			} `json:"message"`
		} `json:"choices"`
		Usage *struct {
			PromptTokens     int `json:"prompt_tokens"`
			CompletionTokens int `json:"completion_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, fmt.Errorf("could not parse LLM response: %v", err)
	}
	if len(parsed.Choices) == 0 {
		return nil, fmt.Errorf("LLM API returned no choices")
	}
	msg := parsed.Choices[0].Message
	resp := &llmResponse{}
	if msg.Content != nil {
		resp.Text = *msg.Content
	}
	for _, tc := range msg.ToolCalls {
		resp.ToolCalls = append(resp.ToolCalls, llmToolCall{
			ID:   tc.ID,
			Name: tc.Function.Name,
			Args: normalizeArgs(tc.Function.Arguments),
		})
	}
	if parsed.Usage != nil {
		resp.Usage = &llmUsage{PromptTokens: parsed.Usage.PromptTokens, CompletionTokens: parsed.Usage.CompletionTokens}
	}
	return resp, nil
}

// --- Anthropic client -----------------------------------------------------

type anthropicClient struct {
	cfg    llmConfig
	system string
	tools  []llmToolDef
	http   *http.Client
}

func (c *anthropicClient) endpoint() string {
	return strings.TrimSuffix(c.cfg.BaseURL, "/") + "/v1/messages"
}

func (c *anthropicClient) buildBody(msgs []llmMessage) ([]byte, error) {
	type block map[string]interface{}
	out := make([]map[string]interface{}, 0, len(msgs))
	for _, m := range msgs {
		switch {
		case len(m.ToolResults) > 0:
			blocks := make([]block, 0, len(m.ToolResults))
			for _, r := range m.ToolResults {
				b := block{"type": "tool_result", "tool_use_id": r.CallID, "content": r.Text}
				if r.IsError {
					b["is_error"] = true
				}
				blocks = append(blocks, b)
			}
			out = append(out, map[string]interface{}{"role": "user", "content": blocks})
		case m.Role == "assistant":
			blocks := []block{}
			if m.Text != "" {
				blocks = append(blocks, block{"type": "text", "text": m.Text})
			}
			for _, tc := range m.ToolCalls {
				var input interface{}
				if err := json.Unmarshal(normalizeArgs(tc.Args), &input); err != nil {
					input = map[string]interface{}{}
				}
				blocks = append(blocks, block{"type": "tool_use", "id": tc.ID, "name": tc.Name, "input": input})
			}
			out = append(out, map[string]interface{}{"role": "assistant", "content": blocks})
		default:
			out = append(out, map[string]interface{}{"role": "user", "content": m.Text})
		}
	}
	tools := make([]map[string]interface{}, 0, len(c.tools))
	for _, t := range c.tools {
		tools = append(tools, map[string]interface{}{
			"name":         t.Name,
			"description":  t.Description,
			"input_schema": t.Schema,
		})
	}
	return json.Marshal(map[string]interface{}{
		"model":      c.cfg.Model,
		"max_tokens": 4096,
		"system":     c.system,
		"messages":   out,
		"tools":      tools,
	})
}

func (c *anthropicClient) requestPayload(msgs []llmMessage) ([]byte, error) {
	body, err := c.buildBody(msgs)
	if err != nil {
		return nil, err
	}
	var pretty bytes.Buffer
	if err := json.Indent(&pretty, body, "", "  "); err != nil {
		return body, nil
	}
	return pretty.Bytes(), nil
}

func (c *anthropicClient) Chat(ctx context.Context, msgs []llmMessage) (*llmResponse, error) {
	body, err := c.buildBody(msgs)
	if err != nil {
		return nil, err
	}
	headers := map[string]string{
		"x-api-key":         c.cfg.APIKey,
		"anthropic-version": "2023-06-01",
	}
	raw, err := postJSON(ctx, c.http, c.endpoint(), headers, body)
	if err != nil {
		return nil, err
	}
	var parsed struct {
		Content []struct {
			Type  string          `json:"type"`
			Text  string          `json:"text"`
			ID    string          `json:"id"`
			Name  string          `json:"name"`
			Input json.RawMessage `json:"input"`
		} `json:"content"`
		Usage *struct {
			InputTokens  int `json:"input_tokens"`
			OutputTokens int `json:"output_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, fmt.Errorf("could not parse LLM response: %v", err)
	}
	resp := &llmResponse{}
	var texts []string
	for _, b := range parsed.Content {
		switch b.Type {
		case "text":
			texts = append(texts, b.Text)
		case "tool_use":
			resp.ToolCalls = append(resp.ToolCalls, llmToolCall{ID: b.ID, Name: b.Name, Args: normalizeArgs(b.Input)})
		}
	}
	resp.Text = strings.Join(texts, "\n")
	if parsed.Usage != nil {
		resp.Usage = &llmUsage{PromptTokens: parsed.Usage.InputTokens, CompletionTokens: parsed.Usage.OutputTokens}
	}
	return resp, nil
}
