// Package repl implements the interactive REPL (Read-Eval-Print Loop) for genie.
// It provides a line-editing reader (history, cursor keys) with live streaming,
// Ctrl+C handling across three zones, slash commands, and interactive confirm
// prompts. All
// turn assembly — session, tools, skills, plugins, permission gate, providers,
// agents — lives in run.Handle; the REPL is a thin reader that routes lines,
// signals, and prompts through it.
package repl

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/chzyer/readline"
	"github.com/okayest-dev/genie/internal/config"
	"github.com/okayest-dev/genie/internal/gates"
	"github.com/okayest-dev/genie/internal/ledger"
	"github.com/okayest-dev/genie/internal/llm"
	"github.com/okayest-dev/genie/internal/llm/copilot"
	"github.com/okayest-dev/genie/internal/loop"
	"github.com/okayest-dev/genie/internal/plugin"
	"github.com/okayest-dev/genie/internal/prompt"
	"github.com/okayest-dev/genie/internal/run"
	"github.com/okayest-dev/genie/internal/style"
	"github.com/okayest-dev/genie/internal/tasktools"
	"github.com/okayest-dev/genie/internal/theme"
)

const defaultPrompt = "genie> "

// Config is the thin entry-point surface a REPL needs. The run.Handle owns
// everything a turn touches; the stream fields route the REPL's own IO.
type Config struct {
	// Run is the fully assembled run. It must be non-nil.
	Run *run.Handle
	// Cfg is the harness config the run was assembled from.
	Cfg *config.Config
	// SessionDir is the harness session directory (/changes reads ledgers).
	SessionDir string
	// Cwd is the working directory the run uses.
	Cwd    string
	Stdin  io.Reader
	Stdout io.Writer
	Stderr io.Writer
	// PromptBar is the prompt bar renderer for the idle prompt.
	PromptBar *prompt.PromptBar
	// Theme is the loaded theme for prompt rendering.
	Theme *theme.Theme
	// Profile is the render profile for prompt rendering.
	Profile *style.RenderProfile
	// StderrProfile is the render profile for stderr, probed independently of
	// stdout so error and notice roles colour only where stderr is a display.
	StderrProfile *style.RenderProfile
}

// Run starts the interactive REPL loop. It reads user input, runs agent
// turns, and handles slash commands. The REPL exits on /quit or EOF.
func Run(ctx context.Context, cfg *Config) error {
	if cfg.Run == nil {
		return errors.New("repl: no run handle")
	}

// A readline instance owns the interactive input: line editing, cursor
	// keys, and cross-session history. While it is reading it consumes ^C
	// itself (returning readline.ErrInterrupt), so the SIGINT router below only
	// fires during a turn, when the terminal is back in canonical mode.
	rl, err := readline.NewEx(&readline.Config{
		Stdin:           stdinReader(cfg.Stdin),
		Stdout:          cfg.Stdout,
		Stderr:          cfg.Stderr,
		HistoryFile:     cfg.historyFile(),
		HistoryLimit:    1000,
		InterruptPrompt: "^C",
		EOFPrompt:       "exit",
	})
	if err != nil {
		return fmt.Errorf("repl: failed to init readline: %w", err)
	}
	defer rl.Close()

	// Set up SIGINT routing. A single consumer drains os.Interrupt and hands
	// it to whichever of turn/prompt is active, so an in-flight turn is
	// cancelled while an escalation prompt is left to readline.
	router := newInterruptRouter()
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt)
	defer signal.Stop(sigCh)
	go func() {
		for range sigCh {
			router.deliver()
		}
	}()

	// Swap in the interactive negotiator: the deny-point gate and the
	// request_permission tool both follow, so inline escalation prompts are
	// byte-identical to pre-negotiation prompts.
	promptStyle := cfg.Theme.RoleStyle("prompt")
	renderer := style.NewRenderer(cfg.Profile)
	cfg.Run.SetNegotiator(&interactiveNegotiator{rl: rl, renderer: renderer, promptStyle: promptStyle, router: router})

	for {
		// Point readline at the idle prompt: the bar's final line (the prompt
		// character) becomes readline's prompt so its cursor tracking stays
		// correct; the preceding bar lines are printed above it.
		rl.SetPrompt(cfg.promptText())

		line, err := rl.Readline()
		if err != nil {
			// ^C at the idle prompt exits; EOF and read errors do the same.
			fmt.Fprintln(cfg.Stderr)
			return nil
		}

		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}

		// 1. Parse @name one-shot (before slash commands).
		if agentName, rest, ok := parseInlineAgent(line); ok {
			handleInlineAgent(ctx, agentName, rest, cfg, router)
			continue
		}

		// 2. Handle slash commands.
		if strings.HasPrefix(line, "/") {
			if handleSlashCommand(ctx, line, cfg) {
				return nil
			}
			continue
		}

		// 3. Normal turn.
		runTurn(ctx, cfg, line, router)
	}
}

// stdinReader adapts the configured stdin to the io.ReadCloser readline needs.
// A nil reader is returned as nil so readline falls back to os.Stdin.
func stdinReader(r io.Reader) io.ReadCloser {
	if r == nil {
		return nil
	}
	if rc, ok := r.(io.ReadCloser); ok {
		return rc
	}
	return io.NopCloser(r)
}

// historyFile returns the readline history path: a stable file beside the
// session directories, so history survives across sessions. It returns "" (no
// history) when no session directory is configured.
func (c *Config) historyFile() string {
	dir := c.SessionDir
	if dir == "" && c.Cfg != nil {
		dir = c.Cfg.SessionDir
	}
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, "history")
}

// promptText renders the idle prompt and returns the line readline should use
// as its prompt. With a prompt bar the bar's lines are printed and its final
// line (the prompt character) is returned; otherwise the default prompt is.
func (c *Config) promptText() string {
	if c.PromptBar == nil || c.Run == nil || c.Cfg == nil || c.Theme == nil {
		return defaultPrompt
	}
	lines := c.PromptBar.Render(prompt.BuildContext(c.Run, c.Cfg, c.Theme))
	if len(lines) == 0 {
		return defaultPrompt
	}
	for _, line := range lines[:len(lines)-1] {
		fmt.Fprintln(c.Stdout, line)
	}
	return lines[len(lines)-1]
}

