package client

import (
	"encoding/json"
	"strings"
)

// Event is one durable session log event as carried on session/follow.
type Event struct {
	Seq  int64           `json:"seq"`
	Time int64           `json:"time"`
	Type string          `json:"type"`
	Data json.RawMessage `json:"data,omitempty"`
}

// Block is one llm content block (text / reasoning / tool-call /
// tool-result / image …). Only the fields the TUI renders are decoded.
type Block struct {
	Attachment struct {
		Name string `json:"name"`
	} `json:"attachment,omitempty,omitzero"`
	Type       string  `json:"type"`
	Text       string  `json:"text,omitempty"`
	ID         string  `json:"id,omitempty"`
	Name       string  `json:"name,omitempty"`
	Arguments  string  `json:"arguments,omitempty"`
	ToolCallID string  `json:"toolCallId,omitempty"`
	Content    []Block `json:"content,omitempty"`
	IsError    bool    `json:"isError,omitempty"`
}

// Source is a message's provenance (llm.Source subset).
type Source struct {
	Metadata struct {
		Provider string `json:"expectedProvider"`
		Model    string `json:"expectedModel"`
	} `json:"metadata,omitempty,omitzero"`
	Kind   string `json:"kind"`
	Plugin string `json:"plugin,omitempty"`
	Form   string `json:"form,omitempty"`
	RpcID  string `json:"rpcId,omitempty"`
}

// Message is one llm message.
type Message struct {
	ID      string  `json:"id,omitempty"`
	Role    string  `json:"role"`
	Content []Block `json:"content"`
	Source  Source  `json:"source"`
	// IsError marks a role:"tool" result message as a failure.
	IsError bool `json:"isError,omitempty"`
}

// Text joins every text block.
func (m Message) Text() string {
	var parts []string
	for _, b := range m.Content {
		if b.Type == "text" && b.Text != "" {
			parts = append(parts, b.Text)
		}
	}
	return strings.Join(parts, "\n")
}

// SessionHeader is the durable session header.
type SessionHeader struct {
	ID            string `json:"id"`
	Cwd           string `json:"cwd,omitempty"`
	CreatedAt     int64  `json:"createdAt,omitempty"`
	ParentSession string `json:"parentSession,omitempty"`
	Origin        string `json:"origin,omitempty"`
}

// Projections is a projection cut (values keyed by fold unit).
type Projections struct {
	AsOfSeq int64                      `json:"asOfSeq"`
	Values  map[string]json.RawMessage `json:"values"`
}

// FollowRecord is one snapshot record.
type FollowRecord struct {
	Type  string `json:"type"`
	Event Event  `json:"event"`
}

// FollowFrame is one session/follow item: snapshot | event |
// assistant-stream.
type FollowFrame struct {
	DefaultModel *ModelRef `json:"defaultModel,omitempty"`
	RemoteError
	Type        string         `json:"type"`
	Header      *SessionHeader `json:"header,omitempty"`
	Cursor      int64          `json:"cursor,omitempty"`
	Records     []FollowRecord `json:"records,omitempty"`
	HasMore     bool           `json:"hasMore,omitempty"`
	Projections *Projections   `json:"projections,omitempty"`
	SessionID   string         `json:"sessionId,omitempty"`
	Seq         int64          `json:"seq,omitempty"`
	Event       *Event         `json:"event,omitempty"`
}

// StreamChunk is one llm stream chunk (llm.StreamChunk subset).
type StreamChunk struct {
	Type           string      `json:"type"`
	Index          int         `json:"index"`
	BlockType      string      `json:"blockType,omitempty"`
	Text           string      `json:"text,omitempty"`
	ID             string      `json:"id,omitempty"`
	Name           string      `json:"name,omitempty"`
	ArgumentsDelta string      `json:"argumentsDelta,omitempty"`
	Block          *Block      `json:"block,omitempty"`
	Usage          *TokenUsage `json:"usage,omitempty"`
	Reason         string      `json:"reason,omitempty"`
	Failure        *Failure    `json:"failure,omitempty"`
}

// TokenUsage is one request's token accounting.
type TokenUsage struct {
	InputTokens      int `json:"inputTokens"`
	OutputTokens     int `json:"outputTokens"`
	CacheReadTokens  int `json:"cacheReadTokens,omitempty"`
	CacheWriteTokens int `json:"cacheWriteTokens,omitempty"`
}

// Failure is an llm failure.
type Failure struct {
	Message string `json:"message"`
	Code    string `json:"code"`
}

// Todo is one todo_write entry.
type Todo struct {
	Content    string `json:"content"`
	Status     string `json:"status"`
	ActiveForm string `json:"activeForm,omitempty"`
}

