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
	"encoding/json"
	"strings"
	"testing"
)

func rpc(t *testing.T, s *mcpServer, line string) *rpcResponse {
	t.Helper()
	resp := s.handleLine([]byte(line))
	if resp == nil {
		t.Fatalf("expected a response to %s", line)
	}
	return resp
}

func toolCall(t *testing.T, s *mcpServer, name string, args string) toolResult {
	t.Helper()
	resp := rpc(t, s, `{"jsonrpc":"2.0","id":9,"method":"tools/call","params":{"name":"`+name+`","arguments":`+args+`}}`)
	if resp.Error != nil {
		t.Fatalf("tools/call %s returned RPC error: %+v", name, resp.Error)
	}
	res, ok := resp.Result.(toolResult)
	if !ok {
		t.Fatalf("tools/call %s result has type %T, want toolResult", name, resp.Result)
	}
	return res
}

func TestMCPInitialize(t *testing.T) {
	s := newMCPServer()
	resp := rpc(t, s, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05","capabilities":{},"clientInfo":{"name":"test","version":"0"}}}`)
	if resp.Error != nil {
		t.Fatalf("initialize error: %+v", resp.Error)
	}
	result, ok := resp.Result.(map[string]interface{})
	if !ok {
		t.Fatalf("result type %T", resp.Result)
	}
	if result["protocolVersion"] != "2024-11-05" {
		t.Fatalf("protocolVersion = %v", result["protocolVersion"])
	}
	info, ok := result["serverInfo"].(map[string]interface{})
	if !ok || info["name"] != "terraformer" {
		t.Fatalf("serverInfo = %v", result["serverInfo"])
	}
	if _, ok := result["capabilities"].(map[string]interface{})["tools"]; !ok {
		t.Fatalf("capabilities missing tools: %v", result["capabilities"])
	}
}

func TestMCPNotificationGetsNoReply(t *testing.T) {
	s := newMCPServer()
	if resp := s.handleLine([]byte(`{"jsonrpc":"2.0","method":"notifications/initialized"}`)); resp != nil {
		t.Fatalf("notification produced a reply: %+v", resp)
	}
}

func TestMCPToolsList(t *testing.T) {
	s := newMCPServer()
	resp := rpc(t, s, `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)
	result, ok := resp.Result.(map[string]interface{})
	if !ok {
		t.Fatalf("result type %T", resp.Result)
	}
	tools, ok := result["tools"].([]mcpTool)
	if !ok {
		t.Fatalf("tools type %T", result["tools"])
	}
	want := map[string]bool{"version": false, "list_providers": false, "list_services": false, "plan_import": false, "run_import": false}
	for _, tool := range tools {
		if _, known := want[tool.Name]; known {
			want[tool.Name] = true
		}
		if tool.InputSchema == nil {
			t.Errorf("tool %s has no input schema", tool.Name)
		}
	}
	for name, found := range want {
		if !found {
			t.Errorf("tool %s missing from tools/list", name)
		}
	}
	if len(tools) != len(want) {
		t.Errorf("tools/list returned %d tools, want %d", len(tools), len(want))
	}
}

func TestMCPCallVersion(t *testing.T) {
	s := newMCPServer()
	res := toolCall(t, s, "version", `{}`)
	if res.IsError {
		t.Fatalf("version tool errored: %+v", res)
	}
	if !strings.Contains(res.Content[0].Text, version) {
		t.Fatalf("version text = %q, want it to contain %q", res.Content[0].Text, version)
	}
}

func TestMCPCallListServices(t *testing.T) {
	s := newMCPServer()
	res := toolCall(t, s, "list_services", `{"provider":"google"}`)
	if res.IsError {
		t.Fatalf("list_services errored: %+v", res)
	}
	if !strings.Contains(res.Content[0].Text, "networks") {
		t.Fatalf("google services should include networks, got: %.200s", res.Content[0].Text)
	}
}

func TestMCPPlanImportBadProvider(t *testing.T) {
	s := newMCPServer()
	res := toolCall(t, s, "plan_import", `{"provider":"nosuch","services":["networks"]}`)
	if !res.IsError {
		t.Fatalf("expected an error result for a bad provider, got %+v", res)
	}
	if !strings.Contains(res.Content[0].Text, "unknown provider") {
		t.Fatalf("error text = %q", res.Content[0].Text)
	}
}

func TestMCPPlanImportGoogle(t *testing.T) {
	s := newMCPServer()
	res := toolCall(t, s, "plan_import", `{"provider":"google","services":["networks"],"projects":["demo-project"]}`)
	if res.IsError {
		t.Fatalf("plan_import errored: %s", res.Content[0].Text)
	}
	var plan struct {
		Command string   `json:"command"`
		Args    []string `json:"args"`
	}
	if err := json.Unmarshal([]byte(res.Content[0].Text), &plan); err != nil {
		t.Fatalf("plan result is not JSON: %v", err)
	}
	if !strings.HasPrefix(plan.Command, "terraformer import google") {
		t.Fatalf("command = %q", plan.Command)
	}
	if !strings.Contains(plan.Command, "--resources=networks") || !strings.Contains(plan.Command, "--projects=demo-project") {
		t.Fatalf("command missing resources/projects: %q", plan.Command)
	}
}

func TestMCPRunImportRefusesUnconfirmedRealRun(t *testing.T) {
	s := newMCPServer()
	res := toolCall(t, s, "run_import", `{"provider":"google","services":["networks"],"projects":["demo-project"],"dry_run":false}`)
	if !res.IsError {
		t.Fatalf("expected refusal, got %+v", res)
	}
	if !strings.Contains(res.Content[0].Text, "confirm=true") {
		t.Fatalf("refusal should explain confirm=true, got %q", res.Content[0].Text)
	}
}

func TestMCPUnknownMethod(t *testing.T) {
	s := newMCPServer()
	resp := rpc(t, s, `{"jsonrpc":"2.0","id":3,"method":"resources/list"}`)
	if resp.Error == nil {
		t.Fatalf("expected an RPC error, got %+v", resp)
	}
	if resp.Error.Code != -32601 {
		t.Fatalf("error code = %d, want -32601", resp.Error.Code)
	}
}

func TestMCPUnknownTool(t *testing.T) {
	s := newMCPServer()
	resp := rpc(t, s, `{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"nuke","arguments":{}}}`)
	if resp.Error == nil || resp.Error.Code != -32602 {
		t.Fatalf("expected -32602 for unknown tool, got %+v", resp)
	}
}

func TestMCPServeLoopRoundTrip(t *testing.T) {
	s := newMCPServer()
	in := strings.NewReader("{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"initialize\",\"params\":{}}\n" +
		"{\"jsonrpc\":\"2.0\",\"method\":\"notifications/initialized\"}\n" +
		"{\"jsonrpc\":\"2.0\",\"id\":2,\"method\":\"ping\"}\n")
	var out strings.Builder
	if err := s.serve(in, &out); err != nil {
		t.Fatalf("serve: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("expected exactly 2 responses (notification unanswered), got %d: %s", len(lines), out.String())
	}
	var first map[string]interface{}
	if err := json.Unmarshal([]byte(lines[0]), &first); err != nil {
		t.Fatalf("first response is not JSON: %v", err)
	}
	if first["id"].(float64) != 1 {
		t.Fatalf("first response id = %v", first["id"])
	}
}
