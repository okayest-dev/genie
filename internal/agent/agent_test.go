package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"iter"
	"log/slog"
	"strings"
	"testing"

	"github.com/okayest-dev/genie/internal/llm"
	"github.com/okayest-dev/genie/internal/session"
	"github.com/okayest-dev/genie/internal/tools"
)

type mockClient struct {
	events []llm.Event
}

func (m *mockClient) Stream(_ context.Context, _ llm.Request) (iter.Seq[llm.Event], error) {
	return func(yield func(llm.Event) bool) {
		for _, ev := range m.events {
			if !yield(ev) {
				return
			}
		}
	}, nil
}

func (m *mockClient) ListModels(_ context.Context) ([]llm.Model, error) {
	return nil, nil
}

func captureInfo(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo})))
	t.Cleanup(func() {
		// Restore to a discard handler, NEVER a nil writer. Some agent tests
		// hold plugin subprocesses open that may log asynchronously past this
		// boundary; a nil handler would panic on their next write.
		slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelWarn})))
	})
	return &buf
}

func TestRunTurnLogsTurnStarted(t *testing.T) {
	buf := captureInfo(t)
	c := &mockClient{events: []llm.Event{
		{Kind: llm.EventText, Text: "hello"},
		{Kind: llm.EventFinish, End: llm.FinishStop},
	}}
	var out bytes.Buffer
	if _, err := RunTurn(context.Background(), c, "test-model", "sys", "hi", &out, nil, nil, nil, nil, ""); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if !strings.Contains(buf.String(), "turn started") {
		t.Errorf("log output missing 'turn started':\n%s", buf.String())
	}
	if !strings.Contains(buf.String(), "model=test-model") {
		t.Errorf("log output missing model:\n%s", buf.String())
	}
}

func TestRunTurnLogsTurnCompleted(t *testing.T) {
	buf := captureInfo(t)
	c := &mockClient{events: []llm.Event{
		{Kind: llm.EventText, Text: "ok"},
		{Kind: llm.EventFinish, End: llm.FinishStop},
		{Kind: llm.EventUsage, Usage: llm.Usage{PromptTokens: 5, CompletionTokens: 3, TotalTokens: 8}},
	}}
	var out bytes.Buffer
	if _, err := RunTurn(context.Background(), c, "m", "sys", "prompt", &out, nil, nil, nil, nil, ""); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	logged := buf.String()
	if !strings.Contains(logged, "turn completed") {
		t.Errorf("log output missing 'turn completed':\n%s", logged)
	}
	if !strings.Contains(logged, "finish_reason=stop") {
		t.Errorf("log output missing finish_reason:\n%s", logged)
	}
	if !strings.Contains(logged, "total_tokens=8") {
		t.Errorf("log output missing total_tokens:\n%s", logged)
	}
}

func TestRunTurnToolCallsExecutedSerially(t *testing.T) {
	// Simulate: model returns a tool call, then after tool result, returns text.
	var calls int
	mock := &mockStreamClient{
		streamFunc: func(_ context.Context, _ llm.Request) (iter.Seq[llm.Event], error) {
			calls++
			if calls == 1 {
				return func(yield func(llm.Event) bool) {
					yield(llm.Event{Kind: llm.EventToolCall, ToolCalls: []llm.ToolCall{
						{ID: "call_1", Name: "echo", Arguments: `{"msg":"hello"}`},
					}})
					yield(llm.Event{Kind: llm.EventFinish, End: llm.FinishToolCalls})
				}, nil
			}
			return func(yield func(llm.Event) bool) {
				yield(llm.Event{Kind: llm.EventText, Text: "result"})
				yield(llm.Event{Kind: llm.EventFinish, End: llm.FinishStop})
			}, nil
		},
	}

	// Build a registry with an echo tool.
	reg := newTestRegistry(t)

	var out, errOut bytes.Buffer
	if _, err := RunTurn(context.Background(), mock, "m", "sys", "hi", &out, &errOut, nil, reg, nil, ""); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if out.String() != "result\n" {
		t.Errorf("stdout = %q, want %q", out.String(), "result\n")
	}
	// Check that the tool framing appeared on stderr.
	if !strings.Contains(errOut.String(), "── echo ") {
		t.Errorf("stderr missing tool framing: %q", errOut.String())
	}
}