// inlineAgentName matches a valid agent name at the start of a line.
var inlineAgentName = regexp.MustCompile(`^@([a-z0-9-]+)(?:\s|$)`)

// parseInlineAgent checks if a line starts with @name and extracts the
// agent name and remaining prompt. Returns ("", "", false) if not an inline agent.
func parseInlineAgent(line string) (agentName, prompt string, ok bool) {
	m := inlineAgentName.FindStringSubmatch(line)
	if m == nil {
		return "", "", false
	}
	return m[1], strings.TrimSpace(line[len(m[0]):]), true
}

// handleInlineAgent runs a one-shot agent turn, then reverts to the previous
// agent (or the default flow).
func handleInlineAgent(ctx context.Context, agentName, prompt string, cfg *Config, router *interruptRouter) {
	if prompt == "" {
		fmt.Fprintf(cfg.roleWriter(cfg.Stderr, cfg.StderrProfile, "error"), "genie: @%s requires a prompt\n", agentName)
		return
	}

	previous := cfg.Run.CurrentAgent()
	if _, err := cfg.Run.SwitchAgent(agentName); err != nil {
		fmt.Fprintf(cfg.roleWriter(cfg.Stderr, cfg.StderrProfile, "error"), "genie: %v\n", err)
		return
	}

	runTurn(ctx, cfg, prompt, router)

	if previous != nil {
		_, _ = cfg.Run.SwitchAgent(previous.Name)
	} else {
		cfg.Run.ResetAgent()
	}
}

// runTurn executes a single agent turn. The run handle owns instruction
// resolution, model precedence, registry scoping, and the session; the repl
// only frames the turn so ^C can cancel it.
func runTurn(ctx context.Context, cfg *Config, prompt string, router *interruptRouter) {
	router.drainTurn()
	router.set(modeTurn)
	turnCtx, cancel := context.WithCancel(ctx)
	errCh := make(chan error, 1)
	go func() {
		errCh <- cfg.Run.Turn(turnCtx, prompt, cfg.Stdout, cfg.Stderr)
	}()

	select {
	case <-router.turnCh:
		cancel()
		cfg.printTurnCancelled()
	case err := <-errCh:
		cancel()
		if err != nil {
			cfg.printTurnError(err)
		}
	}
	router.set(modeIdle)
}

// roleWriter returns a writer that renders bytes through the given role on w.
// With no theme or profile wired it returns w unchanged, so themed output is
// purely additive: pipes and headerless callers keep today's plain bytes.
func (c *Config) roleWriter(w io.Writer, profile *style.RenderProfile, role string) io.Writer {
	if c.Theme == nil || profile == nil {
		return w
	}
	return c.Theme.RoleWriter(w, profile, role)
}

// printTurnError reports a turn's failure through the error role.
func (c *Config) printTurnError(err error) {
	fmt.Fprintf(c.roleWriter(c.Stderr, c.StderrProfile, "error"), "Error: %v\n", err)
}

// printTurnCancelled prints the [turn cancelled] notice through the
// turn_cancelled role.
func (c *Config) printTurnCancelled() {
	fmt.Fprintln(c.roleWriter(c.Stderr, c.StderrProfile, "turn_cancelled"), "\n[turn cancelled]")
}

// handleSlashCommand processes a slash command and returns true if the REPL
// should exit.
func handleSlashCommand(ctx context.Context, line string, cfg *Config) bool {
	// Parse colon-separated command hierarchy: /cmd:subcmd:subsubcmd [args...]
	// Everything after the first space is treated as arguments to the final subcommand.
	cmdParts := strings.SplitN(line, " ", 2)
	cmdPath := strings.ToLower(cmdParts[0])
	args := ""
	if len(cmdParts) > 1 {
		args = strings.TrimSpace(cmdParts[1])
	}

	// Split command path on colon
	pathParts := strings.Split(cmdPath, ":")
	cmd := pathParts[0]

	switch cmd {
	case "/quit", "/exit":
		return true

	case "/help":
		printHelp(cfg)
		return false

	case "/new":
		if _, err := cfg.Run.NewSession(); err != nil {
			fmt.Fprintf(cfg.Stderr, "Error: %v\n", err)
		}
		return false

	case "/changes":
		changeID := ""
		if len(pathParts) > 1 {
			changeID = pathParts[1]
		}
		handleChanges(changeID, cfg, cfg.Run.Session().ID)
		return false

	case "/task":
		handleTask(cfg)
		return false

	case "/provider":
		if len(pathParts) < 2 || pathParts[1] == "" {
			listProviders(cfg)
		} else {
			switchProvider(pathParts[1], cfg)
		}
		return false

	case "/model":
		if len(pathParts) < 2 || pathParts[1] == "" {
			listModels(ctx, cfg)
		} else {
			setModel(ctx, pathParts[1], cfg)
		}
		return false

	case "/agent":
		if len(pathParts) < 2 || pathParts[1] == "" {
			listAgents(cfg)
		} else {
			switchAgent(pathParts[1], cfg)
		}
		return false

	case "/summarize":
		path, err := cfg.Run.Summarize(ctx)
		if err != nil {
			fmt.Fprintf(cfg.Stderr, "Error: %v\n", err)
		} else {
			slashOut := cfg.roleWriter(cfg.Stdout, cfg.Profile, "slash")
			fmt.Fprintf(slashOut, "wrote %s\n", path)
		}
		return false

	case "/copilot":
		if len(pathParts) < 2 || pathParts[1] == "" {
			printCopilotHelp(cfg)
		} else {
			handleCopilotCommand(ctx, strings.Join(pathParts[1:], ":"), args, cfg)
		}
		return false

	case "/auto":
		handleAuto(ctx, cfg)
		return false

	default:
		if cmds := cfg.Run.Commands(); cmds != nil && handlePluginCommand(line, cmds, cfg) {
			return false
		}
		fmt.Fprintf(cfg.Stdout, "unknown command: %s (try /help)\n", cmd)
		return false
	}
}

// Notify git gatherer that a slash command completed (triggers degraded recovery per ADR-0011).
func notifySlashCommandCompleted(cmd string, cfg *Config) {
	if cmd != "/quit" && cmd != "/exit" {
		cfg.Run.NotifyGitTurnCompleted()
	}
}

