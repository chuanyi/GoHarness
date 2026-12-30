// JSON Schema enforced-subset validation (the Go port of dsh-tools/
// json-schema.ts): accepts any JSON root, an annotation-only schema for
// unconstrained JSON, one scalar `type`, object properties/required/boolean
// additionalProperties, array items, type-correct scalar enum/const, and
// exact-one oneOf. Unsupported or misplaced keywords reject rather than
// being accepted without enforcement; callers that require an object root
// use AssertObjectJsonSchema (subagent/workflow structured outputs).
//
// Go adaptation: values arrive as losslessjson.Value (plain Go values with
// json.Number), so the TS realm-boundary guards collapse to type checks;
// diagnostics are byte-equivalent strings.
package tools

import (
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"

	"go-harness/util/losslessjson"
)

// Schema types accepted by the enforced subset.
const (
	schemaTypeObject  = "object"
	schemaTypeArray   = "array"
	schemaTypeString  = "string"
	schemaTypeNumber  = "number"
	schemaTypeInteger = "integer"
	schemaTypeBoolean = "boolean"
	schemaTypeNull    = "null"
)

var schemaTypes = []string{
	schemaTypeObject, schemaTypeArray, schemaTypeString, schemaTypeNumber,
	schemaTypeInteger, schemaTypeBoolean, schemaTypeNull,
}

var constraintKeywords = map[string]bool{
	"type": true, "oneOf": true, "properties": true, "required": true,
	"additionalProperties": true, "items": true, "enum": true, "const": true,
}

var annotationKeywords = map[string]bool{
	"description": true, "title": true, "default": true, "examples": true,
}

var oneOfSiblingKeywords = []string{
	"properties", "required", "additionalProperties", "items", "enum", "const",
}

var scalarSchemaTypes = map[string]bool{
	schemaTypeString: true, schemaTypeNumber: true, schemaTypeInteger: true,
	schemaTypeBoolean: true, schemaTypeNull: true,
}

// JsonSchemaError is a schema outside the enforced subset (dsh
// JsonSchemaError, code UNSUPPORTED_SCHEMA).
type JsonSchemaError struct {
	Violations []string
}

func (e *JsonSchemaError) Error() string {
	return "unsupported JSON schema: " + strings.Join(e.Violations, "; ")
}

func isRecord(v losslessjson.Value) bool {
	_, ok := v.(map[string]any)
	return ok
}

func isArray(v losslessjson.Value) bool {
	_, ok := v.([]any)
	return ok
}

// isJsonNumber reports a finite lossless JSON number, excluding negative
// zero (dsh isJsonNumber).
func isJsonNumber(v losslessjson.Value) bool {
	switch n := v.(type) {
	case jsonNumber:
		f, err := strconv.ParseFloat(string(n), 64)
		return err == nil && !math.IsInf(f, 0) && !math.IsNaN(f) && !(f == 0 && math.Signbit(f))
	case float64:
		return !math.IsInf(n, 0) && !math.IsNaN(n) && !(n == 0 && math.Signbit(n))
	default:
		return false
	}
}

// jsonNumber is json.Number (aliased to keep the type checks local).
type jsonNumber = json.Number

// scalarMatches reports whether a value satisfies one scalar schema type
// (dsh scalarMatches).
func scalarMatches(schemaType string, v losslessjson.Value) bool {
	switch schemaType {
	case schemaTypeString:
		_, ok := v.(string)
		return ok
	case schemaTypeNumber:
		return isJsonNumber(v)
	case schemaTypeInteger:
		if !isJsonNumber(v) {
			return false
		}
		switch n := v.(type) {
		case jsonNumber:
			f, err := strconv.ParseFloat(string(n), 64)
			return err == nil && f == math.Trunc(f)
		case float64:
			return n == math.Trunc(n)
		}
		return false
	case schemaTypeBoolean:
		_, ok := v.(bool)
		return ok
	case schemaTypeNull:
		return v == nil
	default:
		return false
	}
}

// jsonText renders one value for diagnostics (dsh JSON.stringify).
func jsonText(v losslessjson.Value) string {
	raw, err := losslessjson.Marshal(v)
	if err != nil {
		return "<unrenderable>"
	}
	return string(raw)
}

// AssertSupportedJsonSchema rejects a raw schema outside the enforced
// subset (dsh assertSupportedJsonSchema).
func AssertSupportedJsonSchema(schema losslessjson.Value) error {
	violations := checkSchemaNode(schema, "schema")
	if len(violations) > 0 {
		return &JsonSchemaError{Violations: violations}
	}
	return nil
}

