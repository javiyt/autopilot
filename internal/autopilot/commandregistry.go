package autopilot

// The Telegram command registry (issue #128): the single authoritative list
// of supported commands. The SAME registry drives (a) /help generation,
// (b) Telegram's native command menu via setMyCommands and (c) the
// consistency guard tests that compare it against the actual dispatch
// switches — so adding a command means updating this registry only.
//
// Telegram constraints respected here (validated, never just documented):
//   - command names are 1-32 chars, lowercase, no spaces;
//   - descriptions are at most 256 chars;
//   - at most 100 commands are registered per scope.
//
// The registry never replaces authorization: handleCommand and
// routeRegistryCommand keep their own access checks, and menu visibility is
// cosmetic — discovering a command still requires being allowed to run it.

import (
	"fmt"
	"strings"
)

// Telegram Bot API limits (bots/api#setmycommands).
const (
	TelegramCommandNameMax        = 32
	TelegramCommandDescriptionMax = 256
	TelegramCommandMenuMax        = 100
)

// BotCommand is one Telegram BotCommand menu entry.
type BotCommand struct {
	Command     string `json:"command"`
	Description string `json:"description"`
}

// CommandSpec is one authoritative registry entry.
type CommandSpec struct {
	// Name is the bare command name WITHOUT the leading slash.
	Name string
	// ArgLabel is the syntax suffix used in help ("[model number]").
	ArgLabel string
	// HelpLabel overrides the generated "/name <arg>" help label (e.g. the
	// registry-wide "/status all" variants and grouped help rows).
	HelpLabel string
	// Short is the per-command description: Telegram menu text (<=256).
	Short string
	// GroupShort replaces Short on the FIRST row of a shared help group
	// ("/pause, /resume: ...").
	Group string
	// GroupShort is the description used for a grouped help row.
	GroupShort string
	// Usage is the full usage syntax shown by usage guidance.
	Usage string
	// Args documents the argument requirement (human readable).
	Args string
	// Category is the registry category (status, execution, models,
	// inference, registry, chat, diagnostics).
	Category string
	// RequiresArgs marks commands that cannot run without arguments; bare
	// invocation replies with Usage + examples instead of mutating state.
	RequiresArgs bool
	// HelpHidden keeps a command out of the generated /help BODY (the help
	// command itself: it is meta). It is still registered in the menu.
	HelpHidden bool
	// MultiOnly marks registry-wide (Supervisor-owned) commands: they are
	// never advertised by a standalone runner and only registered by the
	// owning controller (Supervisor syncs with admin=true).
	MultiOnly bool
	// Enabled is the feature flag: nil means always available. Disabled
	// features are never advertised in the native command menu.
	Enabled func(a *App) bool
}

// runnerCommandSpecs is the authoritative single-runner command list, in
// help order. Grouped rows reproduce the established help contract exactly
// ("/pause, /resume", "/usage, /budget, /providers").
func runnerCommandSpecs() []CommandSpec {
	return []CommandSpec{
		{Name: "begin", ArgLabel: "<repo> [milestone]",
			Short: "start manual work on specific repo/milestone",
			Usage: "/begin <repo> [milestone]", Args: "repo (owner/name), optional milestone",
			Category: "execution", RequiresArgs: true},
		{Name: "status", Short: "current issue",
			Usage: "/status", Args: "none", Category: "status"},
		{Name: "mainhealth", Short: "post-merge CI watchdog status (issue #75); /mainhealth resume overrides an incident (recorded)",
			Usage: "/mainhealth [resume]", Args: "optional resume override",
			Category: "diagnostics",
			Enabled:  func(a *App) bool { return a.mainHealthEnabled() }},
		{Name: "models", Short: "available models",
			Usage: "/models", Args: "none", Category: "models"},
		{Name: "use", ArgLabel: "<investigate|plan|verify|implement|review|chat|triage> <number>",
			Short: "change model",
			Usage: "/use <role> <model number>", Args: "role and 1-based model number",
			Category: "models", RequiresArgs: true,
			Enabled: func(a *App) bool { return len(a.cfg.AllowedModels) > 0 }},
		{Name: "chat", Short: "pause and enter read-only diagnostic chat (subsequent text is a question)",
			Usage: "/chat", Args: "none", Category: "chat"},
		{Name: "ask", ArgLabel: "<question>", Short: "one read-only answer",
			Usage: "/ask <question>", Args: "a question", Category: "chat", RequiresArgs: true},
		{Name: "exit", Short: "exit chat mode",
			Usage: "/exit", Args: "none", Category: "chat"},
		{Name: "fix", ArgLabel: "<prompt>", Short: "send recovery instruction and retry blocked issue",
			Usage: "/fix <prompt>", Args: "recovery instruction", Category: "execution", RequiresArgs: true},
		{Name: "retry", Short: "retry blocked phase",
			Usage: "/retry", Args: "none", Category: "execution"},
		{Name: "close", Short: "close the current issue with an investigation comment (only after an investigation reports the work is ALREADY DONE)",
			Usage: "/close", Args: "none; requires a pending already-done decision",
			Category: "issue"},
		{Name: "reinvestigate", ArgLabel: "[model number]",
			Short: "investigate an already-done issue again (bare: same model; <number>: a different model)",
			Usage: "/reinvestigate [model number]", Args: "optional model number",
			Category: "issue"},
		{Name: "pause", Group: "control", GroupShort: "pause/resume between stages",
			Short: "pause between stages",
			Usage: "/pause [project]", Args: "optional project id (multi-project)",
			Category: "execution"},
		{Name: "resume", Group: "control",
			Short: "resume between stages",
			Usage: "/resume [project]", Args: "optional project id (multi-project)",
			Category: "execution"},
		{Name: "skip", Short: "skip current blocked issue",
			Usage: "/skip", Args: "none", Category: "execution"},
		{Name: "reset", Short: "clear manual repo/milestone config and resume auto-discover mode",
			Usage: "/reset", Args: "none", Category: "execution"},
		{Name: "usage", Group: "reports", GroupShort: "usage, cloud budget and inference health reports (issue #114)",
			Short: "usage report",
			Usage: "/usage", Args: "none", Category: "inference"},
		{Name: "budget", Group: "reports", Short: "cloud budget status",
			Usage: "/budget", Args: "none", Category: "inference"},
		{Name: "providers", Group: "reports", Short: "inference provider health",
			Usage: "/providers", Args: "none", Category: "inference"},
		{Name: "metrics", ArgLabel: "[issue number|all]",
			Short: "read-only complexity/risk outcome metrics per issue (issue #127)",
			Usage: "/metrics [issue number|all]", Args: "optional issue number or all",
			Category: "diagnostics"},
		{Name: "cloud", ArgLabel: "on|off",
			Short: "allow/deny cloud inference for this project (privacy override; never widens configured scope)",
			Usage: "/cloud on|off", Args: "on or off", Category: "inference", RequiresArgs: true},
		// /help is meta: registered in the menu, never listed in its own body.
		{Name: "help", Short: "command list", HelpHidden: true,
			Usage: "/help", Args: "none", Category: "diagnostics"},
	}
}

