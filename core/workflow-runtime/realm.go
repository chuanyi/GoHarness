package workflowruntime

import (
	"fmt"
	"reflect"
	"strings"

	"github.com/dop251/goja"

	"go-harness/core/workflow"
)

// materializeResult converts the script's terminal return value into a
// plain Go value safe to ship as WorkflowResult.Value.
//
// We must do the JSON.stringify inside the source VM because goja
// values cannot cross runtime boundaries (an attempt to call
// vm.ToValue(val) in a different VM yields "Illegal runtime
// transition of an Object"). The round-trip parses back via a fresh
// VM's JSON.parse — the parsed result is plain Go data only.
func materializeResult(vm *goja.Runtime, val goja.Value) (any, error) {
	if val == nil || goja.IsUndefined(val) || goja.IsNull(val) {
		return nil, nil
	}
	// Quick rejection: functions don't survive JSON round-trip.
	if val.ExportType().Kind() == reflect.Func {
		return nil, workflow.NewWorkflowError(workflow.ErrCodeResultUnserializable,
			"the workflow's return value is a function — only JSON-serializable objects/arrays/scalars are allowed")
	}
	if err := vm.Set("__v", val); err != nil {
		return nil, workflow.NewWorkflowError(workflow.ErrCodeResultUnserializable,
			"the workflow's return value could not be set for serialization: "+err.Error())
	}
	raw, err := vm.RunString("JSON.stringify(__v)")
	if err != nil {
		return nil, workflow.NewWorkflowError(workflow.ErrCodeResultUnserializable,
			"the workflow's return value is not plain JSON data — "+err.Error()+
				". Return only JSON-serializable objects/arrays/scalars.")
	}
	s, ok := raw.Export().(string)
	if !ok {
		return nil, fmt.Errorf("materializeResult: JSON.stringify returned %T", raw.Export())
	}
	if s == "" || s == "null" {
		return nil, nil
	}
	return parseJSON(s)
}

// parseJSON uses a fresh VM to parse JSON bytes into a Go value. The
// result is plain data only (no goja.Object references survive).
func parseJSON(s string) (any, error) {
	vm := goja.New()
	parsed, err := vm.RunString("JSON.parse(" + jsonQuote(s) + ")")
	if err != nil {
		return nil, fmt.Errorf("JSON.parse: %w", err)
	}
	return parsed.Export(), nil
}

// jsonQuote JSON-escapes a string into a JS string literal.
func jsonQuote(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, c := range s {
		switch c {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			if c < 0x20 {
				fmt.Fprintf(&b, `\u%04x`, c)
			} else {
				b.WriteRune(c)
			}
		}
	}
	b.WriteByte('"')
	return b.String()
}
