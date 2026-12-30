// Package messagefeedback ports @deepseek-ai/dsh-message-feedback: editable
// ratings and notes for finalized assistant messages, stored as log-only
// `feedback/message-put` / `feedback/message-delete` events in the owning
// Session log and served through the `messageFeedback` Remote
// (list / put / delete).
//
// Every mutation carries the item version the caller last observed
// (compare-and-set); a stale version answers `version-conflict` with the
// authoritative item. Business failures are result values
// ({ok:false,error:{code}}), never RPC errors.
//
// Adaptation: dsh serves cold Sessions through a persistence write handle
// without constructing a Session. go-harness has no cold append path, so
// the target Session is materialized through session-controller (the same
// resume path session/page uses — a Session whose feedback controls are on
// screen is live already) and the mutation is appended and flushed there.
// dsh fires `feedback/committed` only from its cold path (live Sessions
// reach telemetry through the Session firehose); go-harness fires it after
// every durable mutation, since every mutation takes the live path.
package messagefeedback

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"gocordis/cordis"
	"gocordis/loader"

	"go-harness/core/session"
	persistence "go-harness/core/session-persistence"
	gateway "go-harness/host/typert/gateway"
	"go-harness/util/crypto"
)

// PluginName is the cordis plugin name.
const PluginName = "message-feedback"

// ServiceName is the dsh service key (ctx.messageFeedback).
const ServiceName = "messageFeedback"

// Event types written to the Session log.
const (
	EventPut    = "feedback/message-put"
	EventDelete = "feedback/message-delete"
)

// defaultMaxNoteBytes mirrors the dsh web-app bundle config (maxNoteBytes: 8192).
const defaultMaxNoteBytes = 8192

// Categories is dsh FEEDBACK_CATEGORIES, in presentation order.
var Categories = []string{
	"task-result",
	"instruction-following",
	"product-interaction",
	"service-stability",
	"resource-cost",
	"security-privacy-permission",
	"other",
}

// IsCategory reports whether c is one of the fixed feedback categories.
func IsCategory(c string) bool {
	for _, v := range Categories {
		if v == c {
			return true
		}
	}
	return false
}

// CommittedPayload is dsh SessionInspection: the committed canonical
// prefix, including the feedback mutation as its last event.
type CommittedPayload struct {
	Meta                session.Header  `json:"meta"`
	InheritedEventCount int             `json:"inheritedEventCount"`
	Events              []session.Event `json:"events"`
}

// Committed is dsh `feedback/committed` (parallel): a durable feedback
// mutation landed. Listeners must not call back into this service for the
// same Session.
var Committed = cordis.NewParallelEvent[CommittedPayload]("feedback/committed")

// Config is the plugin config (dsh Config).
type Config struct {
	MaxNoteBytes int `json:"maxNoteBytes"`
}

// Item is dsh MessageFeedbackItem.
type Item struct {
	MessageID string `json:"messageId"`
	Rating    string `json:"rating"`
	Note      string `json:"note,omitempty"`
	Category  string `json:"category,omitempty"`
	Version   string `json:"version"`
	CreatedAt int64  `json:"createdAt"`
	UpdatedAt int64  `json:"updatedAt"`
}

// materializer is the session-controller seam (live store first, then the
// persisted log restored on demand).
type materializer interface {
	Materialize(id string) (*session.Session, error)
}

// Service is the ctx service "messageFeedback".
type Service struct {
	ctx          *cordis.Context
	sessions     *session.Store
	pst          *persistence.Store
	resolver     materializer
	maxNoteBytes int

	mu    sync.Mutex
	locks map[string]*sync.Mutex
}

func init() { loader.Register(PluginName, Plugin()) }