// AssertObjectJsonSchema asserts the enforced subset plus the object-root
// constraint retained by subagent and workflow structured outputs (dsh
// assertObjectJsonSchema).
func AssertObjectJsonSchema(schema losslessjson.Value) error {
	violations := checkSchemaNode(schema, "schema")
	rec, isRec := schema.(map[string]any)
	if len(violations) == 0 && (!isRec || rec["type"] != schemaTypeObject) {
		violations = append(violations, `schema.type must be "object" (structured output is object-rooted)`)
	}
	if len(violations) > 0 {
		return &JsonSchemaError{Violations: violations}
	}
	return nil
}

// schemaWalkTask is one deferred work item of the stack-safe raw-schema
// walk (dsh SchemaWalkTask).
type schemaWalkTask struct {
	kind       string // enter | one-of-tail | object-tail
	node       losslessjson.Value
	path       string
	properties losslessjson.Value
}

// checkSchemaNode collects every violation for one raw schema tree without
// recursion (dsh checkSchemaNode). The TS cycle guard is dropped: a
// losslessjson.Value is a plain JSON tree (acyclic by construction), so a
// circular schema cannot reach this walk.
func checkSchemaNode(root losslessjson.Value, rootPath string) []string {
	violations := []string{}
	tasks := []schemaWalkTask{{kind: "enter", node: root, path: rootPath}}
	for len(tasks) > 0 {
		task := tasks[len(tasks)-1]
		tasks = tasks[:len(tasks)-1]
		switch task.kind {
		case "one-of-tail":
			for _, key := range oneOfSiblingKeywords {
				if rec, ok := task.node.(map[string]any); ok {
					if _, has := rec[key]; has {
						violations = append(violations, task.path+"."+key+" is not supported beside oneOf")
					}
				}
			}
			continue
		case "object-tail":
			checkObjectSchemaTail(task.node, task.path, task.properties, &violations)
			continue
		}

		node, path := task.node, task.path
		rec, ok := node.(map[string]any)
		if !ok {
			violations = append(violations, path+" must be a schema object")
			continue
		}
		keys := make([]string, 0, len(rec))
		for key := range rec {
			keys = append(keys, key)
		}
		// 遍历顺序对诊断顺序无影响（dsh 用 Object.keys；Go map 无序，
		// 排序保证确定性）。
		slices.Sort(keys)
		for _, key := range keys {
			switch {
			case constraintKeywords[key]:
			case annotationKeywords[key]:
				if _, err := losslessjson.Marshal(rec[key]); err != nil {
					violations = append(violations, path+"."+key+" annotation must be lossless JSON data")
				}
			default:
				violations = append(violations, path+"."+key+" is not a supported keyword (subset: type/oneOf/properties/required/additionalProperties/items/enum/const + annotations)")
			}
		}
		if desc, has := rec["description"]; has {
			if _, ok := desc.(string); !ok {
				violations = append(violations, path+".description must be a string")
			}
		}
		if title, has := rec["title"]; has {
			if _, ok := title.(string); !ok {
				violations = append(violations, path+".title must be a string")
			}
		}

		_, hasType := rec["type"]
		_, hasOneOf := rec["oneOf"]
		if hasType && hasOneOf {
			violations = append(violations, path+" cannot declare both type and oneOf")
			continue
		}
		if !hasType && !hasOneOf {
			for _, key := range oneOfSiblingKeywords {
				if _, has := rec[key]; has {
					violations = append(violations, path+"."+key+" requires type or oneOf")
				}
			}
			continue
		}

		if hasOneOf {
			tasks = append(tasks, schemaWalkTask{kind: "one-of-tail", node: node, path: path})
			oneOf, isArr := rec["oneOf"].([]any)
			if !isArr || len(oneOf) < 2 {
				violations = append(violations, path+".oneOf must be an array of at least two schemas")
			} else {
				for index := len(oneOf) - 1; index >= 0; index-- {
					tasks = append(tasks, schemaWalkTask{kind: "enter", node: oneOf[index], path: fmt.Sprintf("%s.oneOf[%d]", path, index)})
				}
			}
			continue
		}

		typeStr, isStr := rec["type"].(string)
		if !isStr || !containsSchemaType(typeStr) {
			if isArray(rec["type"]) {
				violations = append(violations, path+".type must be a single type string (type arrays are not supported)")
			} else {
				violations = append(violations, path+".type must be one of "+strings.Join(schemaTypes, "/"))
			}
			continue
		}
		allowedFor := map[string]map[string]bool{
			"properties":           {schemaTypeObject: true},
			"required":             {schemaTypeObject: true},
			"additionalProperties": {schemaTypeObject: true},
			"items":                {schemaTypeArray: true},
			"enum":                 scalarSchemaTypes,
			"const":                scalarSchemaTypes,
		}
		for key, types := range allowedFor {
			if _, has := rec[key]; has && !types[typeStr] {
				violations = append(violations, fmt.Sprintf(`%s.%s is not supported on type %q`, path, key, typeStr))
			}
		}

		switch typeStr {
		case schemaTypeObject:
			var properties losslessjson.Value
			if p, has := rec["properties"]; has {
				properties = p
			}
			tasks = append(tasks, schemaWalkTask{kind: "object-tail", node: node, path: path, properties: properties})
			if _, has := rec["properties"]; has {
				if !isRecord(properties) {
					violations = append(violations, path+".properties must be an object of schemas")
				} else {
					props := properties.(map[string]any)
					names := make([]string, 0, len(props))
					for name := range props {
						names = append(names, name)
					}
					slices.Sort(names)
					for index := len(names) - 1; index >= 0; index-- {
						name := names[index]
						tasks = append(tasks, schemaWalkTask{kind: "enter", node: props[name], path: path + ".properties." + name})
					}
				}
			}
		case schemaTypeArray:
			if items, has := rec["items"]; has {
				tasks = append(tasks, schemaWalkTask{kind: "enter", node: items, path: path + ".items"})
			}
		case schemaTypeString, schemaTypeNumber, schemaTypeInteger, schemaTypeBoolean, schemaTypeNull:
			checkScalarSchema(rec, typeStr, path, &violations)
		}
	}
	return violations
}