// TestRunTurnTextOnlyFencedBashExecuted covers the issue #10 fix: a text-only
// response whose text carries a fenced bash block (the way a model expresses a
// tool invocation when the wire cannot do native tool calls) is recognised as a
// tool call, executed, fed back, and the loop continues until a genuinely
// final text reply.
func TestRunTurnTextOnlyFencedBashExecuted(t *testing.T) {
	var bashCalls int
	reg := tools.NewRegistry()
	reg.Register(&countingBashStub{calls: &bashCalls})

	var streams int
	mock := &mockStreamClient{
		streamFunc: func(_ context.Context, _ llm.Request) (iter.Seq[llm.Event], error) {
			streams++
			if streams == 1 {
				return func(yield func(llm.Event) bool) {
					yield(llm.Event{Kind: llm.EventText, Text: "Let me look at the repo.\n\n```bash\nfind . -name '*.go'\n```\n"})
					yield(llm.Event{Kind: llm.EventFinish, End: llm.FinishStop})
				}, nil
			}
			return func(yield func(llm.Event) bool) {
				yield(llm.Event{Kind: llm.EventText, Text: "done"})
				yield(llm.Event{Kind: llm.EventFinish, End: llm.FinishStop})
			}, nil
		},
	}

	var out, errOut bytes.Buffer
	if _, err := RunTurn(context.Background(), mock, "m", "sys", "hi", &out, &errOut, nil, reg, nil, ""); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if bashCalls != 1 {
		t.Fatalf("bash executed %d times, want 1 (fenced block must be executed)", bashCalls)
	}
	if streams != 2 {
		t.Errorf("model streamed %d times, want 2 (loop must continue after a fenced call)", streams)
	}
	if !strings.Contains(out.String(), "```bash") {
		t.Errorf("stdout missing the model's fenced block: %q", out.String())
	}
	if !strings.Contains(out.String(), "done") {
		t.Errorf("stdout missing the final text reply: %q", out.String())
	}
	if !strings.Contains(errOut.String(), "── bash ") {
		t.Errorf("stderr missing tool framing for the fenced call: %q", errOut.String())
	}
}

func TestRunTurnDisabledToolReturnsError(t *testing.T) {
	var calls int
	mock := &mockStreamClient{
		streamFunc: func(_ context.Context, _ llm.Request) (iter.Seq[llm.Event], error) {
			calls++
			if calls == 1 {
				return func(yield func(llm.Event) bool) {
					yield(llm.Event{Kind: llm.EventToolCall, ToolCalls: []llm.ToolCall{
						{ID: "call_1", Name: "bash", Arguments: `{}`},
					}})
					yield(llm.Event{Kind: llm.EventFinish, End: llm.FinishToolCalls})
				}, nil
			}
			return func(yield func(llm.Event) bool) {
				yield(llm.Event{Kind: llm.EventText, Text: "saw the error"})
				yield(llm.Event{Kind: llm.EventFinish, End: llm.FinishStop})
			}, nil
		},
	}

	reg := newTestRegistry(t)

	var out bytes.Buffer
	if _, err := RunTurn(context.Background(), mock, "m", "sys", "hi", &out, nil, nil, reg, nil, ""); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	// The disabled tool error should flow back to the model, which then replies.
	if out.String() != "saw the error\n" {
		t.Errorf("stdout = %q, want %q", out.String(), "saw the error\n")
	}
}

func TestRunTurnMalformedArgsRejected(t *testing.T) {
	var calls int
	mock := &mockStreamClient{
		streamFunc: func(_ context.Context, _ llm.Request) (iter.Seq[llm.Event], error) {
			calls++
			if calls == 1 {
				return func(yield func(llm.Event) bool) {
					yield(llm.Event{Kind: llm.EventToolCall, ToolCalls: []llm.ToolCall{
						{ID: "call_1", Name: "read", Arguments: `not json`},
					}})
					yield(llm.Event{Kind: llm.EventFinish, End: llm.FinishToolCalls})
				}, nil
			}
			return func(yield func(llm.Event) bool) {
				yield(llm.Event{Kind: llm.EventText, Text: "handled"})
				yield(llm.Event{Kind: llm.EventFinish, End: llm.FinishStop})
			}, nil
		},
	}

	reg := newTestRegistry(t)

	var out bytes.Buffer
	if _, err := RunTurn(context.Background(), mock, "m", "sys", "hi", &out, nil, nil, reg, nil, ""); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if out.String() != "handled\n" {
		t.Errorf("stdout = %q, want %q", out.String(), "handled\n")
	}
}

