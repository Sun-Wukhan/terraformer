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
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func envFrom(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

// --- OpenAI-shaped stub: list_services, then plan_import, then text ------

func TestAskOpenAIScriptedConversation(t *testing.T) {
	var calls int32
	var sawServicesResult bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		n := atomic.AddInt32(&calls, 1)
		w.Header().Set("Content-Type", "application/json")
		switch n {
		case 1:
			fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","content":null,"tool_calls":[{"id":"call_1","type":"function","function":{"name":"list_services","arguments":"{\"provider\":\"google\"}"}}]}}],"usage":{"prompt_tokens":10,"completion_tokens":5}}`)
		case 2:
			if strings.Contains(string(body), "networks") {
				sawServicesResult = true
			}
			fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","content":null,"tool_calls":[{"id":"call_2","type":"function","function":{"name":"plan_import","arguments":"{\"provider\":\"google\",\"services\":[\"networks\"],\"projects\":[\"demo\"]}"}}]}}],"usage":{"prompt_tokens":20,"completion_tokens":6}}`)
		default:
			fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","content":"Plan ready: terraformer import google --resources=networks for project demo."}}],"usage":{"prompt_tokens":30,"completion_tokens":7}}`)
		}
	}))
	defer srv.Close()

	getenv := envFrom(map[string]string{
		"TERRAFORMER_LLM_PROVIDER": "openai",
		"OPENAI_API_KEY":           "dummy-test-key",
		"TERRAFORMER_LLM_BASE_URL": srv.URL,
	})
	var out strings.Builder
	err := runAsk(context.Background(), "import my networks from project demo",
		askOptions{Yes: true, MaxRounds: 8, OutputDir: "./generated"},
		strings.NewReader(""), &out, getenv)
	if err != nil {
		t.Fatalf("runAsk: %v", err)
	}
	if calls != 3 {
		t.Fatalf("stub saw %d requests, want 3", calls)
	}
	if !sawServicesResult {
		t.Error("second request did not carry the list_services tool result back to the model")
	}
	for _, want := range []string{"tool: list_services", "tool: plan_import", "Plan ready: terraformer import google"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output missing %q\n--- output ---\n%s", want, out.String())
		}
	}
}

// --- Anthropic-shaped stub: one tool_use round, then text -----------------

func TestAskAnthropicToolUse(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("x-api-key"); got != "dummy-anthropic-key" {
			t.Errorf("x-api-key header = %q", got)
		}
		n := atomic.AddInt32(&calls, 1)
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			fmt.Fprint(w, `{"content":[{"type":"tool_use","id":"tu_1","name":"version","input":{}}],"usage":{"input_tokens":9,"output_tokens":4}}`)
			return
		}
		fmt.Fprint(w, `{"content":[{"type":"text","text":"You are running Terraformer dev."}],"usage":{"input_tokens":12,"output_tokens":6}}`)
	}))
	defer srv.Close()

	getenv := envFrom(map[string]string{
		"TERRAFORMER_LLM_PROVIDER": "anthropic",
		"ANTHROPIC_API_KEY":        "dummy-anthropic-key",
		"TERRAFORMER_LLM_BASE_URL": srv.URL,
	})
	var out strings.Builder
	err := runAsk(context.Background(), "what version is this?",
		askOptions{Yes: true, MaxRounds: 8, OutputDir: "./generated"},
		strings.NewReader(""), &out, getenv)
	if err != nil {
		t.Fatalf("runAsk: %v", err)
	}
	if calls != 2 {
		t.Fatalf("stub saw %d requests, want 2", calls)
	}
	if !strings.Contains(out.String(), "tool: version") || !strings.Contains(out.String(), "You are running Terraformer dev.") {
		t.Errorf("output missing tool call or final answer\n--- output ---\n%s", out.String())
	}
}

// --- the human gate, driven through the loop with a fake client -----------

type fakeLLMClient struct {
	responses []*llmResponse
	seen      [][]llmMessage
}

func (f *fakeLLMClient) Chat(_ context.Context, msgs []llmMessage) (*llmResponse, error) {
	cp := make([]llmMessage, len(msgs))
	copy(cp, msgs)
	f.seen = append(f.seen, cp)
	if len(f.responses) == 0 {
		return &llmResponse{Text: "done"}, nil
	}
	r := f.responses[0]
	f.responses = f.responses[1:]
	return r, nil
}

func (f *fakeLLMClient) requestPayload([]llmMessage) ([]byte, error) { return []byte("{}"), nil }

func realImportCall() llmToolCall {
	return llmToolCall{
		ID:   "call_real",
		Name: "run_import",
		Args: json.RawMessage(`{"provider":"google","services":["networks"],"projects":["demo"],"dry_run":false}`),
	}
}

