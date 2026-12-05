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
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/spf13/cobra"
)

// `terraformer ask` lets an LLM drive the same five tools the MCP
// server exposes, from inside Terraformer itself. The model plans and
// dry-runs freely; two safety gates keep the human in charge:
//
//   - Payload preview: before the first API call, the provider, model,
//     endpoint host and the full system+user payload are printed. On a
//     terminal the command waits for Enter (--yes skips the wait). The
//     API key is sent as a header and never appears in the preview.
//   - Human confirm gate: the model cannot authorize a real import.
//     A run_import call with dry_run=false stops at the terminal and
//     asks the human; only an explicit y/yes dispatches it, with
//     confirm=true injected by this loop, never by the model. No flag
//     bypasses this gate: --yes deliberately does not.

const askSystemPrompt = `You are driving Terraformer, a tool that imports existing cloud infrastructure into Terraform configuration and state, through a fixed set of tools.

Rules:
- When you are unsure what a provider offers, call list_providers or list_services first. Always call plan_import before run_import for the same request, so the exact command is validated before anything runs.
- Prefer dry runs: call run_import with dry_run omitted or true first and report the discovered counts. Only call run_import with dry_run=false after the plan or dry-run result for this request is already in the conversation.
- A human must approve every real import at the terminal. If a run_import result says the human declined, do not retry the real import; offer a dry run or a plan instead.
- You have no access to credentials and must never ask for any: cloud credentials live in the environment of this process. Tool results contain only commands and counts.
- Keep answers short and concrete: what was planned or imported, the counts, and any failure the tools reported.`

type askOptions struct {
	Yes         bool   // skip the payload-preview wait (never the import gate)
	MaxRounds   int    // cap on LLM round trips
	OutputDir   string // default output_dir injected for real imports
	Interactive bool   // stdin is a terminal: wait for Enter at the preview
}

// toolDispatch executes one tool call and returns its text and error
// flag. The production implementation is the MCP server's dispatch.
type toolDispatch func(name string, args json.RawMessage) (string, bool)

// mcpDispatch runs a tool through the same in-process dispatch the MCP
// server uses, so `ask` and `mcp` can never disagree about semantics.
func mcpDispatch(name string, args json.RawMessage) (string, bool) {
	res, rerr := newMCPServer().callTool(name, args)
	if rerr != nil {
		return "error: " + rerr.Message, true
	}
	tr, ok := res.(toolResult)
	if !ok {
		return fmt.Sprintf("%v", res), false
	}
	texts := make([]string, 0, len(tr.Content))
	for _, c := range tr.Content {
		texts = append(texts, c.Text)
	}
	return strings.Join(texts, "\n"), tr.IsError
}

// authorizeRealImport is the human confirm gate. It describes the real
// import the model is asking for and returns true only when the human
// types y or yes. Any other answer, or EOF on a closed stdin, fails
// closed.
func authorizeRealImport(a *mcpImportArgs, outputDir string, in io.Reader, out io.Writer) bool {
	fmt.Fprintf(out, "\nThe model is asking to run a REAL import (this writes files):\n")
	fmt.Fprintf(out, "  provider: %s\n", a.Provider)
	fmt.Fprintf(out, "  services: %s\n", strings.Join(a.Services, ", "))
	if len(a.Projects) > 0 {
		fmt.Fprintf(out, "  projects: %s\n", strings.Join(a.Projects, ", "))
	}
	if a.Region != "" {
		fmt.Fprintf(out, "  region:   %s\n", a.Region)
	}
	if a.ResourceGroup != "" {
		fmt.Fprintf(out, "  resource group: %s\n", a.ResourceGroup)
	}
	dir := a.OutputDir
	if dir == "" {
		dir = outputDir
	}
	fmt.Fprintf(out, "Run this import for real into %s? [y/N] ", dir)
	line, err := bufio.NewReader(in).ReadString('\n')
	if err != nil && line == "" {
		fmt.Fprintf(out, "\nNo answer (input closed): treating that as a no.\n")
		return false
	}
	switch strings.ToLower(strings.TrimSpace(line)) {
	case "y", "yes":
		return true
	}
	return false
}

