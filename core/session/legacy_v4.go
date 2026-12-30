package session

import (
	"encoding/json"

	"go-harness/util/losslessjson"
)

// upgradeLegacyEventV4 lifts a V3 event to the dsh 0.1.7 session format V4
// on read: tool/result below, and system/message sources
// (upgradeLegacySystemSource).
//
// For a V3 tool/result event (dsh session-format-v3-to-v4 "tool-result
// representation") data.message changes from
//
//	{role: "user", content: [{type: "tool-result", toolCallId, content, isError?}], source}
//
// to
//
//	{role: "tool", toolCallId, content, isError?, source}
//
// The 0.1.7 client reads message.content / message.isError directly, so a
// restored V3 session rendered its tool results wrong. The rewrite works on
// the raw JSON maps so fields this port does not model survive; the durable
// file is not rewritten (the next checkpoint persists the V4 shape). Any
// other event, or a data shape it does not recognize, is returned as is.
func upgradeLegacyEventV4(ev Event) Event {
	if ev.Type == "system/message" {
		return upgradeLegacySystemSource(ev)
	}
	if ev.Type != "tool/result" {
		return ev
	}
	raw, err := losslessjson.Marshal(ev.Data)
	if err != nil {
		return ev
	}
	var data map[string]json.RawMessage
	if json.Unmarshal(raw, &data) != nil || data["message"] == nil {
		return ev
	}
	var msg map[string]json.RawMessage
	if json.Unmarshal(data["message"], &msg) != nil || string(msg["role"]) != `"user"` {
		return ev
	}
	var content []map[string]json.RawMessage
	if json.Unmarshal(msg["content"], &content) != nil || len(content) != 1 || string(content[0]["type"]) != `"tool-result"` {
		return ev
	}
	block := content[0]
	msg["role"] = json.RawMessage(`"tool"`)
	msg["content"] = block["content"]
	if msg["content"] == nil {
		msg["content"] = json.RawMessage(`[]`)
	}
	if callID := block["toolCallId"]; callID != nil {
		msg["toolCallId"] = callID
	} else {
		var src struct {
			CallID string `json:"callId"`
		}
		if json.Unmarshal(msg["source"], &src) == nil && src.CallID != "" {
			msg["toolCallId"], _ = json.Marshal(src.CallID)
		}
	}
	if string(block["isError"]) == "true" {
		msg["isError"] = json.RawMessage(`true`)
	}
	newMsg, err := json.Marshal(msg)
	if err != nil {
		return ev
	}
	data["message"] = newMsg
	newRaw, err := json.Marshal(data)
	if err != nil {
		return ev
	}
	upgraded, err := losslessjson.Unmarshal(newRaw)
	if err != nil {
		return ev
	}
	ev.Data = upgraded
	return ev
}

// upgradeLegacySystemSource renames a V3 system-prompt message source
// {kind: "plugin", plugin: "@deepseek-ai/dsh-system-prompt"} to the V4
// {kind: "system-prompt"} (dsh session-format-v3-to-v4 message sources).
func upgradeLegacySystemSource(ev Event) Event {
	raw, err := losslessjson.Marshal(ev.Data)
	if err != nil {
		return ev
	}
	var data map[string]json.RawMessage
	if json.Unmarshal(raw, &data) != nil || data["message"] == nil {
		return ev
	}
	var msg map[string]json.RawMessage
	if json.Unmarshal(data["message"], &msg) != nil {
		return ev
	}
	var src struct {
		Kind   string `json:"kind"`
		Plugin string `json:"plugin"`
	}
	if json.Unmarshal(msg["source"], &src) != nil || src.Kind != "plugin" || src.Plugin != "@deepseek-ai/dsh-system-prompt" {
		return ev
	}
	msg["source"] = json.RawMessage(`{"kind":"system-prompt"}`)
	newMsg, err := json.Marshal(msg)
	if err != nil {
		return ev
	}
	data["message"] = newMsg
	newRaw, err := json.Marshal(data)
	if err != nil {
		return ev
	}
	if upgraded, err := losslessjson.Unmarshal(newRaw); err == nil {
		ev.Data = upgraded
	}
	return ev
}