// printHelp prints the main help text.
func printHelp(cfg *Config) {
	slashOut := cfg.roleWriter(cfg.Stdout, cfg.Profile, "slash")
	fmt.Fprintln(slashOut, "Commands:")
	fmt.Fprintln(slashOut, "  /help                    show this help")
	fmt.Fprintln(slashOut, "  /quit, /exit             exit the REPL")
	fmt.Fprintln(slashOut, "  /new                     start a new session")
	fmt.Fprintln(slashOut, "  /summarize               write a handoff brief (brief-N.md)")
	fmt.Fprintln(slashOut, "  /changes                 list change batches")
	fmt.Fprintln(slashOut, "  /changes:<id>            show change details")
	fmt.Fprintln(slashOut, "  /task                    show the active task and its lifecycle")
	fmt.Fprintln(slashOut, "  /provider                list available providers (numbered)")
	fmt.Fprintln(slashOut, "  /provider:<name|num>     switch to a provider by name or number")
	fmt.Fprintln(slashOut, "  /model                   list available models (numbered)")
	fmt.Fprintln(slashOut, "  /model:<id|num>          switch to a model by ID or number")
	fmt.Fprintln(slashOut, "  /agent                   list available agents (numbered)")
	fmt.Fprintln(slashOut, "  /agent:<name|num>        switch to an agent by name or number")
	fmt.Fprintln(slashOut, "  /copilot                 manage Copilot credentials")
	fmt.Fprintln(slashOut, "  /copilot:auth:login      start device-flow login")
	fmt.Fprintln(slashOut, "  /copilot:auth:status     show credential status")
	fmt.Fprintln(slashOut, "  /auto                    start autonomous frontier loop")
	fmt.Fprintln(slashOut, "")
	fmt.Fprintln(slashOut, "  @<name> <prompt>         one-shot agent switch")
	if cmds := cfg.Run.Commands(); cmds != nil {
		pluginOut := cfg.roleWriter(cfg.Stdout, cfg.Profile, "plugin")
		printPluginCommandsHelp(cmds, pluginOut)
	}
	fmt.Fprintln(slashOut, "")
	fmt.Fprintln(slashOut, "Ctrl+C: quit at idle, cancel mid-turn")
}

// printCopilotHelp prints the copilot command help.
func printCopilotHelp(cfg *Config) {
	slashOut := cfg.roleWriter(cfg.Stdout, cfg.Profile, "slash")
	fmt.Fprintln(slashOut, "Usage: /copilot:auth:login|status [--host <domain>]")
	fmt.Fprintln(slashOut, "  /copilot:auth:login [--host github.com]  Start device-flow login")
	fmt.Fprintln(slashOut, "  /copilot:auth:status [--host github.com] Show credential status")
}

// listProviders prints the declared providers and marks the session's current
// one.
func listProviders(cfg *Config) {
	slashOut := cfg.roleWriter(cfg.Stdout, cfg.Profile, "slash")
	names := cfg.Run.ProviderNames()
	if len(names) == 0 {
		fmt.Fprintln(slashOut, "no providers configured")
		return
	}
	cur := cfg.Run.Provider()
	fmt.Fprintln(slashOut, "Available providers:")
	for i, name := range names {
		marker := "  "
		if name == cur {
			marker = "* "
		}
		fmt.Fprintf(slashOut, "%s%d: %s\n", marker, i+1, name)
	}
	fmt.Fprintf(slashOut, "\nCurrent: %s\n", cur)
}

// switchProvider switches the run to the named provider. The transcript
// continues (a switch never starts a new session) and the run model resets to
// the new provider's default. An unknown name prints the available set and
// leaves the session untouched.
func switchProvider(target string, cfg *Config) {
	slashOut := cfg.roleWriter(cfg.Stdout, cfg.Profile, "slash")
	names := cfg.Run.ProviderNames()
	resolved := resolveByNameOrIndex(target, names)
	if resolved == "" {
		fmt.Fprintf(slashOut, "genie: no such provider: %s (available: %s)\n", target, strings.Join(names, ", "))
		return
	}
	if err := cfg.Run.SwitchProvider(resolved); err != nil {
		fmt.Fprintf(slashOut, "%s\n", err)
		return
	}
	fmt.Fprintf(slashOut, "provider: %s (model: %s)\n", cfg.Run.Provider(), cfg.Run.Model())
}

// listModels prints the active provider's model catalog, marking the current
// model. A catalog failure degrades to the active model alone.
func listModels(ctx context.Context, cfg *Config) {
	slashOut := cfg.roleWriter(cfg.Stdout, cfg.Profile, "slash")
	models, err := activeCatalog(ctx, cfg)
	if err != nil {
		// Degrade: show the active model. Streaming still runs on it.
		fmt.Fprintf(cfg.roleWriter(cfg.Stderr, cfg.StderrProfile, "error"), "Error: fetching model catalog: %v\n", err)
		fmt.Fprintln(slashOut, "Available models:")
		fmt.Fprintf(slashOut, "  1: * %s\n", cfg.Run.Model())
		fmt.Fprintf(slashOut, "\nCurrent: %s\n", cfg.Run.Model())
		return
	}
	fmt.Fprintln(slashOut, "Available models:")
	modelIDs := make([]string, len(models))
	for i, m := range models {
		marker := "  "
		if m.ID == cfg.Run.Model() {
			marker = "* "
		}
		modelIDs[i] = m.ID
		fmt.Fprintf(slashOut, "%s%d: %s\n", marker, i+1, m.ID)
	}
	fmt.Fprintf(slashOut, "\nCurrent: %s\n", cfg.Run.Model())
}

// setModel switches the run model, validating it against the active
// provider's catalog.
func setModel(ctx context.Context, target string, cfg *Config) {
	slashOut := cfg.roleWriter(cfg.Stdout, cfg.Profile, "slash")
	models, err := activeCatalog(ctx, cfg)
	if err != nil {
		fmt.Fprintf(cfg.roleWriter(cfg.Stderr, cfg.StderrProfile, "error"), "Error: fetching model catalog: %v\n", err)
		return
	}
	modelIDs := make([]string, len(models))
	for i, m := range models {
		modelIDs[i] = m.ID
	}
	resolved := resolveByNameOrIndex(target, modelIDs)
	if resolved == "" {
		fmt.Fprintf(slashOut, "genie: no such model: %s\n", target)
		return
	}
	cfg.Run.SetModel(resolved)
	fmt.Fprintf(slashOut, "model: %s\n", resolved)
}

