package schedule

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"gocordis/cordis"

	"go-harness/core/agent"
	"go-harness/core/tools"
	"go-harness/llm/llm"
	"go-harness/util/losslessjson"
)

const (
	createDescription = "Create a reminder in the current session that delivers prompt when it becomes due. " +
		"Supply exactly one timing parameter: after_seconds, at, every_seconds, daily, weekly, or cron. " +
		"Local times that do not exist in the zone are skipped; repeated local times fire once, at the earlier instant. " +
		"After downtime, a recurring reminder delivers only its latest missed occurrence. Delivery can repeat after a crash."
	listDescription   = "List the active reminders in the current session."
	deleteDescription = "Delete a reminder in the current session, active or inactive. Deletion does not retract a reminder message that is already queued."
	updateDescription = "Change a reminder in place, keeping its id. Supply a new title, prompt, or at most one timing parameter; " +
		"omitted fields keep their stored values. To change a relative delay, create a new reminder."
)

// selectorParameters are the timing selectors shared by create/update.
func selectorParameters() map[string]any {
	zone := map[string]any{"type": "string", "description": "UTC or IANA Area/Location, for example Asia/Shanghai."}
	return map[string]any{
		"every_seconds": map[string]any{"type": "number", "description": fmt.Sprintf(
			"Fixed-rate interval in whole seconds, at least %d, aligned to the creation time; changing it with schedule_update re-aligns it to the save time.", MinEveryIntervalSeconds)},
		"daily": map[string]any{
			"type": "object", "additionalProperties": false, "description": "Every day at a local time.",
			"properties": map[string]any{
				"time":      map[string]any{"type": "string", "description": "HH:mm:ss with optional 1-3 fractional digits, for example 23:00:00."},
				"time_zone": zone,
			},
			"required": []string{"time", "time_zone"},
		},
		"weekly": map[string]any{
			"type": "object", "additionalProperties": false, "description": "On the given weekdays at a local time.",
			"properties": map[string]any{
				"time":      map[string]any{"type": "string", "description": "HH:mm:ss with optional 1-3 fractional digits, for example 09:00:00."},
				"time_zone": zone,
				"weekdays":  map[string]any{"type": "array", "items": map[string]any{"type": "integer"}, "description": "ISO weekdays, Monday 1 through Sunday 7, without repetitions."},
			},
			"required": []string{"time", "time_zone", "weekdays"},
		},
		"cron": map[string]any{
			"type": "object", "additionalProperties": false, "description": "Five-field Vixie cron expression in a time zone.",
			"properties": map[string]any{
				"expression": map[string]any{"type": "string", "description": `minute hour day-of-month month day-of-week, for example "*/15 9-17 * * 1-5". When both day fields are restricted, a date matches if either one matches.`},
				"time_zone":  zone,
			},
			"required": []string{"expression", "time_zone"},
		},
		"at": map[string]any{
			"description": "Absolute target: an RFC 3339 date-time with offset, or a local date, time, and IANA time_zone.",
			"oneOf": []any{
				map[string]any{"type": "string"},
				map[string]any{"type": "object", "additionalProperties": false,
					"properties": map[string]any{"date": map[string]any{"type": "string"}, "time": map[string]any{"type": "string"}, "time_zone": map[string]any{"type": "string"}},
					"required":   []string{"date", "time", "time_zone"}},
			},
		},
	}
}

func schema(props map[string]any, required ...string) losslessjson.Value {
	m := map[string]any{"type": "object", "properties": props}
	if len(required) > 0 {
		m["required"] = required
	}
	b, _ := json.Marshal(m)
	return losslessjson.MustUnmarshal(b)
}

func toValue(v any) (losslessjson.Value, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	return losslessjson.Unmarshal(b)
}

// renderJSON is the deterministic model content: the canonical value as
// JSON (dsh renderValue).
func renderJSON(_ losslessjson.Value, value losslessjson.Value) ([]llm.ContentBlock, error) {
	b, err := losslessjson.Marshal(value)
	if err != nil {
		return nil, err
	}
	return []llm.ContentBlock{llm.NewTextBlock(string(b))}, nil
}

func internalError() ToolError {
	return ToolError{Code: CodeInternal, Message: "The schedule operation failed."}
}

func operationError(err error) ToolError {
	if te := toolErrorOf(err); te != nil {
		return *te
	}
	return internalError()
}

func argsMap(v losslessjson.Value) map[string]any {
	m, _ := normalizeJSON(v).(map[string]any)
	if m == nil {
		m = map[string]any{}
	}
	return m
}

var createKeys = map[string]bool{"prompt": true, "title": true, "after_seconds": true, "at": true, "every_seconds": true, "daily": true, "weekly": true, "cron": true}
var updateKeys = map[string]bool{"id": true, "title": true, "prompt": true, "at": true, "every_seconds": true, "daily": true, "weekly": true, "cron": true}

