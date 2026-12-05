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
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"os"
	"regexp"
	"strconv"
	"strings"

	"github.com/spf13/cobra"
)

// `terraformer mcp` runs Terraformer as a Model Context Protocol server
// on stdio, so an LLM client can discover providers and services, plan
// an import command, and (behind an explicit dry-run/confirm safety
// model) run imports through the same code path as `terraformer import`.
//
// The transport is newline-delimited JSON-RPC 2.0 implemented with the
// standard library only. stdout carries protocol messages and nothing
// else: all diagnostics go to stderr.

const mcpProtocolVersion = "2024-11-05"

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Result  interface{}     `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type mcpServer struct {
	log *log.Logger
}

func newMCPServer() *mcpServer {
	return &mcpServer{log: log.New(os.Stderr, "terraformer-mcp: ", log.LstdFlags)}
}

// serve runs the stdio loop until EOF on in.
func (s *mcpServer) serve(in io.Reader, out io.Writer) error {
	scanner := bufio.NewScanner(in)
	scanner.Buffer(make([]byte, 0, 64*1024), 10*1024*1024)
	enc := json.NewEncoder(out)
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		resp := s.handleLine(line)
		if resp == nil {
			continue // notification: no reply
		}
		if err := enc.Encode(resp); err != nil {
			return err
		}
	}
	return scanner.Err()
}

// handleLine processes one JSON-RPC message. It returns nil when the
// message is a notification (no id) and must not be answered.
func (s *mcpServer) handleLine(line []byte) *rpcResponse {
	var req rpcRequest
	if err := json.Unmarshal(line, &req); err != nil {
		return &rpcResponse{JSONRPC: "2.0", Error: &rpcError{Code: -32700, Message: "parse error: " + err.Error()}}
	}
	if len(req.ID) == 0 {
		// Notification (e.g. notifications/initialized): never answered.
		return nil
	}
	result, rerr := s.dispatch(req.Method, req.Params)
	resp := &rpcResponse{JSONRPC: "2.0", ID: req.ID}
	if rerr != nil {
		resp.Error = rerr
	} else {
		resp.Result = result
	}
	return resp
}

func (s *mcpServer) dispatch(method string, params json.RawMessage) (interface{}, *rpcError) {
	switch method {
	case "initialize":
		return map[string]interface{}{
			"protocolVersion": mcpProtocolVersion,
			"capabilities":    map[string]interface{}{"tools": map[string]interface{}{}},
			"serverInfo":      map[string]interface{}{"name": "terraformer", "version": version},
		}, nil
	case "ping":
		return map[string]interface{}{}, nil
	case "tools/list":
		return map[string]interface{}{"tools": mcpTools()}, nil
	case "tools/call":
		var call struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(params, &call); err != nil || call.Name == "" {
			return nil, &rpcError{Code: -32602, Message: "tools/call needs params.name"}
		}
		return s.callTool(call.Name, call.Arguments)
	default:
		return nil, &rpcError{Code: -32601, Message: "method not found: " + method}
	}
}

// --- tool definitions ---------------------------------------------------

type mcpTool struct {
	Name        string      `json:"name"`
	Description string      `json:"description"`
	InputSchema interface{} `json:"inputSchema"`
}

func schema(props map[string]interface{}, required ...string) map[string]interface{} {
	if props == nil {
		props = map[string]interface{}{}
	}
	s := map[string]interface{}{
		"type":                 "object",
		"properties":           props,
		"additionalProperties": false,
	}
	if len(required) > 0 {
		s["required"] = required
	}
	return s
}

func strProp(desc string) map[string]interface{} {
	return map[string]interface{}{"type": "string", "description": desc}
}

func strListProp(desc string) map[string]interface{} {
	return map[string]interface{}{"type": "array", "items": map[string]interface{}{"type": "string"}, "description": desc}
}

func importArgProps() map[string]interface{} {
	return map[string]interface{}{
		"provider":       strProp("provider name, e.g. google, aws, azure, vault, grafana"),
		"services":       strListProp("services to import, or [\"*\"] for all of the provider's services"),
		"region":         strProp("region for regional providers (google/aws); google defaults to global"),
		"projects":       strListProp("google: project IDs (required for google)"),
		"resource_group": strProp("azure: resource group, or * for all (required for azure)"),
		"profile":        strProp("aws: profile name (default: default)"),
		"address":        strProp("vault: server address"),
		"backend":        strProp("where state should live after import: local (default), hcp, gcs, s3, http"),
		"backend_org":    strProp("hcp: HCP Terraform organization"),
		"backend_bucket": strProp("gcs/s3: bucket that will hold state"),
		"backend_region": strProp("s3: bucket region"),
	}
}

func mcpTools() []mcpTool {
	runProps := importArgProps()
	runProps["dry_run"] = map[string]interface{}{"type": "boolean", "description": "preview only, writes nothing (default true)"}
	runProps["confirm"] = map[string]interface{}{"type": "boolean", "description": "must be true to allow a real (non-dry-run) import"}
	runProps["output_dir"] = strProp("directory the real import writes into (required when dry_run is false)")
	return []mcpTool{
		{
			Name:        "version",
			Description: "Return the Terraformer version string.",
			InputSchema: schema(nil),
		},
		{
			Name:        "list_providers",
			Description: "List the providers this Terraformer binary can import from.",
			InputSchema: schema(nil),
		},
		{
			Name:        "list_services",
			Description: "List the importable services for one provider (the same list the wizard shows).",
			InputSchema: schema(map[string]interface{}{"provider": strProp("provider name")}, "provider"),
		},
		{
			Name:        "plan_import",
			Description: "Validate an import request and return the exact `terraformer import ...` command line that would run. Executes nothing.",
			InputSchema: schema(importArgProps(), "provider", "services"),
		},
		{
			Name:        "run_import",
			Description: "Run an import through Terraformer's own import machinery. Defaults to a dry run that writes nothing; a real import additionally requires confirm=true and an output_dir, and writes only inside that directory.",
			InputSchema: schema(runProps, "provider", "services"),
		},
	}
}

// --- tool results -------------------------------------------------------

type toolResult struct {
	Content []toolContent `json:"content"`
	IsError bool          `json:"isError,omitempty"`
}

type toolContent struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

func textResult(text string) toolResult {
	return toolResult{Content: []toolContent{{Type: "text", Text: text}}}
}

func errorResult(format string, a ...interface{}) toolResult {
	return toolResult{Content: []toolContent{{Type: "text", Text: fmt.Sprintf(format, a...)}}, IsError: true}
}

func jsonResult(v interface{}) toolResult {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return errorResult("could not encode result: %v", err)
	}
	return textResult(string(b))
}

func (s *mcpServer) callTool(name string, rawArgs json.RawMessage) (interface{}, *rpcError) {
	switch name {
	case "version":
		return textResult("Terraformer " + version), nil
	case "list_providers":
		return textResult(strings.Join(wizardProviderNames(), "\n")), nil
	case "list_services":
		var a struct {
			Provider string `json:"provider"`
		}
		if err := json.Unmarshal(rawArgs, &a); err != nil || a.Provider == "" {
			return errorResult("list_services needs a \"provider\" argument"), nil
		}
		if _, ok := wizardProviders()[a.Provider]; !ok {
			return errorResult("unknown provider %q. Providers: %s", a.Provider, strings.Join(wizardProviderNames(), ", ")), nil
		}
		services := servicesFor(a.Provider)
		if len(services) == 0 {
			return textResult(a.Provider + " builds its service list from the live target, so it cannot be enumerated offline."), nil
		}
		return textResult(strings.Join(services, "\n")), nil
	case "plan_import":
		args, err := parseImportArgs(rawArgs)
		if err != nil {
			return errorResult("%v", err), nil
		}
		cfg, err := args.config()
		if err != nil {
			return errorResult("%v", err), nil
		}
		return planResult(cfg), nil
	case "run_import":
		args, err := parseImportArgs(rawArgs)
		if err != nil {
			return errorResult("%v", err), nil
		}
		return s.runImport(args), nil
	default:
		return nil, &rpcError{Code: -32602, Message: "unknown tool: " + name}
	}
}

// --- import arguments ---------------------------------------------------

type mcpImportArgs struct {
	Provider      string   `json:"provider"`
	Services      []string `json:"services"`
	Region        string   `json:"region"`
	Projects      []string `json:"projects"`
	ResourceGroup string   `json:"resource_group"`
	Profile       string   `json:"profile"`
	Address       string   `json:"address"`
	Backend       string   `json:"backend"`
	BackendOrg    string   `json:"backend_org"`
	BackendBucket string   `json:"backend_bucket"`
	BackendRegion string   `json:"backend_region"`
	DryRun        *bool    `json:"dry_run"`
	Confirm       bool     `json:"confirm"`
	OutputDir     string   `json:"output_dir"`
}

func parseImportArgs(raw json.RawMessage) (*mcpImportArgs, error) {
	var a mcpImportArgs
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &a); err != nil {
			return nil, fmt.Errorf("invalid arguments: %v", err)
		}
	}
	if a.Provider == "" {
		return nil, fmt.Errorf("missing required argument \"provider\"")
	}
	if len(a.Services) == 0 {
		return nil, fmt.Errorf("missing required argument \"services\"")
	}
	return &a, nil
}

// config builds (and validates) the wizardConfig for these arguments.
func (a *mcpImportArgs) config() (wizardConfig, error) {
	backend := backendConfig{Kind: a.Backend}
	if backend.Kind == "" {
		backend.Kind = "local"
	}
	backend.Organization = a.BackendOrg
	backend.GCSBucket = a.BackendBucket
	backend.S3Bucket = a.BackendBucket
	backend.S3Region = a.BackendRegion
	cfg := wizardConfig{
		Provider:      a.Provider,
		Resources:     a.Services,
		Projects:      a.Projects,
		Profile:       a.Profile,
		ResourceGroup: a.ResourceGroup,
		VaultAddress:  a.Address,
		PathOutput:    DefaultPathOutput,
		Connect:       true,
		Backend:       backend,
	}
	if a.Region != "" {
		cfg.Regions = []string{a.Region}
	}
	applyFlagDefaults(&cfg)
	if err := cfg.Validate(); err != nil {
		return cfg, err
	}
	return cfg, nil
}

func planResult(cfg wizardConfig) toolResult {
	res := map[string]interface{}{
		"command": cfg.ShellCommand(),
		"args":    cfg.Args(),
	}
	if env := cfg.RequiredEnv(); len(env) > 0 {
		names := make([]string, 0, len(env))
		for _, h := range env {
			names = append(names, h.Name)
		}
		res["required_env"] = names
	}
	if lines := cfg.BackendScriptLines(); len(lines) > 0 {
		res["backend_script_lines"] = lines
		res["note"] = "The import itself writes local state; run these script lines afterwards to migrate it to the chosen backend."
	}
	return jsonResult(res)
}

// --- running imports ----------------------------------------------------

// executeImport drives the regular cobra command tree in-process (the
// same path the wizard's "run it" takes), capturing everything the
// import writes to stdout (the dry-run summary is fmt.Print'ed there)
// and to the standard logger (the end-of-run report summary), so the
// MCP protocol stream stays clean.
func executeImport(cfg wizardConfig, dryRun bool) (string, error) {
	args := cfg.Args()
	if dryRun {
		args = append(args, "--dry-run")
	}

	var logBuf bytes.Buffer
	oldLogOut := log.Writer()
	log.SetOutput(io.MultiWriter(os.Stderr, &logBuf))
	defer log.SetOutput(oldLogOut)

	oldStdout := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		return "", err
	}
	os.Stdout = w
	outCh := make(chan string, 1)
	go func() {
		b, _ := io.ReadAll(r)
		outCh <- string(b)
	}()

	root := NewCmdRoot()
	root.SetArgs(args)
	var cobraBuf bytes.Buffer
	root.SetOut(&cobraBuf)
	root.SetErr(&cobraBuf)
	execErr := root.Execute()

	_ = w.Close()
	os.Stdout = oldStdout
	stdout := <-outCh
	_ = r.Close()

	return stdout + cobraBuf.String() + logBuf.String(), execErr
}

var (
	dryTotalRe     = regexp.MustCompile(`Total: (\d+) resource\(s\) would be imported`)
	dryFailuresRe  = regexp.MustCompile(`(\d+) failure\(s\) during discovery`)
	summaryRe      = regexp.MustCompile(`import summary: (\d+) resource\(s\) imported, (\d+) failure\(s\)`)
	accountingRe   = regexp.MustCompile(`accounting: (\d+) discovered = (\d+) imported`)
	summaryLineCut = 6000
)

func atoi(m []string, i int) int {
	if len(m) <= i {
		return 0
	}
	n, _ := strconv.Atoi(m[i])
	return n
}

func trimDetail(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > summaryLineCut {
		s = s[:summaryLineCut] + "\n... (truncated)"
	}
	return s
}

func (s *mcpServer) runImport(a *mcpImportArgs) toolResult {
	dryRun := true
	if a.DryRun != nil {
		dryRun = *a.DryRun
	}
	cfg, err := a.config()
	if err != nil {
		return errorResult("%v", err)
	}

	if dryRun {
		out, execErr := executeImport(cfg, true)
		res := map[string]interface{}{"dry_run": true}
		if m := dryTotalRe.FindStringSubmatch(out); m != nil {
			res["discovered"] = atoi(m, 1)
			res["would_import"] = atoi(m, 1)
		}
		res["failed"] = atoi(dryFailuresRe.FindStringSubmatch(out), 1)
		res["detail"] = trimDetail(out)
		if execErr != nil {
			res["error"] = execErr.Error()
			return jsonResult(res)
		}
		return jsonResult(res)
	}

	// Real import: two explicit opt-ins, and a bounded output directory.
	if !a.Confirm {
		return errorResult("refusing to run a real import: pass confirm=true (or leave dry_run at its default of true to preview first)")
	}
	if a.OutputDir == "" {
		return errorResult("refusing to run a real import without an output_dir: the import writes only inside that directory")
	}
	cfg.PathOutput = a.OutputDir
	out, execErr := executeImport(cfg, false)
	res := map[string]interface{}{
		"dry_run":    false,
		"output_dir": a.OutputDir,
	}
	imported := atoi(summaryRe.FindStringSubmatch(out), 1)
	failed := atoi(summaryRe.FindStringSubmatch(out), 2)
	discovered := atoi(accountingRe.FindStringSubmatch(out), 1)
	if discovered == 0 {
		discovered = imported + failed
	}
	res["discovered"] = discovered
	res["imported"] = imported
	res["failed"] = failed
	res["detail"] = trimDetail(out)
	if !cfg.Backend.IsLocal() {
		res["warning"] = "run_import does not migrate state to the " + cfg.Backend.Kind + " backend; the state is local under output_dir. Use plan_import's backend script lines to migrate it."
	}
	if execErr != nil {
		res["error"] = execErr.Error()
	}
	return jsonResult(res)
}

func newMCPCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "mcp",
		Short: "Run as an MCP server (stdio) so LLM clients can plan and run imports",
		Long: `Serve the Model Context Protocol on stdin/stdout.

Tools: version, list_providers, list_services, plan_import and
run_import. run_import defaults to a dry run that writes nothing; a
real import needs confirm=true and an output_dir. All logging goes to
stderr; stdout carries only protocol messages.`,
		SilenceUsage: true,
		Args:         cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return newMCPServer().serve(os.Stdin, os.Stdout)
		},
	}
}