// activeCatalog returns the active provider's model catalog from the run's
// provider source.
func activeCatalog(ctx context.Context, cfg *Config) ([]llm.Model, error) {
	return cfg.Run.ProviderCatalog(ctx)
}

// listAgents prints the available agents and marks the current one.
func listAgents(cfg *Config) {
	slashOut := cfg.roleWriter(cfg.Stdout, cfg.Profile, "slash")
	reg := cfg.Run.AgentReg()
	if reg == nil {
		fmt.Fprintln(slashOut, "no agents configured")
		return
	}
	names := reg.List()
	if len(names) == 0 {
		fmt.Fprintln(slashOut, "no agents configured")
		return
	}
	cur := cfg.Run.CurrentAgent()
	fmt.Fprintln(slashOut, "Available agents:")
	for i, name := range names {
		marker := "  "
		if cur != nil && cur.Name == name {
			marker = "* "
		}
		def, _ := reg.Get(name)
		modelStr := ""
		if def != nil && def.Model != "" {
			modelStr = fmt.Sprintf("  model: %s", def.Model)
		}
		toolsStr := ""
		if def != nil && def.Tools != nil {
			toolsStr = fmt.Sprintf("  tools: %s", strings.Join(def.Tools, ", "))
		}
		fmt.Fprintf(slashOut, "%s%d: %s%s%s\n", marker, i+1, name, modelStr, toolsStr)
	}
	if cur != nil {
		fmt.Fprintf(slashOut, "\nCurrent: %s\n", cur.Name)
	} else {
		fmt.Fprintln(slashOut, "\nCurrent: (default)")
	}
}

// switchAgent activates the named agent on the run: its tool subset becomes
// the active registry and its [permissions] base replaces the global base
// wholly.
func switchAgent(target string, cfg *Config) {
	slashOut := cfg.roleWriter(cfg.Stdout, cfg.Profile, "slash")
	reg := cfg.Run.AgentReg()
	if reg == nil {
		fmt.Fprintln(cfg.roleWriter(cfg.Stderr, cfg.StderrProfile, "error"), "no agents configured")
		return
	}
	names := reg.List()
	resolved := resolveByNameOrIndex(target, names)
	if resolved == "" {
		fmt.Fprintf(slashOut, "genie: no such agent: %s\n", target)
		return
	}
	if _, err := cfg.Run.SwitchAgent(resolved); err != nil {
		fmt.Fprintf(slashOut, "genie: %v\n", err)
		return
	}
	resolvedAgent := cfg.Run.CurrentAgent()
	toolsStr := ""
	if resolvedAgent.Tools != nil {
		toolsStr = fmt.Sprintf(", tools: %s", strings.Join(resolvedAgent.Tools, ", "))
	}
	modelStr := ""
	if resolvedAgent.Model != "" {
		modelStr = fmt.Sprintf(" (model: %s)", resolvedAgent.Model)
	}
	fmt.Fprintf(slashOut, "switched to %s%s%s\n", resolvedAgent.Name, modelStr, toolsStr)
}

// handlePluginCommand routes /<plugin>[:<command>] [args...] to the plugin command source.
// It returns true when the command was handled (hit or miss).
func handlePluginCommand(line string, cmds plugin.CommandSource, cfg *Config) bool {
	// Parse colon-separated plugin command: /plugin[:command] [args...]
	rest := strings.TrimPrefix(line, "/")
	// Split on first space to separate command path from args
	cmdPath, args, _ := strings.Cut(rest, " ")
	args = strings.TrimSpace(args)

	// Split command path on colon
	pathParts := strings.Split(cmdPath, ":")

	// Handle bare plugin command (just /plugin or /plugin:)
	pluginName := strings.ToLower(pathParts[0])
	var command string
	if len(pathParts) >= 2 {
		command = pathParts[1]
	}

	pluginOut := cfg.roleWriter(cfg.Stdout, cfg.Profile, "plugin")

	if command == "" {
		return handlePluginBare(pluginName, cmds, cfg, pluginOut)
	}

	result, err := cmds.RunCommand(pluginName, command, args)
	if err != nil {
		fmt.Fprintf(pluginOut, "%s\n", formatPluginError(pluginName, command, err))
		return true
	}

	if result.Text != "" {
		fmt.Fprintln(pluginOut, result.Text)
	} else if result.Data != nil {
		b, err := json.Marshal(result.Data)
		if err != nil {
			fmt.Fprintf(cfg.Stderr, "Error: %v\n", err)
		} else {
			fmt.Fprintln(pluginOut, string(b))
		}
	}
	return true
}

// handlePluginBare handles a bare /<plugin> by showing curated help or listing
// the plugin's commands.
func handlePluginBare(pluginName string, cmds plugin.CommandSource, cfg *Config, pluginOut io.Writer) bool {
	text, err := cmds.Help(pluginName, "")
	if err == nil && text != "" {
		fmt.Fprintln(pluginOut, text)
		return true
	}

	cmds2, err := cmds.ListCommands(pluginName)
	if err != nil {
		fmt.Fprintf(pluginOut, "%s\n", formatPluginError(pluginName, "", err))
		return true
	}
	if len(cmds2) == 0 {
		fmt.Fprintf(pluginOut, "%s has no commands\n", pluginName)
		return true
	}
	fmt.Fprintf(pluginOut, "%s commands:\n", pluginName)
	for _, c := range cmds2 {
		fmt.Fprintf(pluginOut, "  %s  %s\n", c.Name, c.Description)
	}
	return true
}

// formatPluginError produces a user-facing message for plugin command errors.
func formatPluginError(pluginName, command string, err error) string {
	switch {
	case errors.Is(err, plugin.ErrUnknownPlugin):
		return fmt.Sprintf("unknown command: /%s (try /help)", pluginName)
	case errors.Is(err, plugin.ErrPluginInactive):
		return fmt.Sprintf("plugin %s is not active", pluginName)
	case errors.Is(err, plugin.ErrUnknownCommand):
		return fmt.Sprintf("%s: no such command: %s", pluginName, command)
	default:
		return fmt.Sprintf("%s: %v", pluginName, err)
	}
}

