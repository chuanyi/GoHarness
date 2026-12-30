package shell

import (
	"fmt"
	"strings"
)

// Render markers surfaced to the model (dsh tool-bash render.ts).
const (
	MarkerExitCode  = "[exit code: %d]"
	MarkerSignal    = "[killed by signal: %s]"
	MarkerTimedOut  = "[timed out after %dms]"
	MarkerStopped   = "[stopped: %s]"
	MarkerTruncated = "[output truncated; full output: %s]"
	MarkerStderr    = "[stderr]"
)

// streamText appends the truncation notice (with the full-output spill
// path) to a stream's text.
func streamText(o CollectedOutput) string {
	if !o.Truncated {
		return o.Text
	}
	path := o.SpillPath
	if path == "" {
		path = "(unavailable)"
	}
	return o.Text + "\n" + fmt.Sprintf(MarkerTruncated, path)
}

// RenderResult shapes one finished run into the text the model sees
// (dsh renderResult): stdout, then a marked stderr section, then the
// status markers, each on its own line. Non-zero exits are reported,
// not errored. The exit marker is last (the frontend's parseExitStatus
// anchors there) and omitted for a clean exit 0.
func RenderResult(r Result) string {
	return RenderResultStopped(r, "")
}

// RenderResultStopped is RenderResult for a run a kill from outside the
// call stopped (a human's job kill): the reason tells the model not to
// retry.
func RenderResultStopped(r Result, stopped string) string {
	body := streamText(r.Stdout)
	if errText := streamText(r.Stderr); errText != "" {
		if body != "" && !strings.HasSuffix(body, "\n") {
			body += "\n"
		}
		body += MarkerStderr + "\n" + errText
	}
	if body == "" {
		body = "(no output)"
	}
	var markers []string
	if r.TimedOut {
		markers = append(markers, fmt.Sprintf(MarkerTimedOut, r.TimeoutMs))
	}
	if stopped != "" {
		markers = append(markers, fmt.Sprintf(MarkerStopped, stopped))
	}
	switch {
	case r.Signal != "":
		markers = append(markers, fmt.Sprintf(MarkerSignal, r.Signal))
	case r.ExitCode != 0:
		markers = append(markers, fmt.Sprintf(MarkerExitCode, r.ExitCode))
	}
	if len(markers) == 0 {
		return body
	}
	if !strings.HasSuffix(body, "\n") {
		body += "\n"
	}
	return body + strings.Join(markers, "\n")
}

// RenderPromoted shapes a foreground call that stopped waiting (dsh
// renderPromoted): the output captured so far, then the still-running
// marker and the job hand-off guidance.
func RenderPromoted(jobID string, timeoutMs int64, output string) string {
	body := output
	if body != "" && !strings.HasSuffix(body, "\n") {
		body += "\n"
	}
	return body + fmt.Sprintf("[still running after %dms; moved to background job %s]\n", timeoutMs, jobID) +
		"The command keeps running in the background. You will be notified when it finishes; " +
		"read newer output with job_output, stop it with job_kill."
}
