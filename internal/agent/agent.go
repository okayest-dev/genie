// Package agent runs the harness's agent loop: send the prompt, stream the
// reply, and when the model requests tool calls, execute them serially and
// feed results back until the model stops calling tools.
package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"

	"github.com/okayest-dev/genie/internal/ledger"
	"github.com/okayest-dev/genie/internal/llm"
	"github.com/okayest-dev/genie/internal/permissions"
	"github.com/okayest-dev/genie/internal/session"
	"github.com/okayest-dev/genie/internal/tools"
)

// continuationPreamble is the pinned user message sent on a continuation
// request. It must explicitly address repeat/restate/apologise failure modes
// to keep the verbatim splice clean (decision 11).
const continuationPreamble = `Your previous reply was cut off by the output token limit at the exact point below. Continue from that point. Do not repeat any text already written, do not restate or summarise what came before, and do not add a preamble. Begin immediately with the next characters.`

// Option configures a RunTurn call.
type Option func(*turnOptions)

type turnOptions struct {
	agentName         string
	hooks             Hooks
	gate              *permissions.Gate
	toolFrame         io.Writer
	autoContinue      bool
	maxContinuations  int
	maxOutputTokens   int
	forceCompact      bool
}

// WithAgentName attaches an agent name to the user message in the session log.
func WithAgentName(name string) Option {
	return func(o *turnOptions) { o.agentName = name }
}

// WithToolFrame routes the ── name args ── framing lines through w instead of
// errOut. Callers pass a role-styled writer so the tool frame renders through
// its theme role; nil (the default) keeps framing on errOut, unchanged.
func WithToolFrame(w io.Writer) Option {
	return func(o *turnOptions) { o.toolFrame = w }
}

// WithPermissions attaches the deny-point escalation gate. Nil disables it
// (every tool call runs ungated).
func WithPermissions(g *permissions.Gate) Option {
	return func(o *turnOptions) { o.gate = g }
}

// WithHooks attaches the lifecycle-hooks seam (a LifecycleSeam in the plugin
// package). Nil disables it.
func WithHooks(h Hooks) Option {
	return func(o *turnOptions) { o.hooks = h }
}

// WithAutoContinue enables automatic continuation on FinishLength with the
// given max continuations (additional attempts).
func WithAutoContinue(maxContinuations int) Option {
	return func(o *turnOptions) { o.autoContinue = true; o.maxContinuations = maxContinuations }
}

// WithMaxOutputTokens sets the per-request output token cap (0 = wire default).
func WithMaxOutputTokens(n int) Option {
	return func(o *turnOptions) { o.maxOutputTokens = n }
}

// WithForceCompact forces compaction on the next request.
func WithForceCompact() Option {
	return func(o *turnOptions) { o.forceCompact = true }
}

// Hooks is the lifecycle-hooks seam interface the agent loop invokes around a
// turn. It mirrors the og-cbu.3 event model: all five events are synchronous
// and fire inside RunTurn. The interface leaves the agent package plugin-free;
// the plugin package implements it (LifecycleSeam), wired once in main.go.
//
// Contract: non-fatal hook failures never surface here — the implementation
// degrades (skips the hook, keeps prior contributions). A method returns a
// non-nil error only for a plugin-declared fatal escalation, which aborts the
// turn (the session survives; the harness returns to the REPL).
type Hooks interface {
	// RequestBuilt rewrites the fully-assembled request once per turn, before
	// the first Stream call. The rewritten request is what gets sent.
	RequestBuilt(ctx context.Context, req llm.Request) (llm.Request, error)

	// ToolBefore runs before a tool executes: it may rewrite the arguments JSON
	// and may suppress the call. Suppress short-circuits the chain — the call is
	// dead and the harness moves to the next tool call.
	ToolBefore(ctx context.Context, name, id, args string) (argsOut string, suppress bool, err error)

	// ToolAfter runs after a tool call completes (including failures; errText is
	// a field, per og-cbu.3). It may rewrite the result text.
	ToolAfter(ctx context.Context, name, id, args, result, errText string) (resultOut string, err error)

	// ResponseReady observes/rewrites each streaming text delta; the call with
	// final=true is the last of the stream and carries the finish reason and
	// usage the turn ended with.
	ResponseReady(ctx context.Context, chunk string, final bool, finish llm.FinishReason, usage llm.Usage) (chunkOut string, err error)

	// TurnError observes a hard Go-error turn exit (stream-open, mid-stream
	// EventError, session/append failure). observe-only; fires exactly once at the
	// failing exit.
	TurnError(ctx context.Context, errText, phase, partial string) error
}