func invalidInterval(v any) *ToolError {
	if v == nil {
		return nil
	}
	n, ok := asInt(v)
	if !ok {
		return &ToolError{CodeInvalidRule, "every_seconds must be a safe integer."}
	}
	if n < MinEveryIntervalSeconds {
		return &ToolError{CodeFrequencyTooHigh, fmt.Sprintf("every_seconds must be at least %d.", MinEveryIntervalSeconds)}
	}
	return nil
}

func titleError(title string) *ToolError {
	t := strings.TrimSpace(title)
	if t == "" {
		return &ToolError{CodeInvalidPrompt, RequiredTitleMessage}
	}
	if len([]rune(t)) > MaxTitleLength {
		return &ToolError{CodeInvalidPrompt, fmt.Sprintf("title must be at most %d characters.", MaxTitleLength)}
	}
	return nil
}

func validateCreate(a map[string]any) *ToolError {
	count := 0
	for k := range a {
		if !createKeys[k] {
			count = -100
		}
	}
	for _, k := range []string{"after_seconds", "at", "every_seconds", "daily", "weekly", "cron"} {
		if a[k] != nil {
			count++
		}
	}
	if count != 1 {
		return &ToolError{CodeInvalidSelector, "schedule_create accepts exactly one of after_seconds, at, every_seconds, daily, weekly, or cron."}
	}
	prompt, _ := a["prompt"].(string)
	if strings.TrimSpace(prompt) == "" {
		return &ToolError{CodeInvalidPrompt, "prompt must be non-empty after trimming."}
	}
	title, _ := a["title"].(string)
	if e := titleError(title); e != nil {
		return e
	}
	if v := a["after_seconds"]; v != nil {
		if n, ok := asInt(v); !ok || n <= 0 {
			return &ToolError{CodeInvalidRule, "after_seconds must be a positive safe integer."}
		}
	}
	return invalidInterval(a["every_seconds"])
}

func validateUpdate(a map[string]any) *ToolError {
	selectors := 0
	unknown := false
	for k := range a {
		if !updateKeys[k] {
			unknown = true
		}
	}
	for _, k := range []string{"at", "every_seconds", "daily", "weekly", "cron"} {
		if a[k] != nil {
			selectors++
		}
	}
	if unknown || selectors > 1 {
		return &ToolError{CodeInvalidSelector, "schedule_update accepts at most one of at, every_seconds, daily, weekly, or cron."}
	}
	id, _ := a["id"].(string)
	if id == "" || strings.TrimSpace(id) != id {
		return &ToolError{CodeInvalidRule, "schedule_update id must be non-empty without surrounding whitespace."}
	}
	_, hasTitle := a["title"].(string)
	_, hasPrompt := a["prompt"].(string)
	if selectors == 0 && !hasTitle && !hasPrompt {
		return &ToolError{CodeInvalidSelector, "schedule_update needs a new title, prompt, or one of at, every_seconds, daily, weekly, or cron."}
	}
	if t, ok := a["title"].(string); ok {
		if e := titleError(t); e != nil {
			return e
		}
	}
	if p, ok := a["prompt"].(string); ok && strings.TrimSpace(p) == "" {
		return &ToolError{CodeInvalidPrompt, "prompt must be non-empty after trimming."}
	}
	return invalidInterval(a["every_seconds"])
}

func timingChangeFrom(a map[string]any) *TimingChange {
	for _, pair := range [][2]string{{"at", KindAt}, {"every_seconds", KindEvery}, {"daily", KindDaily}, {"weekly", KindWeekly}, {"cron", KindCron}} {
		if v := a[pair[0]]; v != nil {
			return &TimingChange{Kind: pair[1], Value: v}
		}
	}
	return nil
}

// rootCaller resolves the calling root agent; the tools belong to root
// agents only (dsh registers them on ctx.agents.roots()).
func rootCaller(ctx *cordis.Context, rc tools.RunContext) (string, bool) {
	if rc.AgentID == "" {
		return "", false
	}
	if reg, ok := cordis.GetAs[*agent.AgentRegistry](ctx, "agents"); ok {
		if a, ok := reg.Get(rc.AgentID); ok && a.Session() != nil && a.Session().Header().ParentSession != "" {
			return "", false
		}
	}
	return rc.AgentID, true
}