// printPluginCommandsHelp prints a plugin-commands section for /help, grouped
// per plugin (name + one-line description per command). A plugin whose hooks
// the circuit breaker has tripped is labelled with the events it is out of:
// breaker state is process-lifetime, so a session that starts with a plugin
// already tripped is degraded from its first turn with no new notice, and
// /help is the only place the user can go looking.
func printPluginCommandsHelp(cmds plugin.CommandSource, out io.Writer) {
	fmt.Fprintln(out, "")
	fmt.Fprintln(out, "Plugin commands:")
	for _, name := range cmds.Plugins() {
		list, err := cmds.ListCommands(name)
		if err != nil {
			continue
		}
		fmt.Fprintf(out, "  %s%s\n", name, trippedLabel(cmds.TrippedHooks(name)))
		for _, c := range list {
			fmt.Fprintf(out, "  /%s:%s  %s\n", name, c.Name, c.Description)
		}
	}
}

// trippedLabel renders the breaker annotation for a plugin's block, or "" when
// the plugin is participating on every event it declared.
func trippedLabel(events []string) string {
	if len(events) == 0 {
		return ""
	}
	return "  [hooks disabled: " + strings.Join(events, ", ") + "]"
}

// resolveByNameOrIndex takes a target string and a list of names, and returns the
// matching name. Target can be a 1-based index (e.g., "1") or a name. Returns
// empty string if not found.
func resolveByNameOrIndex(target string, names []string) string {
	if target == "" {
		return ""
	}
	// Try as 1-based index first
	if idx, err := strconv.Atoi(target); err == nil {
		if idx >= 1 && idx <= len(names) {
			return names[idx-1]
		}
		return ""
	}
	// Try as name
	for _, name := range names {
		if name == target {
			return name
		}
	}
	return ""
}

// fileNames returns a comma-separated list of file paths from a batch's files.
func fileNames(files []ledger.File) string {
	names := make([]string, len(files))
	for i, f := range files {
		names[i] = f.Path
	}
	return strings.Join(names, ", ")
}

// handleChanges handles the /changes slash command.
func handleChanges(args string, cfg *Config, sessionID string) {
	slashOut := cfg.roleWriter(cfg.Stdout, cfg.Profile, "slash")
	args = strings.TrimSpace(args)
	if args == "" {
		batches, err := ledger.LoadBatches(cfg.SessionDir, sessionID)
		if err != nil {
			fmt.Fprintf(cfg.Stderr, "Error: %v\n", err)
			return
		}
		if len(batches) == 0 {
			fmt.Fprintln(slashOut, "no changes")
			return
		}
		for _, b := range batches {
			totalDelta := 0
			for _, f := range b.Files {
				totalDelta += f.Delta.Added + f.Delta.Removed
			}
			fmt.Fprintf(slashOut, "%03d  %s  %d lines  %s\n",
				b.Seq, b.Time, totalDelta, fileNames(b.Files))
		}
		return
	}

	id, err := strconv.Atoi(args)
	if err != nil {
		fmt.Fprintf(slashOut, "genie: invalid change id: %s\n", args)
		return
	}
	batch, err := ledger.LoadBatchByID(cfg.SessionDir, sessionID, id)
	if err != nil {
		fmt.Fprintf(cfg.Stderr, "Error: %v\n", err)
		return
	}
	if batch == nil {
		fmt.Fprintf(slashOut, "genie: no such change id: %d\n", id)
		return
	}
	for _, f := range batch.Files {
		fmt.Fprintf(slashOut, "--- %s (%s)\n", f.Path, f.Ops)
		fmt.Fprintf(slashOut, "+++ delta: +%d/-%d\n", f.Delta.Added, f.Delta.Removed)
		if strings.Contains(f.Diff, "[binary]") {
			fmt.Fprintln(slashOut, "[binary file]")
		} else if strings.Contains(f.Diff, "[truncated") {
			fmt.Fprintf(slashOut, "%s\n", f.Diff)
		} else {
			fmt.Fprint(slashOut, f.Diff)
		}
		fmt.Fprintln(slashOut)
	}
}

// handleTask shows the active task and its lifecycle record.
func handleTask(cfg *Config) {
	slashOut := cfg.roleWriter(cfg.Stdout, cfg.Profile, "slash")
	state := cfg.Run.TaskState()
	active := state.Get()
	if active == nil {
		fmt.Fprintln(slashOut, "no active task")
		return
	}

	fmt.Fprintf(slashOut, "Active Task: %s\n", active.Task.ID)
	fmt.Fprintf(slashOut, "Title:       %s\n", active.Task.Title)
	fmt.Fprintf(slashOut, "Type:        %s\n", active.Task.Type)
	fmt.Fprintf(slashOut, "Labels:      %v\n", active.Task.Labels)
	fmt.Fprintf(slashOut, "Claimed at:  %s\n", active.ClaimedAt.Format(time.RFC3339))

	// Progress checkpoints (from task.progress, og-wm7.1.4)
	fmt.Fprintf(slashOut, "Progress checkpoints: (not yet implemented — see og-wm7.1.4)\n")

	// Lifecycle history from session transcript markers
	fmt.Fprintf(slashOut, "Lifecycle history:\n")
	sess := cfg.Run.Session()
	if sess != nil {
		lines, err := sess.Lines()
		if err != nil {
			fmt.Fprintf(slashOut, "  (error reading session: %v)\n", err)
		} else {
			found := false
			for _, ln := range lines {
				if meta, ok := ln.Metadata["task_state"]; ok {
					found = true
					fmt.Fprintf(slashOut, "  %s\n", meta)
				}
			}
			if !found {
				fmt.Fprintf(slashOut, "  (no task state markers in transcript)\n")
			}
		}
	}
}

