package mcpclient

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sync"
	"sync/atomic"
)

// Transport is the minimal JSON-RPC 2.0 over stdio shape the supervisor
// needs from an MCP transport. The full official go-sdk
// (github.com/modelcontextprotocol/go-sdk) supplies the production-grade
// implementation; this file provides a thin self-contained stdio transport
// that lets the package compile and be unit-tested without adding a new
// dependency at this commit.
//
// One Transport owns one child process (stdio) or one HTTP session
// (streamable-http). Callers create via NewStdioTransport /
// NewStreamableHTTPTransport; Close is idempotent.
type Transport interface {
	// Send writes one JSON-RPC message to the transport. It MUST be safe
	// to call concurrently with Recv (the official MCP SDK does this via
	// distinct goroutines).
	Send(ctx context.Context, msg json.RawMessage) error
	// Recv reads the next JSON-RPC message. It returns io.EOF when the
	// transport is closed cleanly.
	Recv(ctx context.Context) (json.RawMessage, error)
	// Close releases the transport (terminates child process or closes
	// HTTP session). Idempotent.
	Close() error
}

// stdioTransport wraps an os/exec.Cmd with newline-delimited JSON-RPC I/O
// over stdin/stdout. stderr is captured separately for diagnostics.
//
// Wire framing: each message is a single line of JSON terminated by '\n'
// (JSON-RPC 2.0 over stdio per MCP spec 2025-06-18). The transport does
// NOT validate message structure; the JSON-RPC layer handles that.
type stdioTransport struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stdout *bufio.Reader

	// pending: writes are serialized through writeMu; the MCP SDK allows
	// concurrent Send + Recv so we do not gate writes on read.
	writeMu sync.Mutex

	// scan: stdout scanner is a single goroutine consumer; reads are
	// serialized through readMu + a channel.
	readMu sync.Mutex
	closed atomic.Bool
}

// NewStdioTransport spawns `command` with `args` and returns a connected
// stdio Transport. The child environment starts from the scrubbed ambient
// parent env (drop credential-shaped names + ambient DSH_*) plus the
// configured `extra` map (overrides win).
//
// `cwd` defaults to the current working directory when empty. `extra` may
// be nil.
//
// The returned Transport is wired but NOT initialized (no MCP handshake
// yet); the supervisor layer calls Send/Recv to drive initialize /
// notifications/initialized / tools/list.
func NewStdioTransport(command string, args []string, env map[string]string, cwd string) (Transport, error) {
	if command == "" {
		return nil, errors.New("mcp-client: stdio transport requires a non-empty command")
	}
	if cwd == "" {
		if d, err := os.Getwd(); err == nil {
			cwd = d
		}
	}
	// Expand `${VAR}` / `$VAR` against the host ambient env so the
	// cordis.yml example `env: { MINIMAX_API_KEY: '${MY_KEY}' }` works
	// without users having to export the variable into a different name.
	cmd := exec.Command(command, args...)
	cmd.Env = mergeChildEnv(expandEnvMap(env))
	cmd.Dir = cwd

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("mcp-client: stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, fmt.Errorf("mcp-client: stdout pipe: %w", err)
	}
	// Capture stderr for diagnostics; we don't surface it on the wire.
	cmd.Stderr = os.Stderr

	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		return nil, fmt.Errorf("mcp-client: spawn %q: %w", command, err)
	}

	return &stdioTransport{
		cmd:    cmd,
		stdin:  stdin,
		stdout: bufio.NewReader(stdout),
	}, nil
}

// Send writes one JSON-RPC message followed by a newline (dsh parity:
// JSON-RPC 2.0 over stdio uses newline-delimited frames).
func (t *stdioTransport) Send(ctx context.Context, msg json.RawMessage) error {
	if t.closed.Load() {
		return errors.New("mcp-client: send on closed transport")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	t.writeMu.Lock()
	defer t.writeMu.Unlock()
	// Use a single Write call so the bytes are not interleaved across
	// concurrent Send calls under the writeMu.
	_, err := t.stdin.Write(append(append([]byte{}, msg...), '\n'))
	return err
}

// Recv reads one newline-delimited JSON message from stdout. Returns
// io.EOF when the child process closes stdout cleanly.
func (t *stdioTransport) Recv(ctx context.Context) (json.RawMessage, error) {
	if t.closed.Load() {
		return nil, io.EOF
	}
	t.readMu.Lock()
	defer t.readMu.Unlock()
	type result struct {
		line []byte
		err  error
	}
	done := make(chan result, 1)
	go func() {
		line, err := t.stdout.ReadBytes('\n')
		done <- result{line, err}
	}()
	select {
	case <-ctx.Done():
		// We cannot interrupt the blocking ReadBytes call without
		// closing the underlying pipe (which forces a broken-pipe error
		// in the reader goroutine). Closing the transport lets that
		// error surface and Recv returns io.EOF cleanly next call.
		_ = t.Close()
		return nil, ctx.Err()
	case r := <-done:
		if r.err != nil {
			if errors.Is(r.err, io.EOF) {
				return nil, io.EOF
			}
			return nil, r.err
		}
		// Trim trailing newline and any trailing whitespace.
		line := r.line
		for len(line) > 0 && (line[len(line)-1] == '\n' || line[len(line)-1] == '\r' || line[len(line)-1] == ' ') {
			line = line[:len(line)-1]
		}
		if len(line) == 0 {
			// Empty line: skip and recurse to await the next frame.
			return t.Recv(ctx)
		}
		return json.RawMessage(append([]byte{}, line...)), nil
	}
}

// Close terminates the child process (SIGTERM-equivalent via Process.Kill)
// and closes the I/O pipes. Idempotent. Does NOT wait for the process to
// exit; the supervisor's waitForClose loop handles that with a timeout.
func (t *stdioTransport) Close() error {
	if !t.closed.CompareAndSwap(false, true) {
		return nil
	}
	if t.stdin != nil {
		_ = t.stdin.Close()
	}
	// Best-effort kill. The supervisor enforces a close timeout via
	// GENERATION_CLOSE_TIMEOUT_MS; if the process is wedged we report
	// it but do not block here.
	if t.cmd != nil && t.cmd.Process != nil {
		_ = t.cmd.Process.Kill()
	}
	return nil
}

// Wait blocks until the child process exits and returns the exit error.
func (t *stdioTransport) Wait() error {
	if t.cmd == nil {
		return nil
	}
	return t.cmd.Wait()
}

// Pid returns the OS process ID of the child (or 0 if not yet started).
// Useful for diagnostics in logs.
func (t *stdioTransport) Pid() int {
	if t.cmd == nil || t.cmd.Process == nil {
		return 0
	}
	return t.cmd.Process.Pid
}