// Plugin returns the cordis plugin factory.
func Plugin() *cordis.Plugin {
	return &cordis.Plugin{
		Name:   PluginName,
		Inject: []string{"typertGateway", "sessions", "sessionPersistence", "sessionController"},
		Apply: func(ctx *cordis.Context, raw any) error {
			cfg := Config{MaxNoteBytes: defaultMaxNoteBytes}
			if m, ok := raw.(map[string]any); ok {
				if v, ok := m["maxNoteBytes"]; ok {
					n, ok := toInt(v)
					if !ok || n < 1 {
						return fmt.Errorf("%s: maxNoteBytes must be a positive safe integer", PluginName)
					}
					cfg.MaxNoteBytes = n
				}
			}
			g, ok := cordis.GetAs[*gateway.Gateway](ctx, "typertGateway")
			if !ok {
				return fmt.Errorf("%s: typertGateway service not available", PluginName)
			}
			store, ok := cordis.GetAs[*session.Store](ctx, "sessions")
			if !ok {
				return fmt.Errorf("%s: sessions service not available", PluginName)
			}
			pst, ok := cordis.GetAs[*persistence.Store](ctx, "sessionPersistence")
			if !ok {
				return fmt.Errorf("%s: sessionPersistence service not available", PluginName)
			}
			res, ok := cordis.GetAs[materializer](ctx, "sessionController")
			if !ok {
				return fmt.Errorf("%s: sessionController does not materialize sessions", PluginName)
			}
			svc := New(ctx, store, pst, res, cfg)
			svc.register(g)
			_, err := ctx.Provide(ServiceName, svc, nil)
			return err
		},
	}
}

// New builds the service (exported for tests).
func New(ctx *cordis.Context, store *session.Store, pst *persistence.Store, res materializer, cfg Config) *Service {
	if cfg.MaxNoteBytes < 1 {
		cfg.MaxNoteBytes = defaultMaxNoteBytes
	}
	return &Service{ctx: ctx, sessions: store, pst: pst, resolver: res, maxNoteBytes: cfg.MaxNoteBytes, locks: map[string]*sync.Mutex{}}
}

func toInt(v any) (int, bool) {
	switch n := v.(type) {
	case int:
		return n, true
	case int64:
		return int(n), true
	case float64:
		if n != float64(int(n)) {
			return 0, false
		}
		return int(n), true
	}
	return 0, false
}

type listReq struct {
	SessionID string `json:"sessionId"`
}

type putReq struct {
	SessionID string  `json:"sessionId"`
	MessageID string  `json:"messageId"`
	Rating    string  `json:"rating"`
	Note      *string `json:"note"`
	Category  *string `json:"category"`
	IfVersion *string `json:"ifVersion"`
}

type deleteReq struct {
	SessionID string `json:"sessionId"`
	MessageID string `json:"messageId"`
	IfVersion string `json:"ifVersion"`
}

func (s *Service) register(g *gateway.Gateway) {
	gateway.RegisterTyped[listReq](g, "messageFeedback/list", func(_ *cordis.Context, r listReq) (any, *gateway.RpcError) {
		if r.SessionID == "" {
			return nil, gateway.RpcErr(gateway.CodeBadRequest, "sessionId is required", nil)
		}
		return s.List(r.SessionID)
	})
	gateway.RegisterTyped[putReq](g, "messageFeedback/put", func(_ *cordis.Context, r putReq) (any, *gateway.RpcError) {
		if r.SessionID == "" || r.MessageID == "" {
			return nil, gateway.RpcErr(gateway.CodeBadRequest, "sessionId and messageId are required", nil)
		}
		if r.Rating != "positive" && r.Rating != "negative" {
			return nil, gateway.RpcErr(gateway.CodeBadRequest, fmt.Sprintf("invalid rating %q", r.Rating), nil)
		}
		if r.Category != nil && !IsCategory(*r.Category) {
			return nil, gateway.RpcErr(gateway.CodeBadRequest, fmt.Sprintf("invalid category %q", *r.Category), nil)
		}
		return s.Put(r)
	})
	gateway.RegisterTyped[deleteReq](g, "messageFeedback/delete", func(_ *cordis.Context, r deleteReq) (any, *gateway.RpcError) {
		if r.SessionID == "" || r.MessageID == "" || r.IfVersion == "" {
			return nil, gateway.RpcErr(gateway.CodeBadRequest, "sessionId, messageId and ifVersion are required", nil)
		}
		return s.Delete(r)
	})
}

func success(v any) map[string]any { return map[string]any{"ok": true, "value": v} }

func rejected(e map[string]any) map[string]any { return map[string]any{"ok": false, "error": e} }