func TestAskGateDeclinedNeverDispatches(t *testing.T) {
	client := &fakeLLMClient{responses: []*llmResponse{
		{ToolCalls: []llmToolCall{realImportCall()}},
		{Text: "Understood, no real import."},
	}}
	dispatched := false
	runner := &askRunner{
		client: client,
		dispatch: func(name string, args json.RawMessage) (string, bool) {
			dispatched = true
			return "{}", false
		},
		out:  &strings.Builder{},
		opts: askOptions{MaxRounds: 8, OutputDir: "./generated"},
	}
	var gateOut strings.Builder
	input := strings.NewReader("n\n")
	runner.authorize = func(a *mcpImportArgs) bool {
		return authorizeRealImport(a, "./generated", input, &gateOut)
	}
	if err := runner.run(context.Background(), "import networks for real"); err != nil {
		t.Fatalf("run: %v", err)
	}
	if dispatched {
		t.Error("run_import was dispatched even though the human said no")
	}
	if len(client.seen) < 2 {
		t.Fatalf("model got %d turns, want 2", len(client.seen))
	}
	last := client.seen[1][len(client.seen[1])-1]
	if len(last.ToolResults) != 1 || !strings.Contains(last.ToolResults[0].Text, "declined") {
		t.Errorf("model did not receive a declined tool result: %+v", last.ToolResults)
	}
	if !strings.Contains(gateOut.String(), "Run this import for real into ./generated?") {
		t.Errorf("gate prompt missing or wrong:\n%s", gateOut.String())
	}
}

func TestAskGateYesInjectsConfirm(t *testing.T) {
	client := &fakeLLMClient{responses: []*llmResponse{
		{ToolCalls: []llmToolCall{realImportCall()}},
		{Text: "Imported."},
	}}
	var gotArgs map[string]interface{}
	runner := &askRunner{
		client: client,
		dispatch: func(name string, args json.RawMessage) (string, bool) {
			_ = json.Unmarshal(args, &gotArgs)
			return `{"imported": 3}`, false
		},
		out:  &strings.Builder{},
		opts: askOptions{MaxRounds: 8, OutputDir: "./generated"},
	}
	input := strings.NewReader("y\n")
	runner.authorize = func(a *mcpImportArgs) bool {
		return authorizeRealImport(a, "./generated", input, io.Discard)
	}
	if err := runner.run(context.Background(), "import networks for real"); err != nil {
		t.Fatalf("run: %v", err)
	}
	if gotArgs == nil {
		t.Fatal("run_import was never dispatched after a yes")
	}
	if gotArgs["confirm"] != true {
		t.Errorf("dispatched args do not carry loop-injected confirm=true: %v", gotArgs)
	}
	if gotArgs["output_dir"] != "./generated" {
		t.Errorf("dispatched args output_dir = %v, want ./generated", gotArgs["output_dir"])
	}
	if gotArgs["dry_run"] != false {
		t.Errorf("dispatched args dry_run = %v, want false", gotArgs["dry_run"])
	}
}

func TestAuthorizeRealImportAnswers(t *testing.T) {
	args := &mcpImportArgs{Provider: "google", Services: []string{"networks"}, Projects: []string{"demo"}}
	cases := []struct {
		input string
		want  bool
	}{
		{"y\n", true},
		{"yes\n", true},
		{"Y\n", true},
		{"  yes  \n", true},
		{"n\n", false},
		{"\n", false},
		{"", false}, // EOF fails closed
		{"maybe\n", false},
		{"yes please\n", false},
	}
	for _, c := range cases {
		var out strings.Builder
		got := authorizeRealImport(args, "./generated", strings.NewReader(c.input), &out)
		if got != c.want {
			t.Errorf("input %q: got %v, want %v", c.input, got, c.want)
		}
	}
}

// --- config resolution ------------------------------------------------------

func TestLLMConfigMissingEverything(t *testing.T) {
	_, err := resolveLLMConfig(envFrom(map[string]string{}))
	if err == nil {
		t.Fatal("expected an error with no LLM environment set")
	}
	for _, name := range []string{"OPENAI_API_KEY", "ANTHROPIC_API_KEY"} {
		if !strings.Contains(err.Error(), name) {
			t.Errorf("error should name %s, got: %v", name, err)
		}
	}
}

func TestLLMConfigMissingKeyNamesVariable(t *testing.T) {
	_, err := resolveLLMConfig(envFrom(map[string]string{"TERRAFORMER_LLM_PROVIDER": "anthropic"}))
	if err == nil || !strings.Contains(err.Error(), "ANTHROPIC_API_KEY") {
		t.Errorf("anthropic without key: err = %v", err)
	}
	_, err = resolveLLMConfig(envFrom(map[string]string{"TERRAFORMER_LLM_PROVIDER": "openai"}))
	if err == nil || !strings.Contains(err.Error(), "OPENAI_API_KEY") {
		t.Errorf("openai without key: err = %v", err)
	}
	_, err = resolveLLMConfig(envFrom(map[string]string{
		"TERRAFORMER_LLM_PROVIDER": "openai-compatible",
		"OPENAI_API_KEY":           "k",
	}))
	if err == nil || !strings.Contains(err.Error(), "TERRAFORMER_LLM_BASE_URL") {
		t.Errorf("openai-compatible without base URL: err = %v", err)
	}
	_, err = resolveLLMConfig(envFrom(map[string]string{"TERRAFORMER_LLM_PROVIDER": "bogus", "OPENAI_API_KEY": "k"}))
	if err == nil || !strings.Contains(err.Error(), "bogus") {
		t.Errorf("unknown provider: err = %v", err)
	}
}