// handleCopilotCommand handles /copilot:auth:login|status [--host <domain>].
func handleCopilotCommand(ctx context.Context, subPath, args string, cfg *Config) {
	// Parse subcommand path: auth:login or auth:status
	subParts := strings.Split(subPath, ":")
	if len(subParts) < 2 || subParts[0] != "auth" {
		fmt.Fprintln(cfg.Stdout, "Usage: /copilot:auth:login|status [--host <domain>]")
		return
	}

	subcmd := subParts[1]
	host := "github.com"
	// Parse --host from args
	argParts := strings.Fields(args)
	for i := 0; i < len(argParts); i++ {
		if argParts[i] == "--host" && i+1 < len(argParts) {
			host = argParts[i+1]
			i++
		}
	}

	slashOut := cfg.roleWriter(cfg.Stdout, cfg.Profile, "slash")

	switch subcmd {
	case "login":
		handleCopilotLogin(ctx, host, cfg, slashOut)
	case "status":
		handleCopilotStatus(host, cfg, slashOut)
	default:
		fmt.Fprintf(slashOut, "unknown copilot auth command: %s (try login|status)\n", subcmd)
	}
}

// handleCopilotLogin runs the device-flow login for the given host.
func handleCopilotLogin(ctx context.Context, host string, cfg *Config, slashOut io.Writer) {
	fmt.Fprintf(slashOut, "Starting device-flow login for %s...\n", host)

	// Use a timeout context for the device flow initiation
	deviceFlowCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	dcr, err := copilot.StartDeviceFlow(deviceFlowCtx, host)
	if err != nil {
		fmt.Fprintf(cfg.Stderr, "Error: failed to start device flow: %v\n", err)
		return
	}

	fmt.Fprintf(slashOut, "\nOpen %s and enter code: %s\n\n", dcr.VerificationURI, dcr.UserCode)

	// Try to open browser
	if err := copilot.OpenBrowser(dcr.VerificationURI); err != nil {
		fmt.Fprintf(slashOut, "(Could not open browser automatically: %v)\n", err)
	}

	fmt.Fprint(slashOut, "Waiting for authorization...")

	tr, err := copilot.PollForToken(ctx, host, dcr.DeviceCode, dcr.Interval)
	if err != nil {
		fmt.Fprintf(slashOut, "\nError: %v\n", err)
		return
	}

	fmt.Fprint(slashOut, "\n")

	// Fetch user info
	ui, err := copilot.FetchUserInfo(ctx, host, tr.AccessToken)
	if err != nil {
		fmt.Fprintf(cfg.Stderr, "Warning: got token but failed to fetch user info: %v\n", err)
		ui = &copilot.UserInfo{Login: "unknown"}
	}

	// Write to credential store
	xdgDataHome := copilot.DefaultXDGDataHome()
	if err := copilot.WriteOAuthToken(xdgDataHome, host, tr.AccessToken, ui.Login); err != nil {
		fmt.Fprintf(cfg.Stderr, "Error: failed to write credentials: %v\n", err)
		return
	}

	fmt.Fprintf(slashOut, "Logged in as %s on %s\n", ui.Login, host)
	fmt.Fprintf(slashOut, "Credentials stored at %s/copilot/credentials.json\n", xdgDataHome)
}

// handleCopilotStatus shows the credential status for the given host.
func handleCopilotStatus(host string, cfg *Config, slashOut io.Writer) {
	xdgDataHome := copilot.DefaultXDGDataHome()
	path := copilot.StorePath(xdgDataHome)

	data, err := os.ReadFile(path)
	if err != nil {
		fmt.Fprintf(slashOut, "No credentials found at %s\n", path)
		return
	}

	var store copilot.CredentialsFile
	if err := json.Unmarshal(data, &store); err != nil {
		fmt.Fprintf(cfg.Stderr, "Error: failed to parse credentials: %v\n", err)
		return
	}

	entry, ok := store.Hosts[host]
	if !ok {
		fmt.Fprintf(slashOut, "No credentials for host %s\n", host)
		return
	}

	fmt.Fprintf(slashOut, "Host: %s\n", host)
	fmt.Fprintf(slashOut, "User: %s\n", entry.User)
	fmt.Fprintf(slashOut, "Updated: %s\n", entry.UpdatedAt)
	if entry.OAuthToken != "" {
		// Show only prefix for security
		token := entry.OAuthToken
		if len(token) > 8 {
			token = token[:8] + "..."
		}
		fmt.Fprintf(slashOut, "OAuth Token: %s\n", token)
	}
}