// registryCommandSpecs is the authoritative registry-wide (Supervisor-owned)
// command list. These are NEVER advertised by a standalone runner; the owning
// controller registers them with admin=true. HelpLabel keeps the grouped
// variants ("/status all") distinct from the per-project commands.
func registryCommandSpecs() []CommandSpec {
	return []CommandSpec{
		{Name: "projects", Short: "list every project (issue, phase, paused/blocked, backend pool)",
			Usage: "/projects", Args: "none", Category: "registry", MultiOnly: true},
		{Name: "status", HelpLabel: "/status all", Short: "full registry status",
			Usage: "/status all", Args: "all", Category: "registry", MultiOnly: true},
		{Name: "select", ArgLabel: "<id>", Short: "set your default project for unqualified commands",
			Usage: "/select <id>", Args: "project id", Category: "registry", RequiresArgs: true, MultiOnly: true},
		{Name: "pause", HelpLabel: "/pause all", Short: "pause every project (asks for confirmation)",
			Usage: "/pause all", Args: "all", Category: "registry", MultiOnly: true},
		{Name: "resume", HelpLabel: "/resume all", Short: "resume every project",
			Usage: "/resume all", Args: "all", Category: "registry", MultiOnly: true},
		{Name: "add", ArgLabel: "<alias> <owner/repo>", Short: "register and start a project at runtime (no restart)",
			Usage: "/add <alias> <owner/repo>", Args: "alias and repo", Category: "registry", RequiresArgs: true, MultiOnly: true},
		{Name: "stop", ArgLabel: "<id>", Short: "archive a project (state kept; not relaunched on restart)",
			Usage: "/stop <id>", Args: "project id", Category: "registry", RequiresArgs: true, MultiOnly: true},
		{Name: "start", ArgLabel: "<id>", Short: "resume an archived project (no restart)",
			Usage: "/start <id>", Args: "project id", Category: "registry", RequiresArgs: true, MultiOnly: true},
		{Name: "remove", ArgLabel: "<id> [purge]", Short: "archive a project; purge deletes its state tree after confirmation",
			Usage: "/remove <id> [purge]", Args: "project id, optional purge", Category: "registry", RequiresArgs: true, MultiOnly: true},
		{Name: "inspect", ArgLabel: "<id>", Short: "show one project's durable registry record (state, origin, definition)",
			Usage: "/inspect <id>", Args: "project id", Category: "registry", RequiresArgs: true, MultiOnly: true},
		{Name: "priority", ArgLabel: "[<id> <int|reset>]",
			Short: "show effective priorities (drain order) or set/clear a runtime priority override (no restart; future selection)",
			Usage: "/priority [<id> <int|reset>]", Args: "optional project id and priority",
			Category: "registry", MultiOnly: true},
		{Name: "scheduler", ArgLabel: "<parallel|priority_drain|default>",
			Short: "show the scheduling mode, drain order, active project, next candidate and last switch",
			Usage: "/scheduler [<mode>]", Args: "optional scheduling mode",
			Category: "registry", MultiOnly: true},
		{Name: "queue", Short: "per-project queue classification (runnable/blocked/empty/unknown) with freshness when probed",
			Usage: "/queue", Args: "none", Category: "registry", MultiOnly: true},
		{Name: "nextproject", Short: "request a safe yield from the current project (stops at the next checkpoint; the slot advances)",
			Usage: "/nextproject", Args: "none", Category: "registry", MultiOnly: true},
	}
}