// checkObjectSchemaTail validates object-only fields after its property
// schemas were visited (dsh checkObjectSchemaTail).
func checkObjectSchemaTail(node losslessjson.Value, path string, properties losslessjson.Value, violations *[]string) {
	rec, ok := node.(map[string]any)
	if !ok {
		return
	}
	if required, has := rec["required"]; has {
		arr, isArr := required.([]any)
		valid := isArr
		if isArr {
			for _, entry := range arr {
				if _, isStr := entry.(string); !isStr {
					valid = false
					break
				}
			}
		}
		if !valid {
			*violations = append(*violations, path+".required must be an array of strings")
		} else {
			declared, _ := properties.(map[string]any)
			for _, entry := range arr {
				key := entry.(string)
				if _, has := declared[key]; !has {
					*violations = append(*violations, fmt.Sprintf(`%s.required names %q which is not in properties`, path, key))
				}
			}
		}
	}
	if ap, has := rec["additionalProperties"]; has {
		if _, isBool := ap.(bool); !isBool {
			*violations = append(*violations, path+".additionalProperties must be a boolean")
		}
	}
}

// checkScalarSchema validates enum/const on one scalar schema node (dsh
// checkSchemaNode scalar arm).
func checkScalarSchema(rec map[string]any, schemaType, path string, violations *[]string) {
	var enumArr []any
	if enumV, has := rec["enum"]; has {
		arr, isArr := enumV.([]any)
		enumArr = arr
		valid := isArr && len(arr) > 0
		if isArr {
			for _, entry := range arr {
				if !scalarMatches(schemaType, entry) {
					valid = false
					break
				}
			}
		}
		if !valid {
			*violations = append(*violations, fmt.Sprintf("%s.enum must be a non-empty array of %s values", path, schemaType))
		}
	}
	if constV, has := rec["const"]; has {
		constValid := scalarMatches(schemaType, constV)
		if !constValid {
			*violations = append(*violations, fmt.Sprintf("%s.const must be a %s value", path, schemaType))
		} else if len(enumArr) > 0 && !containsValue(enumArr, constV) {
			*violations = append(*violations, fmt.Sprintf("%s.const must be one of %s.enum when both are declared", path, path))
		}
	}
}

func containsValue(arr []any, v losslessjson.Value) bool {
	for _, entry := range arr {
		if jsonEqual(entry, v) {
			return true
		}
	}
	return false
}

// jsonEqual compares two lossless JSON values by exact numeric text.
func jsonEqual(a, b losslessjson.Value) bool {
	ra, ea := losslessjson.Marshal(a)
	rb, eb := losslessjson.Marshal(b)
	return ea == nil && eb == nil && string(ra) == string(rb)
}