// handleAuto starts the autonomous frontier loop.
func handleAuto(ctx context.Context, cfg *Config) {
	slashOut := cfg.roleWriter(cfg.Stdout, cfg.Profile, "slash")

	// Check if task tools are enabled
	if !cfg.Run.TaskState().HasActive() && !cfg.Cfg.TaskTools.Enable {
		fmt.Fprintln(slashOut, "task_tools not enabled in config; cannot run autonomous loop")
		return
	}

	// Create loop config from run config
	loopCfg := loop.DefaultLoopConfig()
	if cfg.Cfg.Loop.RefixAttempts > 0 {
		loopCfg.RefixAttempts = cfg.Cfg.Loop.RefixAttempts
	}
	if cfg.Cfg.Loop.EmptyFrontierAction != "" {
		loopCfg.EmptyFrontierAction = cfg.Cfg.Loop.EmptyFrontierAction
	}
	if cfg.Cfg.Loop.EscalationLabel != "" {
		loopCfg.EscalationLabel = cfg.Cfg.Loop.EscalationLabel
	}
	if cfg.Cfg.Loop.MaxTasksPerRun > 0 {
		loopCfg.MaxTasksPerRun = cfg.Cfg.Loop.MaxTasksPerRun
	}
	loopCfg.PreferReadyForAgent = cfg.Cfg.Loop.PreferReadyForAgent
	loopCfg.ReadyForAgentLabel = cfg.Cfg.Loop.ReadyForAgentLabel
	loopCfg.ReadyForHumanLabel = cfg.Cfg.Loop.ReadyForHumanLabel
	loopCfg.TaskStateClaimed = cfg.Cfg.Loop.TaskStateClaimed
	loopCfg.TaskStateProgress = cfg.Cfg.Loop.TaskStateProgress
	loopCfg.TaskStateGate = cfg.Cfg.Loop.TaskStateGate
	loopCfg.TaskStateResolve = cfg.Cfg.Loop.TaskStateResolve
	loopCfg.SkipTaskTypes = cfg.Cfg.Loop.SkipTaskTypes

	// Create a simple reporter that prints to the slash output
	reporter := &loopReporter{out: slashOut}

	// Create and run the loop driver with streaming output
	driver := loop.NewStandardLoopDriver(cfg.Run, loopCfg, reporter, cfg.Stdout, cfg.Stderr)

	fmt.Fprintln(slashOut, "Starting autonomous frontier loop... (press Ctrl+C to interrupt and inject prompt)")

	// Set up interrupt handling for prompt injection
	interruptCh := make(chan os.Signal, 1)
	signal.Notify(interruptCh, os.Interrupt)
	defer signal.Stop(interruptCh)

	// Run the driver in a goroutine so we can handle interrupts
	type runResult struct {
		report *loop.LoopReport
		err    error
	}
	resultCh := make(chan runResult, 1)

	runCtx, runCancel := context.WithCancel(ctx)
	go func() {
		report, err := driver.Run(runCtx)
		resultCh <- runResult{report: report, err: err}
	}()

	// Handle interrupts for prompt injection
	for {
		select {
		case <-interruptCh:
			// User pressed Ctrl+C - interrupt current turn and prompt for injection
			fmt.Fprintln(slashOut, "\n[interrupted] Enter prompt to inject (empty to resume):")
			runCancel() // Cancel current turn

			// Read user input for injection
			stdinReader := io.NopCloser(cfg.Stdin)
			rl, err := readline.NewEx(&readline.Config{
				Stdin:  stdinReader,
				Stdout: cfg.Stdout,
				Stderr: cfg.Stderr,
				Prompt: "inject> ",
			})
			if err != nil {
				fmt.Fprintf(slashOut, "Error creating input reader: %v\n", err)
				runCtx, runCancel = context.WithCancel(ctx)
				continue
			}

			injectedPrompt, err := rl.Readline()
			rl.Close()
			if err != nil {
				// EOF or error - resume loop
				fmt.Fprintln(slashOut, "Resuming...")
				runCtx, runCancel = context.WithCancel(ctx)
				continue
			}

			injectedPrompt = strings.TrimSpace(injectedPrompt)
			if injectedPrompt == "" {
				fmt.Fprintln(slashOut, "Resuming...")
				runCtx, runCancel = context.WithCancel(ctx)
				continue
			}

			// Run a turn with the injected prompt
			fmt.Fprintf(slashOut, "[injected] %s\n", injectedPrompt)
			router := newInterruptRouter()
			runTurn(runCtx, cfg, injectedPrompt, router)

			// Restart the driver with a new context
			runCtx, runCancel = context.WithCancel(ctx)
			go func() {
				report, err := driver.Run(runCtx)
				resultCh <- runResult{report: report, err: err}
			}()

		case result := <-resultCh:
			if result.err != nil {
				fmt.Fprintf(slashOut, "Loop error: %v\n", result.err)
				return
			}
			printLoopReport(slashOut, *result.report)
			return
		case <-ctx.Done():
			runCancel()
			return
		}
	}
}

// loopReporter implements loop.Reporter to print progress to the REPL.
type loopReporter struct {
	out io.Writer
}

func (r *loopReporter) OnStateChange(state loop.LoopState, taskID string) {
	if taskID != "" {
		fmt.Fprintf(r.out, "[%s] %s\n", state, taskID)
	} else {
		fmt.Fprintf(r.out, "[%s]\n", state)
	}
}

func (r *loopReporter) OnTaskClaimed(task *tasktools.Task) {
	fmt.Fprintf(r.out, "  Claimed: %s (%s)\n", task.ID, task.Title)
}

func (r *loopReporter) OnTaskProgress(taskID string, record tasktools.ProgressRecord) {
	fmt.Fprintf(r.out, "  Progress [%s]: %s\n", taskID, record.Summary)
}

func (r *loopReporter) OnGateResult(taskID string, result gates.GateResult) {
	if len(result.Failed) > 0 {
		fmt.Fprintf(r.out, "  Gates FAILED for %s:\n", taskID)
		for _, fg := range result.Failed {
			fmt.Fprintf(r.out, "    - %s: %s\n", fg.Name, fg.EvidenceGap)
		}
	} else {
		fmt.Fprintf(r.out, "  Gates PASSED for %s: %s\n", taskID, strings.Join(result.Passed, ", "))
	}
}

func (r *loopReporter) OnTaskResolved(result loop.TaskResult) {
	fmt.Fprintf(r.out, "  RESOLVED: %s (%s) - gates: %s\n", result.TaskID, result.Title, strings.Join(result.GatesPassed, ", "))
	if len(result.FollowUpTickets) > 0 {
		fmt.Fprintf(r.out, "    Follow-ups: %s\n", strings.Join(result.FollowUpTickets, ", "))
	}
}

func (r *loopReporter) OnTaskEscalated(taskID string, reason string) {
	fmt.Fprintf(r.out, "  ESCALATED: %s - %s\n", taskID, reason)
}

func (r *loopReporter) OnFrontierEmpty() {
	fmt.Fprintln(r.out, "  Frontier empty")
}

func (r *loopReporter) OnReport(report loop.LoopReport) {
	printLoopReport(r.out, report)
}

func (r *loopReporter) OnError(err error) {
	fmt.Fprintf(r.out, "  ERROR: %v\n", err)
}