// label renders the help label for a registry-wide spec (HelpLabel wins).
func (c CommandSpec) label() string {
	if c.HelpLabel != "" {
		return c.HelpLabel
	}
	if c.ArgLabel == "" {
		return "/" + c.Name
	}
	return "/" + c.Name + " " + c.ArgLabel
}

// helpLabel renders the help label for a runner spec.
func (c CommandSpec) helpLabel() string {
	if c.HelpLabel != "" {
		return c.HelpLabel
	}
	if c.ArgLabel == "" {
		return "/" + c.Name
	}
	return "/" + c.Name + " " + c.ArgLabel
}

// CommandSpecs returns the authoritative specs this deployment owns: every
// runner command, plus the registry-wide commands in multi-project mode.
func (a *App) CommandSpecs() []CommandSpec {
	specs := runnerCommandSpecs()
	if a.multiMode {
		specs = append(specs, registryCommandSpecs()...)
	}
	return specs
}

// HelpText builds the /help reply from the authoritative registry: the
// single-project contract stays byte-identical (grouped rows "/pause,
// /resume" and "/usage, /budget, /providers"), and multi-project mode
// appends the registry-wide line — now generated from the registry itself,
// so it can never drift from implemented handlers.
func (a *App) HelpText() string {
	var b strings.Builder
	b.WriteString("Commands:\n")
	specs := runnerCommandSpecs()
	for i := 0; i < len(specs); {
		s := specs[i]
		if s.HelpHidden {
			i++
			continue
		}
		short := s.Short
		if s.GroupShort != "" {
			short = s.GroupShort
		}
		if s.Group != "" {
			// Grouped row: "/a, /b: shared description".
			var labels []string
			j := i
			for j < len(specs) && specs[j].Group == s.Group {
				labels = append(labels, specs[j].helpLabel())
				j++
			}
			fmt.Fprintf(&b, "%s: %s\n", strings.Join(labels, ", "), short)
			i = j
			continue
		}
		fmt.Fprintf(&b, "%s: %s\n", s.helpLabel(), short)
		i++
	}
	if a.multiMode {
		b.WriteString("\nMulti-project: append the project id as the last word (e.g. /pause alpha). Registry commands: ")
		var labels []string
		for _, s := range registryCommandSpecs() {
			labels = append(labels, s.label())
		}
		b.WriteString(strings.Join(labels, ", ") + ".")
	}
	return strings.TrimRight(b.String(), "\n")
}

// CommandMenu builds the Telegram native command menu from the registry:
// feature-gated, constraint-validated and de-duplicated (a runner command
// shadows its registry-wide alias of the same name — the menu entry is one
// command name, and dispatch already routes the variants). admin=true is
// ONLY passed by the owning controller (the Supervisor): a standalone runner
// must never advertise commands it cannot execute.
func CommandMenu(a *App, admin bool) []BotCommand {
	seen := map[string]bool{}
	var menu []BotCommand
	add := func(c CommandSpec, description string) {
		if seen[c.Name] || len(c.Name) == 0 || len(c.Name) > TelegramCommandNameMax {
			return
		}
		if strings.ToLower(c.Name) != c.Name || strings.ContainsAny(c.Name, " \t/@") {
			return // Telegram requires lowercase, single-word names.
		}
		if len(description) > TelegramCommandDescriptionMax {
			description = description[:TelegramCommandDescriptionMax]
		}
		seen[c.Name] = true
		menu = append(menu, BotCommand{Command: c.Name, Description: description})
	}
	for _, s := range runnerCommandSpecs() {
		if s.Enabled != nil && !s.Enabled(a) {
			continue // disabled features are never advertised
		}
		short := s.Short
		if s.GroupShort != "" {
			short = s.GroupShort
		}
		add(s, short)
	}
	if admin {
		for _, s := range registryCommandSpecs() {
			add(s, s.Short)
		}
	}
	if len(menu) > TelegramCommandMenuMax {
		menu = menu[:TelegramCommandMenuMax]
	}
	return menu
}

// CommandUsageGuidance renders the usage/examples reply for a command
// selected from the native menu without its required arguments: usage
// syntax plus the argument contract, so selecting a parameterized command
// guides instead of guessing (and never mutates state).
func CommandUsageGuidance(name string) (string, bool) {
	for _, s := range append(runnerCommandSpecs(), registryCommandSpecs()...) {
		if s.Name == strings.TrimPrefix(name, "/") {
			return fmt.Sprintf("Usage: %s\nArguments: %s", s.Usage, s.Args), true
		}
	}
	return "", false
}