// registerTools registers the four tools ONCE on the shared runtime; the
// executors resolve the calling Session from RunContext (a per-agent
// registration collides on the shared name-keyed registry — commit
// 2a6cbbc8).
func registerTools(ctx *cordis.Context, toolRt *tools.ToolRuntime, svc *Service) error {
	defs := []*tools.ToolDefinition{
		{
			Name: "schedule_create", Description: createDescription,
			Parameters: schema(mergeProps(map[string]any{
				"prompt":        map[string]any{"type": "string", "description": "Reminder content to present when the target becomes due."},
				"title":         map[string]any{"type": "string", "description": fmt.Sprintf("Task name of at most %d characters, shown on the task card and in task lists.", MaxTitleLength)},
				"after_seconds": map[string]any{"type": "number", "description": "Delay in whole seconds."},
			}), "prompt", "title"),
			Execute: func(c context.Context, args losslessjson.Value, rc tools.RunContext) (losslessjson.Value, error) {
				sid, ok := rootCaller(ctx, rc)
				if !ok {
					return toValue(internalError())
				}
				a := argsMap(args)
				if e := validateCreate(a); e != nil {
					return toValue(e)
				}
				if c.Err() != nil {
					return toValue(internalError())
				}
				prompt, _ := a["prompt"].(string)
				title, _ := a["title"].(string)
				rec, err := svc.Create(sid, CreateRequest{Prompt: prompt, Title: title, AfterSeconds: a["after_seconds"], At: a["at"],
					EverySeconds: a["every_seconds"], Daily: a["daily"], Weekly: a["weekly"], Cron: a["cron"]})
				if err != nil {
					return toValue(operationError(err))
				}
				return toValue(ViewOf(rec, svc.now().UnixMilli()))
			},
			Render: renderJSON,
		},
		{
			Name: "schedule_list", Description: listDescription, Parameters: schema(map[string]any{}), ConcurrencySafe: true,
			Execute: func(c context.Context, _ losslessjson.Value, rc tools.RunContext) (losslessjson.Value, error) {
				sid, ok := rootCaller(ctx, rc)
				if !ok || c.Err() != nil {
					return toValue(internalError())
				}
				views := []View{}
				now := svc.now().UnixMilli()
				for _, r := range svc.List(sid) {
					views = append(views, ViewOf(r, now))
				}
				return toValue(views)
			},
			Render: renderJSON,
		},
		{
			Name: "schedule_delete", Description: deleteDescription,
			Parameters: schema(map[string]any{"id": map[string]any{"type": "string", "description": "Schedule id returned by schedule_list."}}, "id"),
			Execute: func(c context.Context, args losslessjson.Value, rc tools.RunContext) (losslessjson.Value, error) {
				a := argsMap(args)
				id, _ := a["id"].(string)
				if id == "" || strings.TrimSpace(id) != id {
					return toValue(ToolError{CodeInvalidRule, "schedule_delete id must be non-empty without surrounding whitespace."})
				}
				sid, ok := rootCaller(ctx, rc)
				if !ok || c.Err() != nil {
					return toValue(internalError())
				}
				res, err := svc.Delete(sid, ScheduleID(id))
				if err != nil {
					return toValue(operationError(err))
				}
				return toValue(res)
			},
			Render: renderJSON,
		},
		{
			Name: "schedule_update", Description: updateDescription,
			Parameters: schema(mergeProps(map[string]any{
				"id":     map[string]any{"type": "string", "description": "Schedule id returned by schedule_list."},
				"title":  map[string]any{"type": "string", "description": fmt.Sprintf("New task name of at most %d characters.", MaxTitleLength)},
				"prompt": map[string]any{"type": "string", "description": "New reminder content."},
			}), "id"),
			Execute: func(c context.Context, args losslessjson.Value, rc tools.RunContext) (losslessjson.Value, error) {
				sid, ok := rootCaller(ctx, rc)
				if !ok {
					return toValue(internalError())
				}
				a := argsMap(args)
				if e := validateUpdate(a); e != nil {
					return toValue(e)
				}
				if c.Err() != nil {
					return toValue(internalError())
				}
				id := ScheduleID(a["id"].(string))
				var expected *ScheduleRecord
				for _, r := range svc.List(sid) {
					if r.ID == id {
						r := r
						expected = &r
					}
				}
				if expected == nil {
					code := CodeNotFound
					for _, e := range svc.Catalog() {
						if e.SessionID == sid && e.Record.ID == id {
							code = CodeEnded
						}
					}
					return toValue(UpdateResult{ID: id, Code: code})
				}
				expectedJSON, _ := toValue(*expected)
				req := UpdateRequest{SessionID: sid, ID: id, Expected: expectedJSON, Change: timingChangeFrom(a)}
				if t, ok := a["title"].(string); ok {
					req.Title = &t
				}
				if p, ok := a["prompt"].(string); ok {
					req.Prompt = &p
				}
				res, err := svc.Update(req)
				if err != nil {
					return toValue(operationError(err))
				}
				if res.Record != nil {
					return toValue(ViewOf(*res.Record, svc.now().UnixMilli()))
				}
				return toValue(res)
			},
			Render: renderJSON,
		},
	}
	var disposers []func()
	for _, d := range defs {
		dispose, err := toolRt.Register(d)
		if err != nil {
			for _, x := range disposers {
				x()
			}
			return err
		}
		disposers = append(disposers, dispose)
	}
	return ctx.Effect(func() (func() error, error) {
		return func() error {
			for i := len(disposers) - 1; i >= 0; i-- {
				disposers[i]()
			}
			return nil
		}, nil
	})
}

func mergeProps(own map[string]any) map[string]any {
	for k, v := range selectorParameters() {
		own[k] = v
	}
	return own
}