// printLoopReport prints the final loop report.
func printLoopReport(out io.Writer, report loop.LoopReport) {
	fmt.Fprintln(out, "\n=== Autonomous Loop Report ===")
	fmt.Fprintf(out, "Duration: %v\n", report.TotalDuration.Round(time.Second))
	fmt.Fprintf(out, "Tasks completed: %d\n", len(report.TasksCompleted))
	fmt.Fprintf(out, "Tasks escalated: %d\n", len(report.TasksEscalated))
	fmt.Fprintf(out, "Frontier empty: %v\n", report.FrontierEmpty)

	if len(report.TasksCompleted) > 0 {
		fmt.Fprintln(out, "\nCompleted tasks:")
		for _, t := range report.TasksCompleted {
			status := "✓"
			if !t.Success {
				status = "✗"
			}
			fmt.Fprintf(out, "  %s %s (%s) - gates: %s\n", status, t.TaskID, t.Title, strings.Join(t.GatesPassed, ", "))
		}
	}

	if len(report.TasksEscalated) > 0 {
		fmt.Fprintln(out, "\nEscalated tasks:")
		for _, t := range report.TasksEscalated {
			fmt.Fprintf(out, "  ⚠ %s (%s) - %s\n", t.TaskID, t.Title, t.Error)
		}
	}

	if len(report.Suggestions) > 0 {
		fmt.Fprintln(out, "\nSuggestions:")
		for _, s := range report.Suggestions {
			fmt.Fprintf(out, "  - %s\n", s)
		}
	}

	if report.EscalatedToHuman {
		fmt.Fprintln(out, "\n[Loop stopped: escalated to human]")
	} else if report.FrontierEmpty {
		fmt.Fprintln(out, "\n[Loop stopped: frontier empty]")
	}
}

// handleNew handles the /new command with optional flags and prompt.
// /new [--agent <name>] [--model <id>] [--handoff [<path>]] [<prompt>]
func handleNew(ctx context.Context, args string, cfg *Config) error {
	slashOut := cfg.roleWriter(cfg.Stdout, cfg.Profile, "slash")

	// Parse flags and prompt
	agentName := ""
	modelID := ""
	handoffPath := ""
	handoffAuto := false
	prompt := ""

	// Parse flags manually since we need to handle the prompt which can contain dashes
	tokens := strings.Fields(args)
	for i := 0; i < len(tokens); i++ {
		tok := tokens[i]
		switch tok {
		case "--agent":
			if i+1 >= len(tokens) {
				return fmt.Errorf("--agent requires a name")
			}
			agentName = tokens[i+1]
			if strings.HasPrefix(agentName, "@") {
				return fmt.Errorf("use bare name for persistent agent switch (e.g. --agent spec-auth-flow); use @name <prompt> for one-shot")
			}
			i++
		case "--model":
			if i+1 >= len(tokens) {
				return fmt.Errorf("--model requires an id")
			}
			modelID = tokens[i+1]
			i++
		case "--handoff":
			if i+1 < len(tokens) && !strings.HasPrefix(tokens[i+1], "-") {
				handoffPath = tokens[i+1]
				i++
			} else {
				handoffAuto = true
			}
		default:
			// First non-flag token starts the prompt
			prompt = strings.Join(tokens[i:], " ")
			break
		}
	}

	// Resolve handoff brief if requested
	var handoffBrief string
	if handoffAuto || handoffPath != "" {
		var briefPath string
		if handoffAuto {
			// Find newest brief-N.md in current session directory
			sessDir := filepath.Join(cfg.Cfg.SessionDir, cfg.Run.Session().ID)
			matches, err := filepath.Glob(filepath.Join(sessDir, "brief-*.md"))
			if err != nil || len(matches) == 0 {
				return fmt.Errorf("no brief files found in %s (expected brief-N.md)", sessDir)
			}
			// Sort to get newest (by name: brief-1.md, brief-2.md, etc.)
			sort.Strings(matches)
			briefPath = matches[len(matches)-1]
		} else {
			briefPath = handoffPath
		}
		content, err := os.ReadFile(briefPath)
		if err != nil {
			return fmt.Errorf("read brief %s: %w", briefPath, err)
		}
		handoffBrief = string(content)
		// Print the prepended brief to stdout so user sees what ships
		slashOut = cfg.roleWriter(cfg.Stdout, cfg.Profile, "slash")
		fmt.Fprintln(slashOut, "--- Handoff brief ---")
		fmt.Fprint(slashOut, handoffBrief)
		fmt.Fprintln(slashOut, "---")
	}

	// Resolve agent if requested (validate before creating new session)
	if agentName != "" {
		if _, err := cfg.Run.SwitchAgent(agentName); err != nil {
			return fmt.Errorf("agent %q: %w", agentName, err)
		}
	}

	// Resolve model if requested
	if modelID != "" {
		// Validate model exists in current provider's catalog
		currentProvider := cfg.Run.Provider()
		if currentProvider == "" {
			return errors.New("no provider selected")
		}
		providers := cfg.Cfg.Providers
		providerConfig, ok := providers[currentProvider]
		if !ok {
			return fmt.Errorf("provider %q not configured", currentProvider)
		}
		found := false
		for _, m := range providerConfig.Models {
			if m == modelID {
				found = true
				break
			}
		}
		if !found {
			return fmt.Errorf("no such model: %s (available: %s)", modelID, strings.Join(providerConfig.Models, ", "))
		}
	}

	// All validation passed, now create new session
	sess, err := cfg.Run.NewSession()
	if err != nil {
		return fmt.Errorf("create session: %w", err)
	}

	// Apply agent and model to the new session
	if agentName != "" {
		if _, err := cfg.Run.SwitchAgent(agentName); err != nil {
			return fmt.Errorf("apply agent: %w", err)
		}
	}
	if modelID != "" {
		cfg.Run.SetModel(modelID)
	}

	// Build the full prompt (handoff brief + user prompt)
	fullPrompt := ""
	if handoffBrief != "" {
		fullPrompt = handoffBrief + "\n\n---\n\n" + prompt
	} else {
		fullPrompt = prompt
	}

	// Print session info
	slashOut = cfg.roleWriter(cfg.Stdout, cfg.Profile, "slash")
	reportParts := []string{fmt.Sprintf("new session: %s", sess.ID)}
	if agentName != "" {
		reportParts = append(reportParts, fmt.Sprintf("agent %s", agentName))
	}
	if modelID != "" {
		reportParts = append(reportParts, fmt.Sprintf("model %s", modelID))
	}
	if handoffAuto || handoffPath != "" {
		briefName := "brief (newest)"
		if handoffPath != "" {
			briefName = filepath.Base(handoffPath)
		}
		reportParts = append(reportParts, fmt.Sprintf("brief %s", briefName))
	}
	fmt.Fprintln(slashOut, strings.Join(reportParts, ", "))

	// If prompt provided, run it as first turn
	if fullPrompt != "" {
		err = cfg.Run.Turn(ctx, fullPrompt, cfg.Stdout, cfg.Stderr)
	}

	return nil
}