// mockStreamClient allows specifying the stream function per call.
type mockStreamClient struct {
	streamFunc func(context.Context, llm.Request) (iter.Seq[llm.Event], error)
}

func (m *mockStreamClient) Stream(ctx context.Context, req llm.Request) (iter.Seq[llm.Event], error) {
	return m.streamFunc(ctx, req)
}

func (m *mockStreamClient) ListModels(_ context.Context) ([]llm.Model, error) {
	return nil, nil
}

// newTestRegistry creates a registry with read, echo, and a disabled bash tool.
func newTestRegistry(t *testing.T) *tools.Registry {
	t.Helper()
	reg := tools.NewRegistry()
	reg.Register(&readtoolStub{})
	reg.Register(&echoStub{})
	reg.Register(&bashStub{})
	reg.Disable("bash")
	return reg
}

type readtoolStub struct{}

func (r *readtoolStub) Name() string        { return "read" }
func (r *readtoolStub) Description() string { return "Read a file" }
func (r *readtoolStub) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"path": map[string]any{"type": "string"},
		},
		"required": []any{"path"},
	}
}
func (r *readtoolStub) Execute(_ json.RawMessage) (string, error) {
	return "file contents", nil
}

type echoStub struct{}

func (e *echoStub) Name() string        { return "echo" }
func (e *echoStub) Description() string { return "Echo input" }
func (e *echoStub) Parameters() map[string]any {
	return map[string]any{"type": "object"}
}
func (e *echoStub) Execute(_ json.RawMessage) (string, error) {
	return "echoed", nil
}

type bashStub struct{}

func (b *bashStub) Name() string        { return "bash" }
func (b *bashStub) Description() string { return "Run bash" }
func (b *bashStub) Parameters() map[string]any {
	return map[string]any{"type": "object"}
}
func (b *bashStub) Execute(_ json.RawMessage) (string, error) {
	return "output", nil
}

// countingBashStub is an enabled bash tool whose execution count is observable.
type countingBashStub struct {
	calls *int
}

func (b *countingBashStub) Name() string        { return "bash" }
func (b *countingBashStub) Description() string { return "Run bash" }
func (b *countingBashStub) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"command": map[string]any{"type": "string"},
		},
		"required": []any{"command"},
	}
}
func (b *countingBashStub) Execute(_ json.RawMessage) (string, error) {
	*b.calls++
	return "output", nil
}

// notCapableStub is the stub emitter for a mid-call runtime permission denial:
// it returns the structured NotCapable marker as its tool output, the shape the
// harness mapper must rewrite.
type notCapableStub struct{}

func (n *notCapableStub) Name() string        { return "code" }
func (n *notCapableStub) Description() string { return "Run analysis" }
func (n *notCapableStub) Parameters() map[string]any {
	return map[string]any{"type": "object"}
}
func (n *notCapableStub) Execute(_ json.RawMessage) (string, error) {
	return `{"code":"ERR_PERMISSION_DENIED","permission":"net","resource":"api.example.com"}`, nil
}

// TestRunTurnMapsNotCapableResult asserts a tool result carrying a structured
// NotCapable marker is rewritten into the pinned status/hint composite before
// it reaches the model (og-uy5.5).
func TestRunTurnMapsNotCapableResult(t *testing.T) {
	var toolResult string
	mock := &mockStreamClient{
		streamFunc: func(_ context.Context, req llm.Request) (iter.Seq[llm.Event], error) {
			for _, m := range req.Messages {
				if m.Role == llm.RoleTool {
					toolResult = m.Content
				}
			}
			if toolResult != "" {
				return func(yield func(llm.Event) bool) {
					yield(llm.Event{Kind: llm.EventText, Text: "done"})
					yield(llm.Event{Kind: llm.EventFinish, End: llm.FinishStop})
				}, nil
			}
			return func(yield func(llm.Event) bool) {
				yield(llm.Event{Kind: llm.EventToolCall, ToolCalls: []llm.ToolCall{
					{ID: "call_1", Name: "code", Arguments: `{}`},
				}})
				yield(llm.Event{Kind: llm.EventFinish, End: llm.FinishToolCalls})
			}, nil
		},
	}
	reg := tools.NewRegistry()
	reg.Register(&notCapableStub{})

	var out bytes.Buffer
	if _, err := RunTurn(context.Background(), mock, "m", "sys", "hi", &out, nil, nil, reg, nil, ""); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if toolResult == "" {
		t.Fatal("no tool result observed in the follow-up request")
	}
	if strings.Contains(toolResult, "ERR_PERMISSION_DENIED") {
		t.Errorf("tool result still carries the raw marker: %q", toolResult)
	}
	for _, frag := range []string{
		"status: call not executed — net unavailable at runtime",
		"request_permission",
	} {
		if !strings.Contains(toolResult, frag) {
			t.Errorf("tool result missing %q: %q", frag, toolResult)
		}
	}
}

