// Package sse parses Server-Sent Events streams in the OpenAI-compatible
// shape: `data:` lines, optional `event:`/`id:`/`retry:` fields, blank-line
// frame separation, and the terminal `data: [DONE]` marker (handled by
// callers). Line endings may be LF or CRLF; comment lines (`:`) are ignored.
package sse

import (
	"bufio"
	"context"
	"errors"
	"io"
	"strconv"
	"strings"
)

// Event is one decoded SSE frame.
type Event struct {
	// Event is the value of the `event:` field, when present.
	Event string
	// Data joins every `data:` line of the frame with "\n" (the SSE spec
	// concatenation; a frame's last data line carries no trailing newline).
	Data string
	// ID is the value of the `id:` field, when present.
	ID string
	// Retry is the value of the `retry:` field, when present and valid.
	Retry int
}

// Parse reads frames from r until EOF and emits each one via emit. An emit
// error stops the scan and is returned.
func Parse(r io.Reader, emit func(Event) error) error {
	br := bufio.NewReader(r)
	var (
		lines []string
		data  []string
		ev    Event
	)
	flush := func() error {
		if len(data) == 0 && ev.Event == "" && ev.ID == "" && ev.Retry == 0 {
			ev = Event{}
			return nil
		}
		ev.Data = strings.Join(data, "\n")
		err := emit(ev)
		ev, data = Event{}, nil
		return err
	}
	for {
		line, err := br.ReadString('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			if errors.Is(err, context.Canceled) {
				return context.Canceled
			}
			if errors.Is(err, context.DeadlineExceeded) {
				return context.DeadlineExceeded
			}
			return errors.New("sse: 网络中断，请检查连接")
		}
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			// Blank line: frame boundary.
			if len(lines) > 0 || len(data) > 0 || ev.Event != "" || ev.ID != "" {
				if ferr := flush(); ferr != nil {
					return ferr
				}
			}
			lines = nil
			if errors.Is(err, io.EOF) {
				return nil
			}
			continue
		}
		lines = append(lines, line)
		if strings.HasPrefix(line, ":") {
			continue // comment
		}
		field, value, ok := strings.Cut(line, ":")
		if !ok {
			continue // line without a colon carries no field
		}
		value = strings.TrimPrefix(value, " ")
		switch field {
		case "data":
			data = append(data, value)
		case "event":
			ev.Event = value
		case "id":
			ev.ID = value
		case "retry":
			if n, perr := strconv.Atoi(value); perr == nil {
				ev.Retry = n
			}
		}
		if errors.Is(err, io.EOF) {
			return flush()
		}
	}
}