func TestLLMConfigDefaults(t *testing.T) {
	cfg, err := resolveLLMConfig(envFrom(map[string]string{"OPENAI_API_KEY": "k"}))
	if err != nil || cfg.Provider != "openai" || cfg.Model != "gpt-4o-mini" || cfg.BaseURL != "https://api.openai.com/v1" {
		t.Errorf("openai default: %+v, err %v", cfg, err)
	}
	cfg, err = resolveLLMConfig(envFrom(map[string]string{"ANTHROPIC_API_KEY": "k"}))
	if err != nil || cfg.Provider != "anthropic" || cfg.Model != "claude-sonnet-4-5" {
		t.Errorf("anthropic default: %+v, err %v", cfg, err)
	}
	// An explicit provider beats key-based detection; ollama needs no key.
	cfg, err = resolveLLMConfig(envFrom(map[string]string{"TERRAFORMER_LLM_PROVIDER": "ollama", "OPENAI_API_KEY": "k"}))
	if err != nil || cfg.Provider != "ollama" || cfg.Model != "llama3.1" || cfg.BaseURL != "http://127.0.0.1:11434" {
		t.Errorf("ollama default: %+v, err %v", cfg, err)
	}
	cfg, err = resolveLLMConfig(envFrom(map[string]string{
		"OPENAI_API_KEY":        "k",
		"TERRAFORMER_LLM_MODEL": "gpt-4o",
	}))
	if err != nil || cfg.Model != "gpt-4o" {
		t.Errorf("model override: %+v, err %v", cfg, err)
	}
}

// --- payload preview ---------------------------------------------------------

func TestAskPayloadPreviewNeverContainsKey(t *testing.T) {
	const secret = "sk-dummy-SECRET-do-not-print"
	for _, tc := range []struct {
		name string
		env  map[string]string
	}{
		{"openai", map[string]string{"OPENAI_API_KEY": secret}},
		{"anthropic", map[string]string{"ANTHROPIC_API_KEY": secret}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := resolveLLMConfig(envFrom(tc.env))
			if err != nil {
				t.Fatal(err)
			}
			client := newLLMClient(cfg, askSystemPrompt, llmToolDefs())
			preview, err := buildPayloadPreview(cfg, client, "import my networks")
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(preview, secret) {
				t.Error("payload preview contains the API key")
			}
			for _, want := range []string{cfg.Provider, cfg.Model, cfg.endpointHost(), "import my networks"} {
				if !strings.Contains(preview, want) {
					t.Errorf("preview missing %q", want)
				}
			}
		})
	}
}

func TestAskPreviewWaitAbortsOnClosedStdin(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		fmt.Fprint(w, `{"choices":[{"message":{"content":"hi"}}]}`)
	}))
	defer srv.Close()
	getenv := envFrom(map[string]string{
		"OPENAI_API_KEY":           "dummy",
		"TERRAFORMER_LLM_BASE_URL": srv.URL,
	})
	err := runAsk(context.Background(), "hello",
		askOptions{Interactive: true, MaxRounds: 8, OutputDir: "./generated"},
		strings.NewReader(""), &strings.Builder{}, getenv)
	if err == nil {
		t.Fatal("expected an abort error when stdin is closed at the preview")
	}
	if calls != 0 {
		t.Errorf("LLM was called %d times despite the aborted preview", calls)
	}
}

func TestAskToolDefsMatchMCPTools(t *testing.T) {
	defs := llmToolDefs()
	if len(defs) != len(mcpTools()) {
		t.Fatalf("llmToolDefs has %d tools, mcpTools has %d", len(defs), len(mcpTools()))
	}
	for i, d := range defs {
		if d.Name != mcpTools()[i].Name {
			t.Errorf("tool %d: ask serves %q, mcp serves %q", i, d.Name, mcpTools()[i].Name)
		}
	}
}

func TestAskMaxRoundsStops(t *testing.T) {
	looping := &llmResponse{ToolCalls: []llmToolCall{{ID: "c1", Name: "version", Args: json.RawMessage(`{}`)}}}
	client := &fakeLLMClient{responses: []*llmResponse{looping, looping, looping}}
	runner := &askRunner{
		client:   client,
		dispatch: mcpDispatch,
		out:      &strings.Builder{},
		opts:     askOptions{MaxRounds: 2, OutputDir: "./generated"},
	}
	runner.authorize = func(a *mcpImportArgs) bool { return false }
	err := runner.run(context.Background(), "loop forever")
	if err == nil || !strings.Contains(err.Error(), "stopped after 2 rounds") {
		t.Errorf("err = %v, want a max-rounds stop", err)
	}
}