// FatalHookError is the error a Hooks method returns when a plugin declared the
// event fatal (turn-scoped abort). It names the plugin and event responsible and
// wraps the underlying error that triggered the turn exit, so the root cause is
// never masked (e.g. a fatal turn_error preserves the original stream/append
// failure when it aborts the turn).
type FatalHookError struct {
	Plugin string
	Event  string

	// Cause is the underlying error the turn was exiting with, when the fatal
	// declaration happened on a failing exit (turn_error). It may be nil for a
	// fatal declared mid-turn (e.g. request_built, tool_before).
	Cause error
}

func (e *FatalHookError) Error() string {
	return fmt.Sprintf("lifecycle hook %s (plugin %q) declared fatal", e.Event, e.Plugin)
}

func (e *FatalHookError) Unwrap() error { return e.Cause }

// NewFatalHookError builds a FatalHookError with the given cause.
func NewFatalHookError(plugin, event string, cause error) *FatalHookError {
	return &FatalHookError{Plugin: plugin, Event: event, Cause: cause}
}

// RunTurn runs the agent loop against c: build the canonical conversation for
// the current turn, stream the reply, and when the model returns tool calls,
// execute them serially and feed results back. instruction is the assembled
// agent instruction. out receives text deltas; errOut
// receives tool framing headers. If sess is non-nil, the conversation is
// receives tool framing headers. If sess is non-nil, the conversation is
// persisted. If registry is nil, no tools are sent and tool calls are not
// processed. If ldg is non-nil, file mutations are captured in the change
// ledger. cwd is the working directory for resolving relative file paths.
// Prior-turn history is not threaded here: the client wrapping c owns history
// injection from the session. opts configures optional behaviour (e.g.
// WithAgentName for session logging).
// Returns the provider-reported usage for the completed turn and any error.
func RunTurn(ctx context.Context, c llm.Client, model, instruction, prompt string, out, errOut io.Writer, sess *session.Session, registry *tools.Registry, ldg *ledger.Ledger, cwd string, opts ...Option) (usage llm.Usage, err error) {
	var to turnOptions
	for _, o := range opts {
		o(&to)
	}
	var reply strings.Builder
	// turn_error fires exactly once on any hard Go-error exit, with the reply
	// text accumulated before the failure. All other lifecycle hooks fire inline
	// at their natural loop position.
	defer func() {
		if err != nil && to.hooks != nil {
			if herr := to.hooks.TurnError(ctx, err.Error(), "turn", reply.String()); herr != nil {
				err = herr
			}
		}
	}()
	messages := []llm.Message{
		{Role: llm.RoleSystem, Content: instruction},
		{Role: llm.RoleUser, Content: prompt},
	}

	// Persist the system and user messages to the transcript.
	if sess != nil {
		for _, msg := range messages {
			// Attach agent name metadata to the user message.
			if to.agentName != "" && msg.Role == llm.RoleUser {
				if err := sess.AppendWithMeta(msg, map[string]string{"agent": to.agentName}); err != nil {
					return llm.Usage{}, err
				}
				continue
			}
			if err := sess.Append(msg); err != nil {
				return llm.Usage{}, err
			}
		}
	}

	slog.Info("turn started", "model", model, "prompt_length", len(prompt))

	// Build the request with tools if available.
	req := llm.Request{
		Model:    model,
		Messages: messages,
	}
	if registry != nil {
		req.Tools = registry.ToolDefs()
	}

	// request_built: the pack slot — rewrite the fully-assembled request once
	// per turn before anything is streamed. A non-nil error is a fatal abort.
	if to.hooks != nil {
		var herr error
		req, herr = to.hooks.RequestBuilt(ctx, req)
		if herr != nil {
			return llm.Usage{}, herr
		}
	}

	// Track whether we've retried without tools to avoid infinite loops.
	retriedNoTools := false
	// Track context-overflow retries to avoid infinite loops.
	retriedOverflow := false
	// Track continuation attempts for auto-continue on FinishLength.
	continuationAttempts := 0
	// partial holds the truncated reply during continuation; reset per attempt.
	var partial string

	for {
		// Inject transient messages (e.g. continuation preamble) for this request.
		if len(req.TransientMessages) > 0 {
			req.Messages = append(req.Messages, req.TransientMessages...)
			req.TransientMessages = nil
		}
		stream, err := c.Stream(ctx, req)
		if err != nil {
			// Check for invalid_request on tools array — retry without tools.
			if !retriedNoTools && registry != nil {
				var pe *llm.ProviderError
				if errors.As(err, &pe) && pe.Kind == llm.KindInvalidRequest {
					slog.Info("provider rejected tools, retrying without", "error", pe.Message)
					req.Tools = nil
					retriedNoTools = true
					if reply.Len() > 0 && sess != nil {
						if err := sess.Append(llm.Message{
							Role:    llm.RoleAssistant,
							Content: reply.String(),
						}); err != nil {
							return llm.Usage{}, err
						}
					}
					reply.Reset()
					continue
				}
			}
			// Check for context overflow — compact and retry once before any output.
			if !retriedOverflow && reply.Len() == 0 {
				var pe *llm.ProviderError
				if errors.As(err, &pe) && pe.Kind == llm.KindContextOverflow {
					retriedOverflow = true
					slog.Info("context overflow before output, compacting and retrying", "error", pe.Message)
					// The ContextManager will re-run compaction on the retry.
					continue
				}
			}
			return llm.Usage{}, err
		}

		var usage llm.Usage
		var finishReason llm.FinishReason
		var toolCalls []llm.ToolCall
		var delta strings.Builder
		for ev := range stream {
			switch ev.Kind {
			case llm.EventText:
				chunk := ev.Text
				if to.hooks != nil {
					var herr error
					chunk, herr = to.hooks.ResponseReady(ctx, ev.Text, false, "", llm.Usage{})
					if herr != nil {
						return llm.Usage{}, herr
					}
				}
				if _, err := io.WriteString(out, chunk); err != nil {
					return llm.Usage{}, err
				}
				reply.WriteString(chunk)
				delta.WriteString(chunk)
			case llm.EventFinish:
				finishReason = ev.End
			case llm.EventUsage:
				usage = ev.Usage
			case llm.EventToolCall:
				toolCalls = ev.ToolCalls
			case llm.EventError:
				return llm.Usage{}, ev.Err
			}
		}

		// Text-only reply: recognise tool invocations the model expressed as
		// fenced code blocks (```bash``` ...), the fallback for wires that
		// cannot do native tool calling. Only the current iteration's text is
		// scanned so a prior iteration's already-executed block is never re-run.
		if len(toolCalls) == 0 && registry != nil {
			if fenceCalls := parseFencedToolCalls(delta.String(), registry); len(fenceCalls) > 0 {
				slog.Info("fenced tool calls recognised", "count", len(fenceCalls))
				toolCalls = fenceCalls
				finishReason = llm.FinishToolCalls
			}
		}

		// If we got a text reply, print the trailing newline and persist.
		if reply.Len() > 0 {
			if _, err := io.WriteString(out, "\n"); err != nil {
				return llm.Usage{}, err
			}
		}

		// Persist the assistant's reply to the transcript and add it to the
		// request messages so the model sees its own prior response on the next
		// iteration.
		var assistantMsg llm.Message
		var content string
		if reply.Len() > 0 || partial != "" {
			// Verbatim splice: merge partial (from continuation) with current reply.
			content = partial + reply.String()
			assistantMsg = llm.Message{
				Role:    llm.RoleAssistant,
				Content: content,
			}
			if len(toolCalls) > 0 {
				assistantMsg.ToolCalls = toolCalls
			}
			// Only append to session if this is the final iteration (no continuation).
			// For continuations, we add to req.Messages but defer session append until turn ends.
			isContinuation := finishReason == llm.FinishLength && to.autoContinue && continuationAttempts < to.maxContinuations
			if !isContinuation && sess != nil {
				if err := sess.Append(assistantMsg); err != nil {
					return llm.Usage{}, err
				}
			}
			// Clear partial after successful splice.
			partial = ""
		} else if len(toolCalls) > 0 {
			assistantMsg = llm.Message{
				Role:      llm.RoleAssistant,
				ToolCalls: toolCalls,
			}
			if sess != nil {
				if err := sess.Append(assistantMsg); err != nil {
					return llm.Usage{}, err
				}
			}
		}
		if assistantMsg.Role != "" {
			req.Messages = append(req.Messages, assistantMsg)
		}

		// No tool calls — turn is complete.
		if len(toolCalls) == 0 {
			// If the model was cut off due to max completion tokens and auto-continue
			// is enabled, retry with a continuation prompt instead of ending the
			// session silently. Suppress fenced tool calls on a length-end.
			if finishReason == llm.FinishLength && to.autoContinue && continuationAttempts < to.maxContinuations {
				continuationAttempts++
				slog.Info("turn truncated by max tokens, requesting continuation",
					"attempt", continuationAttempts,
					"max_continuations", to.maxContinuations,
					"completion_tokens", usage.CompletionTokens,
				)
				// Surface a clear message to the user about the truncation.
				if errOut != nil {
					fmt.Fprintf(errOut, "⚠ Response truncated (max tokens reached). Continuation attempt %d/%d...\n", continuationAttempts, to.maxContinuations)
				}
				// Save the accumulated reply for verbatim splice on success.
				partial = content
				// Move the partial assistant response to transient messages so it
				// survives context-manager history injection (which replaces req.Messages).
				if len(req.Messages) > 0 {
					lastMsg := req.Messages[len(req.Messages)-1]
					if lastMsg.Role == llm.RoleAssistant && lastMsg.Content == partial {
						req.Messages = req.Messages[:len(req.Messages)-1]
						req.TransientMessages = append(req.TransientMessages, lastMsg)
					}
				}
				// Add the continuation preamble as a transient user message.
				req.TransientMessages = append(req.TransientMessages, llm.Message{Role: llm.RoleUser, Content: continuationPreamble})
				// Force compaction on the continuation request to free headroom.
				req.ForceCompact = true
				// Disable tools for the continuation request (decision 2).
				req.Tools = nil
				// Reset reply for the continuation response.
				reply.Reset()
				continue
			}

			// Give-up: auto-continue disabled or attempts exhausted.
			// Persist the partial verbatim with no marker (decision 10).
			if finishReason == llm.FinishLength && partial != "" {
				slog.Info("auto-continue give-up, persisting partial reply",
					"attempts", continuationAttempts,
					"max_continuations", to.maxContinuations,
				)
				if errOut != nil {
					fmt.Fprintf(errOut, "⚠ Response truncated (max tokens reached). Auto-continue exhausted after %d attempt(s).\n", continuationAttempts)
				}
				// Persist the partial as the final assistant message.
				if partial != "" {
					assistantMsg := llm.Message{
						Role:    llm.RoleAssistant,
						Content: partial,
					}
					if sess != nil {
						if err := sess.Append(assistantMsg); err != nil {
							return llm.Usage{}, err
						}
					}
				}
			}

			// response_ready final release: exposes the finish reason + usage the
			// turn ended with, so plugins can alert/log the turn-end summary.
			if to.hooks != nil {
				if _, herr := to.hooks.ResponseReady(ctx, "", true, finishReason, usage); herr != nil {
					return llm.Usage{}, herr
				}
			}
			slog.Info("turn completed",
				"finish_reason", string(finishReason),
				"prompt_tokens", usage.PromptTokens,
				"completion_tokens", usage.CompletionTokens,
				"total_tokens", usage.TotalTokens,
			)
			return usage, nil
		}

		// Execute tool calls serially and feed results back.
		slog.Info("tool calls received", "count", len(toolCalls))
		for _, tc := range toolCalls {
			// Frame the tool run on stderr. The frame goes through the
			// tool-frame writer when one is wired (a role-styled writer); the
			// tool's result bytes below always go to errOut untouched — they
			// feed the model and are never themed (og-2s0).
			frame := errOut
			if to.toolFrame != nil {
				frame = to.toolFrame
			}
			if frame != nil {
				fmt.Fprintf(frame, "── %s %s ──\n", tc.Name, truncateArgs(tc.Arguments, 120))
			}

			args := tc.Arguments

			// tool_before: guardrail slot — a hook may rewrite the arguments and/or
			// suppress the call. Suppress short-circuits the chain: the call is dead,
			// and a well-formed tool message keeps the conversation sound (a bare
			// unanswered tool call would otherwise loop).
			if to.hooks != nil {
				var suppress bool
				var herr error
				args, suppress, herr = to.hooks.ToolBefore(ctx, tc.Name, tc.ID, tc.Arguments)
				if herr != nil {
					return llm.Usage{}, herr
				}
				if suppress {
					toolMsg := llm.Message{
						Role:       llm.RoleTool,
						Content:    "Tool call suppressed by lifecycle hook.",
						ToolCallID: tc.ID,
					}
					req.Messages = append(req.Messages, toolMsg)
					if sess != nil {
						if err := sess.Append(toolMsg); err != nil {
							return llm.Usage{}, err
						}
					}
					continue
				}
			}

			var result string
			var execErr error
			var prelude string

			if registry == nil {
				execErr = fmt.Errorf("no tools registered")
			} else {
				tool, ok := registry.Get(tc.Name)
				if !ok {
					// Check if it's disabled or just unknown.
					if registry.IsDisabled(tc.Name) {
						execErr = tools.DisabledError(tc.Name)
					} else {
						execErr = fmt.Errorf("unknown tool '%s'", tc.Name)
					}
				} else {
					// Validate arguments before execution.
					if err := tools.ValidateArgs(json.RawMessage(args), tool.Parameters()); err != nil {
						execErr = fmt.Errorf("invalid arguments for %s: %v", tc.Name, err)
					} else {
						// Deny-point escalation gate: negotiate any uncovered
						// permission axes before the tool runs. A rejected call
						// never reaches the tool.
						allowed := true
						var decision permissions.Decision
						if to.gate != nil {
							if p, ok := tool.(tools.Permissioned); ok {
								d, gerr := to.gate.Check(ctx, tc.ID, p, json.RawMessage(args))
								if gerr != nil {
									execErr = gerr
									allowed = false
								} else if !d.Allow {
									result = d.Denied
									allowed = false
								} else {
									decision = d
									prelude = d.Granted
								}
							}
						}
						if allowed {
							// Snapshot pre-mutation content for write/edit tools.
							if ldg != nil && (tc.Name == "write" || tc.Name == "edit") {
								var largs struct {
									Path string `json:"path"`
								}
								if json.Unmarshal([]byte(args), &largs) == nil && largs.Path != "" {
									absPath := resolvePath(largs.Path, cwd)
									if data, err := os.ReadFile(absPath); err == nil {
										ldg.Snapshot(absPath, string(data))
									} else {
										ldg.Snapshot(absPath, "") // New file
									}
									ldg.RecordToolCall(tc.ID)
								}
							}
							result, execErr = tool.Execute(json.RawMessage(args))
							// Once-tier grants are spent when the call resolves.
							if to.gate != nil {
								to.gate.Settle(decision)
							}
							// Record successful mutations in ledger.
							if ldg != nil && execErr == nil && (tc.Name == "write" || tc.Name == "edit") {
								var largs struct {
									Path    string `json:"path"`
									Content string `json:"content"`
								}
								if json.Unmarshal([]byte(args), &largs) == nil && largs.Path != "" {
									absPath := resolvePath(largs.Path, cwd)
									oldContent := ldg.GetSnapshot(absPath)
									newContent := largs.Content
									if tc.Name == "edit" {
										// For edits, read the new content from the file.
										if data, err := os.ReadFile(absPath); err == nil {
											newContent = string(data)
										}
									}
									op := ledger.OpOverwrite
									if oldContent == "" {
										op = ledger.OpCreate
									} else if newContent == "" {
										op = ledger.OpDelete
									} else {
										op = ledger.OpEdit
									}
									ldg.RecordMutation(absPath, oldContent, newContent, op)
								}
							}
						}
					}
				}
			}

			// tool_after: every completed call is observed (err is a field); a hook
			// may rewrite the result text.
			if to.hooks != nil {
				errText := ""
				if execErr != nil {
					errText = execErr.Error()
				}
				var herr error
				result, herr = to.hooks.ToolAfter(ctx, tc.Name, tc.ID, args, result, errText)
				if herr != nil {
					return llm.Usage{}, herr
				}
			}

			// Format the result or error as a tool message.
			var toolContent string
			if execErr != nil {
				toolContent = fmt.Sprintf("Error: %v", execErr)
				slog.Info("tool error", "tool", tc.Name, "error", execErr)
			} else {
				toolContent = result
				slog.Info("tool completed", "tool", tc.Name, "result_length", len(result))
			}

			// A mid-call runtime permission denial surfaces as a structured
			// NotCapable marker in the tool output; rewrite it into the pinned
			// status/hint composite so the model sees actionable guidance, not
			// raw structured bytes (og-uy5.5).
			if mapped, ok := permissions.MapNotCapable(toolContent); ok {
				toolContent = mapped
			}

			// Newly-negotiated grants precede the tool result (or its error) so
			// the model learns the effective set from results only.
			if prelude != "" {
				toolContent = prelude + "\n" + toolContent
			}

			// Print the tool output to errOut so the user can see it.
			if errOut != nil && toolContent != "" {
				fmt.Fprintf(errOut, "%s\n", toolContent)
			}

			// Add the tool result to the conversation.
			toolMsg := llm.Message{
				Role:       llm.RoleTool,
				Content:    toolContent,
				ToolCallID: tc.ID,
			}
			req.Messages = append(req.Messages, toolMsg)

			// Persist the tool result.
			if sess != nil {
				if err := sess.Append(toolMsg); err != nil {
					return llm.Usage{}, err
				}
			}
		}

		// Loop back to stream the next response with tool results.
	}
}

// truncateArgs returns a shortened version of the arguments string for framing.
func truncateArgs(args string, max int) string {
	if len(args) <= max {
		return args
	}
	return args[:max] + "..."
}

// resolvePath resolves a file path relative to cwd if it's not already absolute.
func resolvePath(path, cwd string) string {
	if strings.HasPrefix(path, "/") {
		return path
	}
	return cwd + "/" + path
}