// TestRunTurnFinishLengthRetries tests that when a turn ends with
// FinishLength (max completion tokens) and no tool calls, the agent
// retries with a continuation prompt instead of ending silently.
func TestRunTurnFinishLengthRetries(t *testing.T) {
	var streams int
	mock := &mockStreamClient{
		streamFunc: func(_ context.Context, _ llm.Request) (iter.Seq[llm.Event], error) {
			streams++
			if streams == 1 {
				// First stream: truncated by max tokens, no tool calls
				return func(yield func(llm.Event) bool) {
					yield(llm.Event{Kind: llm.EventText, Text: "This is a very long response that gets cut off mid-sentence because"})
					yield(llm.Event{Kind: llm.EventFinish, End: llm.FinishLength})
					yield(llm.Event{Kind: llm.EventUsage, Usage: llm.Usage{PromptTokens: 10, CompletionTokens: 4096, TotalTokens: 4106}})
				}, nil
			}
			// Second stream: continuation completes the response
			return func(yield func(llm.Event) bool) {
				yield(llm.Event{Kind: llm.EventText, Text: " it hit the token limit."})
				yield(llm.Event{Kind: llm.EventFinish, End: llm.FinishStop})
				yield(llm.Event{Kind: llm.EventUsage, Usage: llm.Usage{PromptTokens: 15, CompletionTokens: 10, TotalTokens: 25}})
			}, nil
		},
	}

	var out, errOut bytes.Buffer
	if _, err := RunTurn(context.Background(), mock, "m", "sys", "hi", &out, &errOut, nil, nil, nil, "",
		WithAutoContinue(2)); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}

	// Should have streamed twice (initial + continuation)
	if streams != 2 {
		t.Errorf("model streamed %d times, want 2 (continuation after FinishLength)", streams)
	}

	// Output should contain both parts
	output := out.String()
	if !strings.Contains(output, "This is a very long response that gets cut off mid-sentence because") {
		t.Errorf("stdout missing first part: %q", output)
	}
	if !strings.Contains(output, "it hit the token limit.") {
		t.Errorf("stdout missing continuation part: %q", output)
	}

	// Should have shown the truncation warning on stderr
	if !strings.Contains(errOut.String(), "Response truncated") {
		t.Errorf("stderr missing truncation warning: %q", errOut.String())
	}
}

// TestRunTurnFinishLengthWithToolCalls tests that when a turn ends with
// FinishLength but HAS tool calls, the tool calls are executed (no retry).
func TestRunTurnFinishLengthWithToolCalls(t *testing.T) {
	var streams int
	var toolExecuted bool
	mock := &mockStreamClient{
		streamFunc: func(_ context.Context, _ llm.Request) (iter.Seq[llm.Event], error) {
			streams++
			if streams == 1 {
				// First stream: truncated by max tokens BUT has a tool call
				return func(yield func(llm.Event) bool) {
					yield(llm.Event{Kind: llm.EventToolCall, ToolCalls: []llm.ToolCall{
						{ID: "call_1", Name: "echo", Arguments: `{"msg":"hello"}`},
					}})
					yield(llm.Event{Kind: llm.EventFinish, End: llm.FinishLength})
					yield(llm.Event{Kind: llm.EventUsage, Usage: llm.Usage{PromptTokens: 10, CompletionTokens: 4096, TotalTokens: 4106}})
				}, nil
			}
			// Second stream: after tool result
			return func(yield func(llm.Event) bool) {
				yield(llm.Event{Kind: llm.EventText, Text: "done"})
				yield(llm.Event{Kind: llm.EventFinish, End: llm.FinishStop})
				yield(llm.Event{Kind: llm.EventUsage, Usage: llm.Usage{PromptTokens: 15, CompletionTokens: 10, TotalTokens: 25}})
			}, nil
		},
	}

	reg := tools.NewRegistry()
	reg.Register(&echoExecStub{executed: &toolExecuted})

	var out, errOut bytes.Buffer
	if _, err := RunTurn(context.Background(), mock, "m", "sys", "hi", &out, &errOut, nil, reg, nil, ""); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}

	// Should have streamed twice (initial + after tool result)
	if streams != 2 {
		t.Errorf("model streamed %d times, want 2", streams)
	}

	// Tool should have been executed
	if !toolExecuted {
		t.Error("tool should have been executed even with FinishLength")
	}

	// Output should contain the final reply
	if !strings.Contains(out.String(), "done") {
		t.Errorf("stdout missing final reply: %q", out.String())
	}
}