type askRunner struct {
	client    llmClient
	dispatch  toolDispatch
	authorize func(a *mcpImportArgs) bool
	out       io.Writer
	opts      askOptions
}

func (r *askRunner) run(ctx context.Context, request string) error {
	msgs := []llmMessage{{Role: "user", Text: request}}
	for round := 1; round <= r.opts.MaxRounds; round++ {
		resp, err := r.client.Chat(ctx, msgs)
		if err != nil {
			return err
		}
		if resp.Usage != nil {
			fmt.Fprintf(r.out, "[round %d: %d prompt + %d completion tokens]\n", round, resp.Usage.PromptTokens, resp.Usage.CompletionTokens)
		}
		if len(resp.ToolCalls) == 0 {
			fmt.Fprintln(r.out, resp.Text)
			return nil
		}
		msgs = append(msgs, llmMessage{Role: "assistant", Text: resp.Text, ToolCalls: resp.ToolCalls})
		results := make([]llmToolResult, 0, len(resp.ToolCalls))
		for _, call := range resp.ToolCalls {
			results = append(results, r.executeToolCall(call))
		}
		msgs = append(msgs, llmMessage{Role: "user", ToolResults: results})
	}
	return fmt.Errorf("stopped after %d rounds without a final answer from the model; re-run with a narrower request or a higher --max-rounds", r.opts.MaxRounds)
}

// executeToolCall runs one model-requested tool call, applying the
// human confirm gate to real imports. Tool errors come back as tool
// results so the model can react to them.
func (r *askRunner) executeToolCall(call llmToolCall) llmToolResult {
	fmt.Fprintf(r.out, "tool: %s %s\n", call.Name, oneLine(string(normalizeArgs(call.Args)), 160))
	args := call.Args
	if call.Name == "run_import" {
		if parsed, err := parseImportArgs(call.Args); err == nil && parsed.DryRun != nil && !*parsed.DryRun {
			if !r.authorize(parsed) {
				text := "The human at the terminal declined this real import. Do not retry it; offer a dry run or a plan instead."
				fmt.Fprintf(r.out, "  -> declined by the human; the real import was not run\n")
				return llmToolResult{CallID: call.ID, Name: call.Name, Text: text, IsError: true}
			}
			injected, err := injectRealImportApproval(call.Args, r.opts.OutputDir)
			if err != nil {
				return llmToolResult{CallID: call.ID, Name: call.Name, Text: "error: " + err.Error(), IsError: true}
			}
			args = injected
			fmt.Fprintf(r.out, "  -> approved by the human; running for real\n")
		}
	}
	text, isErr := r.dispatch(call.Name, args)
	outcome := oneLine(text, 160)
	if isErr {
		outcome = "error: " + outcome
	}
	fmt.Fprintf(r.out, "  -> %s\n", outcome)
	return llmToolResult{CallID: call.ID, Name: call.Name, Text: text, IsError: isErr}
}

// injectRealImportApproval returns the tool arguments with confirm set
// to true (by the loop, after the human said yes) and the command's
// output_dir filled in when the model did not supply one.
func injectRealImportApproval(raw json.RawMessage, outputDir string) (json.RawMessage, error) {
	var m map[string]interface{}
	if err := json.Unmarshal(normalizeArgs(raw), &m); err != nil {
		return nil, fmt.Errorf("could not rewrite run_import arguments: %v", err)
	}
	m["confirm"] = true
	if s, _ := m["output_dir"].(string); s == "" {
		m["output_dir"] = outputDir
	}
	return json.Marshal(m)
}

func oneLine(s string, max int) string {
	s = strings.TrimSpace(strings.Join(strings.Fields(s), " "))
	if len(s) > max {
		s = s[:max] + "..."
	}
	return s
}