// lock serializes complete operations per Session (dsh operationTails).
func (s *Service) lock(id string) func() {
	s.mu.Lock()
	l, ok := s.locks[id]
	if !ok {
		l = &sync.Mutex{}
		s.locks[id] = l
	}
	s.mu.Unlock()
	l.Lock()
	return l.Unlock
}

// resolve returns the target Session, or nil when no Session carries id.
func (s *Service) resolve(id string) (*session.Session, *gateway.RpcError) {
	if sess, ok := s.sessions.Get(id); ok {
		return sess, nil
	}
	h, err := s.pst.Stat(id)
	if err != nil {
		return nil, gateway.RpcErr(gateway.CodeInternal, err.Error(), nil)
	}
	if h == nil {
		return nil, nil
	}
	sess, err := s.resolver.Materialize(id)
	if err != nil {
		return nil, gateway.RpcErr(gateway.CodeInternal, err.Error(), nil)
	}
	return sess, nil
}

func notFound(id string) map[string]any {
	return rejected(map[string]any{"code": "session-not-found", "sessionId": id})
}

// List reads the current feedback items (dsh list).
func (s *Service) List(sessionID string) (any, *gateway.RpcError) {
	defer s.lock(sessionID)()
	sess, rerr := s.resolve(sessionID)
	if rerr != nil {
		return nil, rerr
	}
	if sess == nil {
		return notFound(sessionID), nil
	}
	items := CurrentItems(sessionID, sess.Events())
	if items == nil {
		items = []Item{}
	}
	return success(map[string]any{"items": items}), nil
}

// Put creates or replaces one item after checking its version (dsh put).
func (s *Service) Put(r putReq) (any, *gateway.RpcError) {
	if r.Note != nil {
		if strings.TrimSpace(*r.Note) == "" {
			return rejected(map[string]any{"code": "note-blank"}), nil
		}
		if n := len(*r.Note); n > s.maxNoteBytes {
			return rejected(map[string]any{"code": "note-too-large", "maxBytes": s.maxNoteBytes, "actualBytes": n}), nil
		}
	}
	defer s.lock(r.SessionID)()
	sess, rerr := s.resolve(r.SessionID)
	if rerr != nil {
		return nil, rerr
	}
	if sess == nil {
		return notFound(r.SessionID), nil
	}
	events := sess.Events()
	if !hasAssistantMessage(events, r.MessageID) {
		return rejected(map[string]any{"code": "target-not-found", "sessionId": r.SessionID, "messageId": r.MessageID}), nil
	}
	existing := findItem(CurrentItems(r.SessionID, events), r.MessageID)
	observed := ""
	if r.IfVersion != nil {
		observed = *r.IfVersion
	}
	current := ""
	if existing != nil {
		current = existing.Version
	}
	if (r.IfVersion == nil) != (existing == nil) || observed != current {
		return rejected(versionConflict(existing)), nil
	}
	note, category := deref(r.Note), deref(r.Category)
	if existing != nil && existing.Rating == r.Rating && existing.Note == note && existing.Category == category {
		// Matching no-op: keep the version, append nothing.
		return success(*existing), nil
	}
	now := time.Now().UnixMilli()
	item := Item{MessageID: r.MessageID, Rating: r.Rating, Note: note, Category: category, Version: crypto.RandomUUID(), CreatedAt: now, UpdatedAt: now}
	if existing != nil {
		item.CreatedAt = existing.CreatedAt
		item.UpdatedAt = max(now, existing.UpdatedAt)
	}
	if err := s.commit(sess, EventPut, map[string]any{"sessionId": r.SessionID, "item": item}); err != nil {
		return nil, gateway.RpcErr(gateway.CodeInternal, err.Error(), nil)
	}
	return success(item), nil
}

// Delete removes one item after checking its version; absence succeeds
// without an event (dsh delete).
func (s *Service) Delete(r deleteReq) (any, *gateway.RpcError) {
	defer s.lock(r.SessionID)()
	sess, rerr := s.resolve(r.SessionID)
	if rerr != nil {
		return nil, rerr
	}
	if sess == nil {
		return notFound(r.SessionID), nil
	}
	if existing := findItem(CurrentItems(r.SessionID, sess.Events()), r.MessageID); existing != nil {
		if r.IfVersion != existing.Version {
			return rejected(versionConflict(existing)), nil
		}
		if err := s.commit(sess, EventDelete, map[string]any{"sessionId": r.SessionID, "messageId": r.MessageID}); err != nil {
			return nil, gateway.RpcErr(gateway.CodeInternal, err.Error(), nil)
		}
	}
	return success(map[string]any{"absent": true}), nil
}