type echoExecStub struct {
	executed *bool
}

func (e *echoExecStub) Name() string        { return "echo" }
func (e *echoExecStub) Description() string { return "Echo input" }
func (e *echoExecStub) Parameters() map[string]any {
	return map[string]any{"type": "object"}
}
func (e *echoExecStub) Execute(_ json.RawMessage) (string, error) {
	*e.executed = true
	return "echoed", nil
}

// TestRunTurnFinishLengthMaxRetries tests that the agent only retries
// once on FinishLength (no infinite loop).
func TestRunTurnFinishLengthMaxRetries(t *testing.T) {
	var streams int
	mock := &mockStreamClient{
		streamFunc: func(_ context.Context, _ llm.Request) (iter.Seq[llm.Event], error) {
			streams++
			// Always return FinishLength to simulate hitting the limit every time
			return func(yield func(llm.Event) bool) {
				yield(llm.Event{Kind: llm.EventText, Text: "truncated"})
				yield(llm.Event{Kind: llm.EventFinish, End: llm.FinishLength})
				yield(llm.Event{Kind: llm.EventUsage, Usage: llm.Usage{PromptTokens: 10, CompletionTokens: 4096, TotalTokens: 4106}})
			}, nil
		},
	}

	var out, errOut bytes.Buffer
	if _, err := RunTurn(context.Background(), mock, "m", "sys", "hi", &out, &errOut, nil, nil, nil, "",
		WithAutoContinue(1)); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}

	// Should have streamed exactly twice (initial + one retry)
	if streams != 2 {
		t.Errorf("model streamed %d times, want 2 (one retry only)", streams)
	}

	// Should have shown the truncation warning on stderr once
	if !strings.Contains(errOut.String(), "Response truncated") {
		t.Errorf("stderr missing truncation warning: %q", errOut.String())
	}
}

func TestRunTurnToolFrameRoutedThroughWithToolFrame(t *testing.T) {
	var calls int
	mock := &mockStreamClient{
		streamFunc: func(_ context.Context, _ llm.Request) (iter.Seq[llm.Event], error) {
			calls++
			if calls == 1 {
				return func(yield func(llm.Event) bool) {
					yield(llm.Event{Kind: llm.EventToolCall, ToolCalls: []llm.ToolCall{
						{ID: "call_1", Name: "echo", Arguments: `{}`},
					}})
					yield(llm.Event{Kind: llm.EventFinish, End: llm.FinishToolCalls})
				}, nil
			}
			return func(yield func(llm.Event) bool) {
				yield(llm.Event{Kind: llm.EventText, Text: "result"})
				yield(llm.Event{Kind: llm.EventFinish, End: llm.FinishStop})
			}, nil
		},
	}
	reg := newTestRegistry(t)
	var out, errOut, frame bytes.Buffer
	if _, err := RunTurn(context.Background(), mock, "m", "sys", "hi", &out, &errOut, nil, reg, nil, "", WithToolFrame(&frame)); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if !strings.Contains(frame.String(), "── echo ") {
		t.Errorf("tool frame missing from WithToolFrame writer: %q", frame.String())
	}
	if strings.Contains(errOut.String(), "── echo ") {
		t.Errorf("tool frame should not appear on stderr when routed: %q", errOut.String())
	}
	if out.String() != "result\n" {
		t.Errorf("stdout = %q, want %q", out.String(), "result\n")
	}
}