// SessionSummary is one session.list row.
type SessionSummary struct {
	SessionID       string          `json:"sessionId"`
	UpdatedAt       int64           `json:"updatedAt"`
	Running         bool            `json:"running"`
	Blank           bool            `json:"blank"`
	Cwd             string          `json:"cwd,omitempty"`
	Origin          string          `json:"origin,omitempty"`
	ParentSessionID string          `json:"parentSessionId,omitempty"`
	Title           json.RawMessage `json:"title,omitempty"`
	Projections     *Projections    `json:"projections,omitempty"`
}

// PromptPart is one session.prompt content part.
type PromptPart struct {
	Type      string `json:"type"`
	Text      string `json:"text,omitempty"`
	MediaType string `json:"mediaType,omitempty"`
	Data      string `json:"data,omitempty"`
	ReceiptID string `json:"receiptId,omitempty"`
}

// ModelRef is one provider/model route.
type ModelRef struct {
	Provider string `json:"provider"`
	Model    string `json:"model"`
}

// ContextPressure is the context-window meter projection.
type ContextPressure struct {
	ContextWindow   int `json:"contextWindow"`
	ProjectedTokens int `json:"projectedTokens"`
	PressureTokens  int `json:"pressureTokens"`
}

// PermissionOption is one permission preset.
type PermissionOption struct {
	Name        string `json:"name"`
	Value       string `json:"value"`
	Description string `json:"description,omitempty"`
}

// PermissionSelect is the permissions projection (current preset + menu).
type PermissionSelect struct {
	CurrentValue string             `json:"currentValue"`
	Options      []PermissionOption `json:"options"`
}

// PlanState is the plan-mode projection.
type PlanState struct {
	Active  bool `json:"active"`
	Pending bool `json:"pending"`
}

// ProjectionFrame is one live session/control projection push.
type ProjectionFrame struct {
	Seq       *int64          `json:"seq,omitempty"`
	Type      string          `json:"type"`
	SessionID string          `json:"sessionId"`
	Key       string          `json:"key"`
	Value     json.RawMessage `json:"value"`
}

// CommandInfo is one commands.list row.
type CommandInfo struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Input       *struct {
		Hint string `json:"hint"`
	} `json:"input,omitempty"`
}

// FileCandidate is one fileReferences.list row.
type FileCandidate struct {
	Path string `json:"path"`
	Kind string `json:"kind"`
}

// ChildRef is one subagentCatalog entry (a direct child session).
type ChildRef struct {
	ID        string `json:"id"`
	Label     string `json:"label"`
	Mode      string `json:"mode"`
	CreatedAt int64  `json:"createdAt"`
}

// SessionTitle reads a session.list row's title (bare string or a
// {value} projection cut).
func (s SessionSummary) SessionTitle() string {
	if s.Projections != nil {
		if raw, ok := s.Projections.Values["title"]; ok {
			if t := decodeTitle(raw); t != "" {
				return t
			}
		}
	}
	if len(s.Title) == 0 {
		return ""
	}
	if t := decodeTitle(s.Title); t != "" {
		return t
	}
	var cut struct {
		Value string `json:"value"`
	}
	_ = json.Unmarshal(s.Title, &cut)
	return cut.Value
}

// GoalState is the goal projection (nil goal = none).
type GoalState struct {
	Goal *struct {
		// The control projection serializes GoalSnapshot.Ref as a nested
		// field. The goals/get RPC projects the same fields at top level.
		Ref struct {
			ID       string `json:"id"`
			Revision int    `json:"revision"`
		} `json:"ref"`
		BlockedReason *struct {
			Message string `json:"message"`
		} `json:"blockedReason,omitempty"`
		Objective     string `json:"objective"`
		Phase         string `json:"phase"`
		MaxGoalRounds int    `json:"maxGoalRounds"`
	} `json:"goal"`
	RoundsStarted int `json:"roundsStarted"`
}

// ModelInfo is one session.models row.
type ModelInfo struct {
	ID           string `json:"id"`
	Name         string `json:"name"`
	Provider     string `json:"provider"`
	ProviderName string `json:"providerName,omitempty"`
	Description  string `json:"description,omitempty"`
}

// Reminder is one schedule/list row.
type Reminder struct {
	ID           string `json:"id"`
	Title        string `json:"title"`
	Prompt       string `json:"prompt"`
	Kind         string `json:"kind"`
	EverySeconds int    `json:"everySeconds,omitempty"`
	ScheduledAt  string `json:"scheduledAt,omitempty"`
}

// JobView is one job/list row.
type JobView struct {
	Output struct {
		Earliest int64 `json:"earliest"`
		Total    int64 `json:"total"`
	} `json:"output"`
	ID         string `json:"id"`
	Kind       string `json:"kind"`
	Label      string `json:"label"`
	Status     string `json:"status"`
	StartedAt  int64  `json:"startedAt"`
	FinishedAt int64  `json:"finishedAt,omitempty"`
	Progress   string `json:"progress,omitempty"`
	Detail     string `json:"detail,omitempty"`
}
