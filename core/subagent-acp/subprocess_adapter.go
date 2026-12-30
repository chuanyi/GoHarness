package subagentacp

import (
	"context"

	"go-harness/host/subprocess"
)

// subprocessChild adapts a real subprocess.Handle to the package-local
// acpChild interface. dsh parity: the only fields run.go touches are the
// stdio channels, the pid, the done outcome, and the escalation verbs.
type subprocessChild struct {
	h subprocess.Handle
}

func (s *subprocessChild) Stdin() interface {
	Write([]byte) (int, error)
	Close() error
} {
	return s.h.Stdin()
}

func (s *subprocessChild) Stdout() interface {
	Read([]byte) (int, error)
} {
	return s.h.Stdout()
}

func (s *subprocessChild) Pid() int { return s.h.PID() }

func (s *subprocessChild) Done() <-chan ChildOutcome {
	out := make(chan ChildOutcome, 1)
	go func() {
		oc := <-s.h.Done()
		out <- ChildOutcome{ExitCode: oc.ExitCode, Signal: nilString(oc.Signal)}
		close(out)
	}()
	return out
}

func (s *subprocessChild) Terminate(graceMs int) {
	// The subprocess seam already owns the SIGTERM→SIGKILL escalation;
	// graceMs is reserved for tests that drive the fakes.
	_ = graceMs
	s.h.Terminate()
}

func (s *subprocessChild) WaitForExit() error {
	if s.h.WaitForExit(context.Background()) {
		return nil
	}
	return errChildDidNotExit
}

func nilString(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// errChildDidNotExit is returned by WaitForExit when the subprocess seam
// reports the child did not exit before its context. dsh parity: the
// caller surfaces this through AcpRunFailure's Stage="teardown".
var errChildDidNotExit = &acpRunFailure{facts: failureFacts{Stage: stageTeardown, Category: categoryUnknown}, cause: errAbortedBeforeStart}

// spawnFromSubprocess is the production wiring: convert a spawnRequest
// (the package-local shape) into a real subprocess.SpawnSpec, run it
// through the subprocess seam, and adapt the handle to acpChild.
//
// dsh parity: stdin/stdout piped for ACP JSON-RPC framing; stderr
// inherited so diagnostic lines surface on the parent terminal; the
// configured env merges on top of the seam's scrubbed parent env.
func spawnFromSubprocess(rt subprocess.Runtime) func(spawnRequest) (acpChild, error) {
	return func(req spawnRequest) (acpChild, error) {
		h, err := rt.Spawn(subprocess.SpawnSpec{
			Argv: req.Argv,
			Cwd:  req.Cwd,
			Stdio: subprocess.Stdio{
				Stdin:  subprocess.StdinDisposition{Mode: subprocess.StdinPipe},
				Stdout: subprocess.OutputDisposition{Mode: subprocess.OutputPipe},
				Stderr: subprocess.OutputDisposition{Mode: subprocess.OutputInherit},
			},
			GraceMs: req.GraceMs,
			Env:     envMap(req.Env),
		})
		if err != nil {
			return nil, err
		}
		return &subprocessChild{h: h}, nil
	}
}

// envMap converts a slice of "K=V" strings back into a map for the
// subprocess.SpawnSpec.Env shape. Order is irrelevant because the seam
// merges with the scrubbed parent env.
func envMap(slice []string) map[string]string {
	if len(slice) == 0 {
		return nil
	}
	out := make(map[string]string, len(slice))
	for _, kv := range slice {
		for i := 0; i < len(kv); i++ {
			if kv[i] == '=' {
				out[kv[:i]] = kv[i+1:]
				break
			}
		}
	}
	return out
}