// commit appends one mutation, waits until it is durable, then notifies
// feedback/committed observers.
func (s *Service) commit(sess *session.Session, typ string, data map[string]any) error {
	sess.Append(typ, data)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := s.pst.Flush(ctx, sess); err != nil {
		return fmt.Errorf("message-feedback: feedback is not durable for session %q: %w", sess.ID(), err)
	}
	if err := cordis.Parallel(s.ctx, Committed, CommittedPayload{
		Meta:                sess.Header(),
		InheritedEventCount: inheritedCount(sess),
		Events:              sess.Events(),
	}); err != nil {
		s.ctx.Logger().Warn("message-feedback: committed feedback observer failed", "error", err)
	}
	return nil
}

// inheritedCount is the number of log events seeded from the parent's
// log (dsh inheritedEventCount; header.seedLength).
func inheritedCount(sess *session.Session) int { return sess.Header().SeedLength }

func deref(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func versionConflict(current *Item) map[string]any {
	if current == nil {
		return map[string]any{"code": "version-conflict", "current": nil}
	}
	return map[string]any{"code": "version-conflict", "current": *current}
}

func findItem(items []Item, messageID string) *Item {
	for i := range items {
		if items[i].MessageID == messageID {
			return &items[i]
		}
	}
	return nil
}

// hasAssistantMessage reports whether messageID names an append-origin
// assistant message (dsh deriveEventMessage on isAppendSurfaceEvent).
func hasAssistantMessage(events []session.Event, messageID string) bool {
	for _, ev := range events {
		if ev.Type != "assistant/message" || !ev.SurfaceOp.Append {
			continue
		}
		data, _ := ev.Data.(map[string]any)
		msg, _ := data["message"].(map[string]any)
		if id, _ := msg["id"].(string); id == messageID {
			return true
		}
	}
	return false
}

// CurrentItems folds the Session log into the current items, in
// first-creation order (dsh currentItems). Events owned by another
// Session (a fork's inherited prefix) are ignored.
func CurrentItems(sessionID string, events []session.Event) []Item {
	var order []string
	items := map[string]Item{}
	for _, ev := range events {
		data, _ := ev.Data.(map[string]any)
		if data == nil {
			continue
		}
		if owner, _ := data["sessionId"].(string); owner != sessionID {
			continue
		}
		switch ev.Type {
		case EventPut:
			item, ok := decodeItem(data["item"])
			if !ok {
				continue
			}
			if _, seen := items[item.MessageID]; !seen {
				order = append(order, item.MessageID)
			}
			items[item.MessageID] = item
		case EventDelete:
			id, _ := data["messageId"].(string)
			if _, seen := items[id]; seen {
				delete(items, id)
				for i, v := range order {
					if v == id {
						order = append(order[:i], order[i+1:]...)
						break
					}
				}
			}
		}
	}
	out := make([]Item, 0, len(order))
	for _, id := range order {
		out = append(out, items[id])
	}
	return out
}

func decodeItem(v any) (Item, bool) {
	m, ok := v.(map[string]any)
	if !ok {
		return Item{}, false
	}
	var it Item
	it.MessageID, _ = m["messageId"].(string)
	it.Rating, _ = m["rating"].(string)
	it.Note, _ = m["note"].(string)
	it.Category, _ = m["category"].(string)
	it.Version, _ = m["version"].(string)
	c, ok1 := toInt64(m["createdAt"])
	u, ok2 := toInt64(m["updatedAt"])
	if it.MessageID == "" || it.Version == "" || (it.Rating != "positive" && it.Rating != "negative") || !ok1 || !ok2 {
		return Item{}, false
	}
	it.CreatedAt, it.UpdatedAt = c, u
	return it, true
}

func toInt64(v any) (int64, bool) {
	switch n := v.(type) {
	case int64:
		return n, true
	case int:
		return int64(n), true
	case float64:
		return int64(n), true
	case interface{ Int64() (int64, error) }:
		i, err := n.Int64()
		return i, err == nil
	}
	return 0, false
}
