// Package commands is the Go port of @deepseek-ai/dsh-commands: a
// plugin-owned human-command registry shared by interactive UI
// adapters. Plugins register commands with a name, description,
// optional input hint, and an abortable handler. An interactive UI
// resolves the command via `ctx.commands.execute(...)` and the
// registry appends `command/run` + `command/done` log-only events
// around the handler call (no model message is created).
//
// Design notes (vs dsh):
//   - Global scope only: dsh supports per-agent scoped shadowing via
//     `agent.ctx`-mounted command plugins. go-harness has no agent
//     ctx model yet — global registration suffices for the shipped
//     /feedback and /compact commands. A scoped view can be added
//     when the agent layer arrives.
//   - No image attachments: the registry requires `input.images ===
//     true` for image admission. go-harness has no attachment store
//     yet; commands that declare images fail admission today. Future
//     work when P1-16 lands.
//   - No Remote `@Remote` annotation: Go doesn't have decorators;
//     `commands.list` + `commands.execute` are registered as Typert
//     endpoints by `host/typert/controllers/session-controller`
//     (mirroring dsh's typert-spine contract).
package commands

import "go-harness/core/session"

// PluginName is the cordis plugin name (dsh: 'commands').
const PluginName = "commands"

// ServiceName is the cordis service key (dsh ctx.commands).
const ServiceName = "commands"

// ResultKind is the discriminated outcome of one command run.
type ResultKind string

const (
	ResultSuccess ResultKind = "success"
	ResultError   ResultKind = "error"
)

// CommandInputDescriptor is the optional free-form input hint
// advertised to capable clients (dsh CommandInputDescriptor).
type CommandInputDescriptor struct {
	Hint string `json:"hint"`
}

// CommandDescriptor is the discovery shape (no handler; safe to
// expose over the wire). Mirrors dsh CommandDescriptor.
type CommandDescriptor struct {
	Name        string                  `json:"name"`
	Description string                  `json:"description"`
	Input       *CommandInputDescriptor `json:"input,omitempty"`
}

// CommandResult is the handler's settled outcome (dsh CommandResult).
type CommandResult struct {
	Kind           ResultKind `json:"kind"`
	Text           string     `json:"text,omitempty"`
	SourceEventSeq int64      `json:"sourceEventSeq,omitempty"`
}

// CommandInvocation is the payload passed to one registered handler
// (dsh CommandInvocation). The handler owns its own grammar for
// `RawInput`; attachments are not yet supported. The Session pointer
// is supplied by the registry (same Session the registry appends
// command/run + command/done to) so handlers can record their own
// domain events.
type CommandInvocation struct {
	CommandID   string
	RawInput    string
	SessionID   string
	Session     *session.Session
	Attachments []any // reserved for P1-16; always empty today
}

// CommandDefinition is what a plugin passes to Register.
type CommandDefinition struct {
	Name        string
	Description string
	Input       *CommandInputDescriptor
	RecordInput *bool // nil → defaults to true
	Handler     func(inv CommandInvocation) (CommandResult, error)
}

// CommandExecution is the wire shape returned by Execute.
type CommandExecution struct {
	CommandID string        `json:"commandId"`
	Result    CommandResult `json:"result"`
}

// ParseResult is the parsed slash command (dsh ParsedCommand).
type ParseResult struct {
	Name     string
	RawInput string
}
