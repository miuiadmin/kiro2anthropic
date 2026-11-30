package kiro

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestMapModel(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"claude-opus-5.5", "claude-opus-5.5"},
		{"claude-opus-5-5", "claude-opus-5.5"},
		{"claude-sonnet-4-6-20260217", "claude-sonnet-4.6"},
		{"claude-opus-4-7-thinking", "claude-opus-4.7"},
		{"claude-3-5-sonnet", "claude-sonnet-3.5"},
		{"gpt-6.2-astra", "gpt-6.2-astra"},
		{"gpt-6.2-astra-thinking", "gpt-6.2-astra"},
		{"auto", "auto"},
		{"", ""},
	}
	for _, tc := range cases {
		if got := MapModel(tc.in); got != tc.want {
			t.Errorf("MapModel(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestConvertRequestToolsAndSystem(t *testing.T) {
	longName := strings.Repeat("a", 70)
	raw := `{
		"model": "claude-sonnet-5-5",
		"max_tokens": 1024,
		"system": [{"type": "text", "text": "You are terse."}],
		"tools": [
			{"name": "` + longName + `", "description": "Long tool", "input_schema": {"type": "object", "properties": {"x": {"type": "string"}}, "$schema": "http://json-schema.org/draft-07/schema#"}},
			{"type": "web_search_20250305", "name": "web_search"}
		],
		"messages": [
			{"role": "user", "content": "call the tool"},
			{"role": "assistant", "content": [{"type": "tool_use", "id": "tu_1", "name": "` + longName + `", "input": {"x": "hi"}}]},
			{"role": "user", "content": [{"type": "text", "text": "actually nevermind"}]}
		]
	}`
	req, err := ParseAnthropicRequest([]byte(raw))
	if err != nil {
		t.Fatalf("ParseAnthropicRequest: %v", err)
	}
	conv, err := ConvertRequest(req)
	if err != nil {
		t.Fatalf("ConvertRequest: %v", err)
	}
	if conv.MappedModel != "claude-sonnet-5.5" {
		t.Fatalf("MappedModel = %q, want claude-sonnet-5.5", conv.MappedModel)
	}
	// System prompt produces 2 history entries + user + assistant = 4 entries.
	if len(conv.Request.ConversationState.History) != 4 {
		t.Fatalf("History len = %d, want 4", len(conv.Request.ConversationState.History))
	}
	// web_search filtered out; long tool shortened to <= 63 chars.
	tools := conv.Request.ConversationState.CurrentMessage.UserInputMessage.UserInputMessageContext.Tools
	if len(tools) != 1 {
		t.Fatalf("Tools len = %d, want 1", len(tools))
	}
	shortName := tools[0].ToolSpecification.Name
	if len(shortName) > toolNameMaxLen {
		t.Fatalf("short tool name len = %d > %d", len(shortName), toolNameMaxLen)
	}
	if conv.ToolNameReverse[shortName] != longName {
		t.Fatalf("reverse map mismatch: got %q", conv.ToolNameReverse[shortName])
	}
	// Orphan tool_use tu_1 must have an injected error toolResult on the final user message.
	trs := conv.Request.ConversationState.CurrentMessage.UserInputMessage.UserInputMessageContext.ToolResults
	if len(trs) != 1 || trs[0].ToolUseID != "tu_1" || !trs[0].IsError {
		t.Fatalf("expected repaired orphan toolResult for tu_1, got %+v", trs)
	}
}

func TestStreamTranslatorTextThinkingToolAndUsage(t *testing.T) {
	tr := NewStreamTranslator("claude-sonnet-5.5", 42, true, map[string]string{"short_fn": "original_long_fn"})
	events := append([]SSEEvent{}, tr.StartEvents()...)

	frames := []Frame{
		{MessageType: "event", EventType: "reasoningContentEvent", Payload: []byte(`{"text":"let me think"}`)},
		{MessageType: "event", EventType: "reasoningContentEvent", Payload: []byte(`{"signature":"sig_real"}`)},
		{MessageType: "event", EventType: "assistantResponseEvent", Payload: []byte(`{"content":"Hello "}`)},
		{MessageType: "event", EventType: "assistantResponseEvent", Payload: []byte(`{"content":"world"}`)},
		{MessageType: "event", EventType: "toolUseEvent", Payload: []byte(`{"name":"short_fn","toolUseId":"toolu_123","input":"{\"a\":"}`)},
		{MessageType: "event", EventType: "toolUseEvent", Payload: []byte(`{"name":"short_fn","toolUseId":"toolu_123","input":"1}","stop":true}`)},
		{MessageType: "event", EventType: "metadataEvent", Payload: []byte(`{"tokenUsage":{"uncachedInputTokens":120,"outputTokens":35,"cacheReadInputTokens":50}}`)},
	}
	for _, f := range frames {
		evs, err := tr.ProcessFrame(f)
		if err != nil {
			t.Fatalf("ProcessFrame(%s): %v", f.EventType, err)
		}
		events = append(events, evs...)
	}
	events = append(events, tr.FinishEvents()...)

	msg := AssembleMessage(events)
	if msg["stop_reason"] != "tool_use" {
		t.Fatalf("stop_reason = %v, want tool_use", msg["stop_reason"])
	}
	content := msg["content"].([]map[string]any)
	if len(content) != 3 {
		b, _ := json.Marshal(content)
		t.Fatalf("content blocks = %d, want 3: %s", len(content), string(b))
	}
	if content[0]["type"] != "thinking" || content[0]["thinking"] != "let me think" || content[0]["signature"] != "sig_real" {
		t.Fatalf("unexpected thinking block: %+v", content[0])
	}
	if content[1]["type"] != "text" || content[1]["text"] != "Hello world" {
		t.Fatalf("unexpected text block: %+v", content[1])
	}
	if content[2]["type"] != "tool_use" || content[2]["name"] != "original_long_fn" {
		t.Fatalf("unexpected tool_use block: %+v", content[2])
	}
	usage := msg["usage"].(map[string]any)
	if usage["input_tokens"] != 120 || usage["output_tokens"] != 35 || usage["cache_read_input_tokens"] != 50 {
		t.Fatalf("unexpected usage: %+v", usage)
	}
}