func TestRunTurnToolFrameDefaultsToErrOut(t *testing.T) {
	var calls int
	mock := &mockStreamClient{
		streamFunc: func(_ context.Context, _ llm.Request) (iter.Seq[llm.Event], error) {
			calls++
			if calls == 1 {
				return func(yield func(llm.Event) bool) {
					yield(llm.Event{Kind: llm.EventToolCall, ToolCalls: []llm.ToolCall{
						{ID: "call_1", Name: "echo", Arguments: `{}`},
					}})
					yield(llm.Event{Kind: llm.EventFinish, End: llm.FinishToolCalls})
				}, nil
			}
			return func(yield func(llm.Event) bool) {
				yield(llm.Event{Kind: llm.EventText, Text: "result"})
				yield(llm.Event{Kind: llm.EventFinish, End: llm.FinishStop})
			}, nil
		},
	}
	reg := newTestRegistry(t)
	var out, errOut bytes.Buffer
	if _, err := RunTurn(context.Background(), mock, "m", "sys", "hi", &out, &errOut, nil, reg, nil, ""); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if !strings.Contains(errOut.String(), "── echo ") {
		t.Errorf("tool frame missing from stderr: %q", errOut.String())
	}
}

// TestRunTurnFinishLengthNoDuplicateInSession tests that when a turn uses
// auto-continue on FinishLength, the session transcript contains only one
// assistant message with the full accumulated content, not duplicated partial
// messages from each continuation iteration.
func TestRunTurnFinishLengthNoDuplicateInSession(t *testing.T) {
	var streams int
	mock := &mockStreamClient{
		streamFunc: func(_ context.Context, _ llm.Request) (iter.Seq[llm.Event], error) {
			streams++
			if streams == 1 {
				// First stream: truncated by max tokens
				return func(yield func(llm.Event) bool) {
					yield(llm.Event{Kind: llm.EventText, Text: "First part of response"})
					yield(llm.Event{Kind: llm.EventFinish, End: llm.FinishLength})
					yield(llm.Event{Kind: llm.EventUsage, Usage: llm.Usage{PromptTokens: 10, CompletionTokens: 4096, TotalTokens: 4106}})
				}, nil
			}
			// Second stream: continuation completes the response
			return func(yield func(llm.Event) bool) {
				yield(llm.Event{Kind: llm.EventText, Text: " and second part."})
				yield(llm.Event{Kind: llm.EventFinish, End: llm.FinishStop})
				yield(llm.Event{Kind: llm.EventUsage, Usage: llm.Usage{PromptTokens: 15, CompletionTokens: 10, TotalTokens: 25}})
			}, nil
		},
	}

	sess, err := session.New(t.TempDir())
	if err != nil {
		t.Fatalf("session.New: %v", err)
	}

	var out, errOut bytes.Buffer
	if _, err := RunTurn(context.Background(), mock, "m", "sys", "hi", &out, &errOut, sess, nil, nil, "",
		WithAutoContinue(2)); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}

	// Should have streamed twice (initial + continuation)
	if streams != 2 {
		t.Errorf("model streamed %d times, want 2 (continuation after FinishLength)", streams)
	}

	// Verify session has exactly one assistant message with full content
	lines, err := sess.Lines()
	if err != nil {
		t.Fatalf("sess.Lines: %v", err)
	}

	var assistantMessages []string
	for _, line := range lines {
		if line.Role == "assistant" && line.Content != "" {
			assistantMessages = append(assistantMessages, line.Content)
		}
	}

	// Should have exactly one assistant message with the full combined content
	if len(assistantMessages) != 1 {
		t.Errorf("expected 1 assistant message in session, got %d: %v", len(assistantMessages), assistantMessages)
	} else if assistantMessages[0] != "First part of response and second part." {
		t.Errorf("assistant message content mismatch:\n got: %q\nwant: %q", assistantMessages[0], "First part of response and second part.")
	}

	// Verify stdout has both parts (user-facing output)
	output := out.String()
	if !strings.Contains(output, "First part of response") {
		t.Errorf("stdout missing first part: %q", output)
	}
	if !strings.Contains(output, "and second part.") {
		t.Errorf("stdout missing continuation part: %q", output)
	}
}
