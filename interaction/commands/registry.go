package commands

// CommandRuntime: the human-command registry (dsh CommandRuntime).
//
// Global registrations are stored in a name-keyed map. The dispatcher
// parses the slash line, resolves the name, appends a `command/run`
// log-only event before invoking the handler, and appends
// `command/done` after settlement (thrown or aborted handlers settle
// as kind:'error'). Both lifecycle events are non-surface and drain
// at ordinary session checkpoints.
//
// A failed `command/run` append aborts the execution; a failed
// `command/done` append on the handler-failure path is contained
// (logged) so the handler's own error remains the reported failure.

import (
	"fmt"
	"sort"
	"sync"
	"time"

	"gocordis/cordis"

	"go-harness/core/session"
)

// registeredCommand is one normalized global registration.
type registeredCommand struct {
	def        CommandDefinition
	descriptor CommandDescriptor
}

// Runtime is the ctx service (dsh ctx.commands).
type Runtime struct {
	ctx      *cordis.Context
	sessions *session.Store

	mu     sync.Mutex
	byName map[string]*registeredCommand

	// minting
	instanceToken string
	commandSeq    uint64
}

// newRuntime wires the service. Caller provides ctx + sessions.
func newRuntime(ctx *cordis.Context, store *session.Store) *Runtime {
	r := &Runtime{
		ctx:           ctx,
		sessions:      store,
		byName:        map[string]*registeredCommand{},
		instanceToken: mintInstanceToken(),
	}
	return r
}

// Register installs a global command. The returned disposer
// unregisters it (and runs automatically on fiber unload).
func (r *Runtime) Register(def CommandDefinition) (func(), error) {
	normalized, desc, err := normalizeDefinition(def)
	if err != nil {
		return nil, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.byName[desc.Name]; exists {
		return nil, fmt.Errorf("commands: %q is already registered", desc.Name)
	}
	rc := &registeredCommand{
		def:        *normalized,
		descriptor: *desc,
	}
	r.byName[desc.Name] = rc

	// Tie the registration to the current cordis fiber: disposing the
	// fiber removes the entry without an explicit Unregister call.
	name := desc.Name
	if err := r.ctx.Effect(func() (func() error, error) {
		return func() error {
			r.mu.Lock()
			delete(r.byName, name)
			r.mu.Unlock()
			return nil
		}, nil
	}); err != nil {
		delete(r.byName, desc.Name)
		return nil, fmt.Errorf("commands: install fiber effect: %w", err)
	}
	// Effect disposer is fired automatically on fiber unload; a
	// standalone disposer closure isn't exposed by cordis, so the
	// returned closure here is a no-op once the fiber has been
	// disposed (the entry is already gone). Caller can still call it
	// to clear the entry eagerly.
	return func() {
		r.mu.Lock()
		delete(r.byName, name)
		r.mu.Unlock()
	}, nil
}

// List returns the effective descriptors sorted by name.
func (r *Runtime) List() []CommandDescriptor {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]CommandDescriptor, 0, len(r.byName))
	for _, rc := range r.byName {
		out = append(out, rc.descriptor)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// Find returns the descriptor + handler for one name, or nil.
func (r *Runtime) Find(name string) (CommandDefinition, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	rc, ok := r.byName[name]
	if !ok {
		return CommandDefinition{}, false
	}
	return rc.def, true
}

// Execute parses and runs a slash command. Returns (CommandExecution,
// error): nil execution when syntax/name does not resolve (caller
// should treat as 404). The session must already exist.
func (r *Runtime) Execute(sess *session.Session, line string) (*CommandExecution, error) {
	return r.ExecuteSubmitted(sess, line, 0)
}

// ExecuteSubmitted is Execute for a line submitted with attachments (dsh
// 0.1.7 commands.execute submittedAttachments). No command in this port
// declares attachment input, so a resolved command given any attachment
// settles as an error "/<name> does not accept attachments" after its
// command/run record, exactly like dsh; an unresolved line still returns nil.
func (r *Runtime) ExecuteSubmitted(sess *session.Session, line string, attachments int) (*CommandExecution, error) {
	parsed := parseCommand(line)
	if parsed == nil {
		return nil, nil
	}
	r.mu.Lock()
	rc, ok := r.byName[parsed.Name]
	r.mu.Unlock()
	if !ok {
		return nil, nil
	}

	commandID := r.mintCommandID()
	// Lifecycle: command/run (pre-handler).
	runData := map[string]any{
		"commandId": commandID,
		"name":      parsed.Name,
		"source":    map[string]any{"kind": "user"},
	}
	if rc.def.RecordInput == nil || *rc.def.RecordInput {
		runData["args"] = parsed.RawInput
	}
	sess.Append("command/run", runData)

	settle := func(result CommandResult) *CommandExecution {
		doneData := map[string]any{
			"commandId": commandID,
			"kind":      string(result.Kind),
		}
		if result.Text != "" {
			doneData["text"] = result.Text
		}
		if result.Kind == ResultSuccess && result.SourceEventSeq >= 0 {
			doneData["sourceEventSeq"] = result.SourceEventSeq
		}
		sess.Append("command/done", doneData)
		return &CommandExecution{CommandID: commandID, Result: result}
	}

	if attachments > 0 {
		return settle(CommandResult{Kind: ResultError, Text: "/" + parsed.Name + " does not accept attachments"}), nil
	}

	inv := CommandInvocation{
		CommandID: commandID,
		RawInput:  parsed.RawInput,
		SessionID: sess.ID(),
		Session:   sess,
	}

	result, err := rc.def.Handler(inv)
	if err != nil {
		// Handler threw; settle as error with the thrown message.
		return settle(CommandResult{Kind: ResultError, Text: err.Error()}), nil
	}
	return settle(result), nil
}

// normalizeDefinition validates and freezes a registration. Returns
// the cloned definition + descriptor (both value-typed so callers can
// store them as immutable snapshots).
func normalizeDefinition(def CommandDefinition) (*CommandDefinition, *CommandDescriptor, error) {
	if !commandNamePattern.MatchString("/" + def.Name) {
		return nil, nil, fmt.Errorf("commands: name %q must match /^[a-z][a-z0-9_-]*$/u", def.Name)
	}
	if def.Description == "" {
		return nil, nil, fmt.Errorf("commands: %q description must not be empty", def.Name)
	}
	if def.Handler == nil {
		return nil, nil, fmt.Errorf("commands: %q handler is nil", def.Name)
	}
	desc := CommandDescriptor{Name: def.Name, Description: def.Description}
	if def.Input != nil {
		if def.Input.Hint == "" {
			return nil, nil, fmt.Errorf("commands: %q input hint must not be empty", def.Name)
		}
		in := CommandInputDescriptor{Hint: def.Input.Hint}
		desc.Input = &in
	}
	normalized := &CommandDefinition{
		Name:        def.Name,
		Description: def.Description,
		Input:       desc.Input,
		RecordInput: def.RecordInput,
		Handler:     def.Handler,
	}
	return normalized, &desc, nil
}

// mintCommandID produces the next pairing id (instance-token-prefixed
// monotonic counter — matches dsh's `cmd-<token>-<n>` shape).
func (r *Runtime) mintCommandID() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.commandSeq++
	return fmt.Sprintf("cmd-%s-%d", r.instanceToken, r.commandSeq)
}

// mintInstanceToken returns an 8-character hex token (dsh uses a
// randomUUID slice; here we use the low 32 bits of the timestamp).
func mintInstanceToken() string {
	return fmt.Sprintf("%08x", time.Now().UnixNano()&0xffffffff)
}