// buildPayloadPreview renders exactly what is about to be sent: the
// provider, model, endpoint host and the client's real first-request
// body. The API key is a header at send time and is never part of the
// body, so it cannot appear here.
func buildPayloadPreview(cfg llmConfig, client llmClient, request string) (string, error) {
	body, err := client.requestPayload([]llmMessage{{Role: "user", Text: request}})
	if err != nil {
		return "", err
	}
	var b strings.Builder
	b.WriteString("About to ask the LLM to drive Terraformer.\n")
	fmt.Fprintf(&b, "  provider: %s\n  model:    %s\n  endpoint: %s\n\nPayload:\n", cfg.Provider, cfg.Model, cfg.endpointHost())
	b.Write(body)
	b.WriteString("\n")
	return b.String(), nil
}

// waitForEnter blocks until a line arrives; EOF with no input is an
// error so a closed stdin aborts instead of sending.
func waitForEnter(in io.Reader) error {
	line, err := bufio.NewReader(in).ReadString('\n')
	if err != nil && line == "" {
		return err
	}
	return nil
}

func runAsk(ctx context.Context, request string, opts askOptions, in io.Reader, out io.Writer, getenv func(string) string) error {
	cfg, err := resolveLLMConfig(getenv)
	if err != nil {
		return err
	}
	client := newLLMClient(cfg, askSystemPrompt, llmToolDefs())

	preview, err := buildPayloadPreview(cfg, client, request)
	if err != nil {
		return err
	}
	// One buffered reader for both the preview wait and the import
	// gate, so an answer typed ahead is never swallowed by a buffer.
	shared := bufio.NewReader(in)
	fmt.Fprint(out, preview)
	if opts.Interactive && !opts.Yes {
		fmt.Fprint(out, "Press Enter to send this to the LLM (Ctrl-C aborts): ")
		if err := waitForEnter(shared); err != nil {
			return fmt.Errorf("aborted before sending anything to the LLM")
		}
	}

	runner := &askRunner{
		client:   client,
		dispatch: mcpDispatch,
		out:      out,
		opts:     opts,
	}
	runner.authorize = func(a *mcpImportArgs) bool {
		return authorizeRealImport(a, opts.OutputDir, shared, out)
	}
	return runner.run(ctx, request)
}

func stdinIsTerminal() bool {
	fi, err := os.Stdin.Stat()
	return err == nil && fi.Mode()&os.ModeCharDevice != 0
}

func newAskCmd() *cobra.Command {
	opts := askOptions{}
	cmd := &cobra.Command{
		Use:   "ask [request...]",
		Short: "Ask an LLM to plan and run an import through Terraformer's tools",
		Long: `Describe an import in plain language and let an LLM drive the
same tools the MCP server exposes: it lists providers and services,
plans the exact command, dry-runs it, and only runs a real import
after you approve it at the terminal.

The LLM is configured through the environment only (never a flag):
TERRAFORMER_LLM_PROVIDER (openai, anthropic, ollama or
openai-compatible), TERRAFORMER_LLM_MODEL, TERRAFORMER_LLM_BASE_URL,
and the provider key, OPENAI_API_KEY or ANTHROPIC_API_KEY. Before the
first API call the full payload is printed for review.`,
		SilenceUsage: true,
		Args:         cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			opts.Interactive = stdinIsTerminal()
			return runAsk(cmd.Context(), strings.Join(args, " "), opts, os.Stdin, os.Stdout, os.Getenv)
		},
	}
	cmd.Flags().BoolVar(&opts.Yes, "yes", false, "skip the payload-preview wait (never skips the real-import confirmation)")
	cmd.Flags().IntVar(&opts.MaxRounds, "max-rounds", 8, "maximum LLM round trips before giving up")
	cmd.Flags().StringVar(&opts.OutputDir, "output-dir", "./generated", "directory a real import writes into")
	return cmd
}