func containsSchemaType(t string) bool {
	for _, s := range schemaTypes {
		if s == t {
			return true
		}
	}
	return false
}

// ValidateJsonSchemaValue validates one candidate value against a schema
// accepted by AssertSupportedJsonSchema. Total for arbitrary values;
// returns path-qualified violations in walk order (empty means valid).
func ValidateJsonSchemaValue(schema losslessjson.Value, value losslessjson.Value, path string) []string {
	if path == "" {
		path = "value"
	}
	return checkValue(schema, value, path)
}

// valueFrame is one explicit frame of the stack-safe schema-value
// validation (dsh ValueFrame).
type valueFrame struct {
	node           losslessjson.Value
	value          losslessjson.Value
	path           string
	phase          string // start | children
	kind           string // "" | oneOf | object | array
	children       []valueChild
	childIndex     int
	violations     []string
	tailViolations []string
	matches        int
}

type valueChild struct {
	node  losslessjson.Value
	value losslessjson.Value
	path  string
}

func diagnosticPath(path string) string {
	if path == "" {
		return "arguments"
	}
	return path
}

func propertyPath(path, key string) string {
	if path == "" {
		return key
	}
	return path + "." + key
}

// checkValue validates one trusted schema/value pair with explicit frames
// rather than recursion (dsh checkValue).
func checkValue(schema losslessjson.Value, value losslessjson.Value, path string) []string {
	frames := []*valueFrame{{node: schema, value: value, path: path, phase: "start"}}
	var rootResult []string

	receive := func(result []string) {
		if len(frames) == 0 {
			rootResult = result
			return
		}
		parent := frames[len(frames)-1]
		if parent.kind == "oneOf" {
			if len(result) == 0 {
				parent.matches++
			}
		} else {
			parent.violations = append(parent.violations, result...)
		}
	}
	finish := func(result []string) {
		frames = frames[:len(frames)-1]
		receive(result)
	}

	for len(frames) > 0 {
		frame := frames[len(frames)-1]
		if frame.phase == "children" {
			if frame.childIndex < len(frame.children) {
				child := frame.children[frame.childIndex]
				frame.childIndex++
				frames = append(frames, &valueFrame{node: child.node, value: child.value, path: child.path, phase: "start"})
				continue
			}
			if frame.kind == "oneOf" {
				if frame.matches == 1 {
					finish([]string{})
				} else {
					finish([]string{fmt.Sprintf(`"%s" must match exactly one oneOf branch (matched %d)`, diagnosticPath(frame.path), frame.matches)})
				}
				continue
			}
			frame.violations = append(frame.violations, frame.tailViolations...)
			if len(frame.violations) > 0 {
				finish(frame.violations)
			} else if frame.kind == "object" {
				if isRecord(frame.value) {
					finish([]string{})
				} else {
					finish([]string{fmt.Sprintf(`"%s" must be a lossless JSON object`, diagnosticPath(frame.path))})
				}
			} else {
				if isArray(frame.value) {
					finish([]string{})
				} else {
					finish([]string{fmt.Sprintf(`"%s" must be a dense lossless JSON array`, diagnosticPath(frame.path))})
				}
			}
			continue
		}

		rec, _ := frame.node.(map[string]any)
		var nodeType string
		hasType := false
		var oneOf []any
		hasOneOf := false
		if rec != nil {
			if t, ok := rec["type"].(string); ok {
				nodeType = t
				hasType = true
			}
			if o, ok := rec["oneOf"].([]any); ok {
				oneOf = o
				hasOneOf = true
			}
		}
		if hasOneOf {
			frame.kind = "oneOf"
			frame.children = make([]valueChild, 0, len(oneOf))
			for _, branch := range oneOf {
				frame.children = append(frame.children, valueChild{node: branch, value: frame.value, path: frame.path})
			}
			frame.phase = "children"
			continue
		}
		if !hasType {
			// 注解型 schema：任意无损 JSON 值。
			if _, err := losslessjson.Marshal(frame.value); err != nil {
				finish([]string{fmt.Sprintf(`"%s" must be a lossless JSON value`, diagnosticPath(frame.path))})
			} else {
				finish([]string{})
			}
			continue
		}

		switch nodeType {
		case schemaTypeObject:
			if !isRecord(frame.value) {
				finish([]string{fmt.Sprintf(`"%s" must be an object`, diagnosticPath(frame.path))})
				break
			}
			record := frame.value.(map[string]any)
			properties := map[string]any{}
			if p, ok := rec["properties"].(map[string]any); ok {
				properties = p
			}
			violations := []string{}
			required := []any{}
			if r, ok := rec["required"].([]any); ok {
				required = r
			}
			for _, entry := range required {
				key := entry.(string)
				if _, has := record[key]; !has || record[key] == nil {
					violations = append(violations, fmt.Sprintf("missing required property %q", propertyPath(frame.path, key)))
				}
			}
			children := []valueChild{}
			names := make([]string, 0, len(properties))
			for name := range properties {
				names = append(names, name)
			}
			slices.Sort(names)
			for _, name := range names {
				if v, has := record[name]; has && v != nil {
					children = append(children, valueChild{node: properties[name], value: v, path: propertyPath(frame.path, name)})
				}
			}
			tailViolations := []string{}
			if ap, ok := rec["additionalProperties"].(bool); ok && !ap {
				for key := range record {
					if _, declared := properties[key]; !declared {
						tailViolations = append(tailViolations, fmt.Sprintf(`"%s" is not a declared property (additionalProperties: false)`, propertyPath(frame.path, key)))
					}
				}
			}
			frame.kind = "object"
			frame.children = children
			frame.childIndex = 0
			frame.violations = violations
			frame.tailViolations = tailViolations
			frame.phase = "children"
		case schemaTypeArray:
			arr, isArr := frame.value.([]any)
			if !isArr {
				finish([]string{fmt.Sprintf(`"%s" must be an array`, diagnosticPath(frame.path))})
				break
			}
			items, _ := rec["items"].(map[string]any)
			children := []valueChild{}
			if items != nil {
				for index, entry := range arr {
					children = append(children, valueChild{node: items, value: entry, path: fmt.Sprintf("%s[%d]", frame.path, index)})
				}
			}
			frame.kind = "array"
			frame.children = children
			frame.childIndex = 0
			frame.violations = []string{}
			frame.phase = "children"
		case schemaTypeString:
			if _, ok := frame.value.(string); !ok {
				finish([]string{fmt.Sprintf(`"%s" must be a string`, diagnosticPath(frame.path))})
			} else {
				finish(checkScalarValue(rec, frame.value, frame.path))
			}
		case schemaTypeNumber:
			if !isJsonNumber(frame.value) {
				finish([]string{fmt.Sprintf(`"%s" must be a finite JSON number`, diagnosticPath(frame.path))})
			} else {
				finish(checkScalarValue(rec, frame.value, frame.path))
			}
		case schemaTypeInteger:
			valid := false
			switch n := frame.value.(type) {
			case jsonNumber:
				f, err := strconv.ParseFloat(string(n), 64)
				valid = err == nil && f == math.Trunc(f)
			case float64:
				valid = n == math.Trunc(n)
			}
			if !valid {
				finish([]string{fmt.Sprintf(`"%s" must be an integer`, diagnosticPath(frame.path))})
			} else {
				finish(checkScalarValue(rec, frame.value, frame.path))
			}
		case schemaTypeBoolean:
			if _, ok := frame.value.(bool); !ok {
				finish([]string{fmt.Sprintf(`"%s" must be a boolean`, diagnosticPath(frame.path))})
			} else {
				finish(checkScalarValue(rec, frame.value, frame.path))
			}
		case schemaTypeNull:
			if frame.value != nil {
				finish([]string{fmt.Sprintf(`"%s" must be null`, diagnosticPath(frame.path))})
			} else {
				finish(checkScalarValue(rec, frame.value, frame.path))
			}
		default:
			finish([]string{fmt.Sprintf(`"%s" must be a lossless JSON value`, diagnosticPath(frame.path))})
		}
	}

	if rootResult != nil {
		return rootResult
	}
	return []string{fmt.Sprintf(`"%s" must be a lossless JSON value`, diagnosticPath(path))}
}

// checkScalarValue validates enum/const against one scalar value (dsh
// checkScalarValue).
func checkScalarValue(rec map[string]any, value losslessjson.Value, path string) []string {
	if enumV, has := rec["enum"]; has {
		arr, _ := enumV.([]any)
		if !containsValue(arr, value) {
			return []string{fmt.Sprintf(`"%s" must be one of %s`, diagnosticPath(path), jsonText(enumV))}
		}
	}
	if constV, has := rec["const"]; has {
		if !jsonEqual(constV, value) {
			return []string{fmt.Sprintf(`"%s" must be %s`, diagnosticPath(path), jsonText(constV))}
		}
	}
	return []string{}
}
