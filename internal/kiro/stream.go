package kiro

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/google/uuid"
)

type SSEEvent struct {
	Event string
	Data  map[string]any
}

func (e SSEEvent) Bytes() []byte {
	b, _ := json.Marshal(e.Data)
	return []byte("event: " + e.Event + "\ndata: " + string(b) + "\n\n")
}

type blockState struct {
	kind    string
	started bool
	stopped bool
}

type toolAccum struct {
	index int
	id    string
	name  string
	buf   strings.Builder
}

// StreamTranslator converts Kiro EventStream frames into Anthropic Messages SSE events
// and also supports assembling a non-streaming Anthropic Message JSON response.
type StreamTranslator struct {
	messageID       string
	model           string
	thinkingEnabled bool
	toolReverse     map[string]string

	estInputTokens  int
	outputTokens    int
	exactUsage      *TokenUsage
	ctxInputTokens  *int
	stopReason      string
	hasToolUse      bool

	messageStarted bool
	nextIndex      int
	blocks         map[int]*blockState

	textBlockIdx     int
	thinkingBlockIdx int
	inXMLThinking    bool
	xmlThinkingDone  bool
	xmlBuf           string

	activeTools map[string]*toolAccum
}

func NewStreamTranslator(model string, estInput int, thinkingEnabled bool, toolReverse map[string]string) *StreamTranslator {
	return &StreamTranslator{
		messageID:        "msg_" + strings.ReplaceAll(uuid.NewString(), "-", ""),
		model:            model,
		thinkingEnabled:  thinkingEnabled,
		toolReverse:      toolReverse,
		estInputTokens:   estInput,
		blocks:           map[int]*blockState{},
		textBlockIdx:     -1,
		thinkingBlockIdx: -1,
		activeTools:      map[string]*toolAccum{},
	}
}

func (t *StreamTranslator) StartEvents() []SSEEvent {
	if t.messageStarted {
		return nil
	}
	t.messageStarted = true
	return []SSEEvent{{
		Event: "message_start",
		Data: map[string]any{
			"type": "message_start",
			"message": map[string]any{
				"id":            t.messageID,
				"type":          "message",
				"role":          "assistant",
				"content":       []any{},
				"model":         t.model,
				"stop_reason":   nil,
				"stop_sequence": nil,
				"usage": map[string]any{
					"input_tokens":  t.estInputTokens,
					"output_tokens": 1,
				},
			},
		},
	}}
}

func (t *StreamTranslator) ProcessFrame(f Frame) ([]SSEEvent, error) {
	if f.MessageType == "error" || f.MessageType == "exception" {
		code := f.ErrorCode
		if code == "" {
			code = f.ExceptionType
		}
		return nil, fmt.Errorf("upstream %s (%s): %s", f.MessageType, code, string(f.Payload))
	}

	switch f.EventType {
	case "assistantResponseEvent":
		ev, err := decodePayload[AssistantResponseEvent](f)
		if err != nil || ev.Content == "" {
			return nil, nil
		}
		return t.onText(ev.Content), nil

	case "reasoningContentEvent":
		ev, err := decodePayload[ReasoningContentEvent](f)
		if err != nil {
			return nil, nil
		}
		return t.onReasoning(ev), nil

	case "toolUseEvent":
		ev, err := decodePayload[ToolUseEvent](f)
		if err != nil {
			return nil, nil
		}
		return t.onToolUse(ev), nil

	case "contextUsageEvent":
		ev, err := decodePayload[ContextUsageEvent](f)
		if err == nil && ev.ContextUsagePercentage > 0 {
			toks := int(ev.ContextUsagePercentage * float64(ContextWindow(t.model)) / 100.0)
			t.ctxInputTokens = &toks
		}
		return nil, nil

	case "metadataEvent":
		ev, err := decodePayload[MetadataEvent](f)
		if err == nil {
			if ev.TokenUsage != nil {
				u := *ev.TokenUsage
				t.exactUsage = &u
			}
			if sr := mapStopReason(ev.StopReason); sr != "" {
				t.stopReason = sr
			}
		}
		return nil, nil
	}
	return nil, nil
}

func (t *StreamTranslator) FinishEvents() []SSEEvent {
	var events []SSEEvent
	if !t.messageStarted {
		events = append(events, t.StartEvents()...)
	}

	// Flush any buffered XML thinking text.
	if t.xmlBuf != "" {
		rem := t.xmlBuf
		t.xmlBuf = ""
		if t.inXMLThinking {
			events = append(events, t.emitThinkingDelta(rem)...)
			t.inXMLThinking = false
			events = append(events, t.closeThinkingBlock(thinkingSigDummy)...)
		} else {
			events = append(events, t.emitTextDelta(rem)...)
		}
	}

	// Close all open blocks in index order.
	indices := make([]int, 0, len(t.blocks))
	for idx := range t.blocks {
		indices = append(indices, idx)
	}
	sort.Ints(indices)
	for _, idx := range indices {
		b := t.blocks[idx]
		if b.started && !b.stopped {
			if b.kind == "thinking" {
				events = append(events, t.closeThinkingBlock(thinkingSigDummy)...)
			} else {
				b.stopped = true
				events = append(events, blockStopEvent(idx))
			}
		}
	}

	stopReason := t.stopReason
	if stopReason == "" {
		if t.hasToolUse {
			stopReason = "tool_use"
		} else {
			stopReason = "end_turn"
		}
	}

	usage := t.finalUsage()
	events = append(events,
		SSEEvent{
			Event: "message_delta",
			Data: map[string]any{
				"type":  "message_delta",
				"delta": map[string]any{"stop_reason": stopReason, "stop_sequence": nil},
				"usage": usage,
			},
		},
		SSEEvent{
			Event: "message_stop",
			Data:  map[string]any{"type": "message_stop"},
		},
	)
	return events
}

func (t *StreamTranslator) onReasoning(ev ReasoningContentEvent) []SSEEvent {
	var events []SSEEvent
	if ev.RedactedContent != "" {
		events = append(events, t.closeOpenTextBlock()...)
		events = append(events, t.closeThinkingBlock("")...)
		idx := t.allocBlock("redacted_thinking")
		events = append(events,
			SSEEvent{
				Event: "content_block_start",
				Data: map[string]any{
					"type":          "content_block_start",
					"index":         idx,
					"content_block": map[string]any{"type": "redacted_thinking", "data": ev.RedactedContent},
				},
			},
			blockStopEvent(idx),
		)
		t.blocks[idx].stopped = true
		return events
	}
	if ev.Text != "" {
		events = append(events, t.closeOpenTextBlock()...)
		t.outputTokens += max(1, len(ev.Text)/4)
		events = append(events, t.emitThinkingDelta(ev.Text)...)
	}
	if ev.Signature != "" && t.thinkingBlockIdx >= 0 {
		events = append(events, t.closeThinkingBlock(ev.Signature)...)
	}
	return events
}

func (t *StreamTranslator) onText(text string) []SSEEvent {
	var events []SSEEvent
	// Close any native reasoning block before assistant text begins.
	if t.thinkingBlockIdx >= 0 && !t.inXMLThinking {
		events = append(events, t.closeThinkingBlock(thinkingSigDummy)...)
	}
	t.outputTokens += max(1, len(text)/4)
	if !t.thinkingEnabled || t.xmlThinkingDone {
		return append(events, t.emitTextDelta(text)...)
	}

	// Extract optional <thinking>...</thinking> prefix for older models.
	t.xmlBuf += text
	for {
		if !t.inXMLThinking {
			trimmed := strings.TrimLeft(t.xmlBuf, " \t\r\n")
			if trimmed != "" && !strings.HasPrefix(trimmed, "<thinking>") && !strings.HasPrefix("<thinking>", trimmed) {
				t.xmlThinkingDone = true
				rem := t.xmlBuf
				t.xmlBuf = ""
				return append(events, t.emitTextDelta(rem)...)
			}
			if start := strings.Index(t.xmlBuf, "<thinking>"); start >= 0 && strings.TrimSpace(t.xmlBuf[:start]) == "" {
				t.inXMLThinking = true
				t.xmlBuf = strings.TrimPrefix(t.xmlBuf[start+len("<thinking>"):], "\n")
				continue
			}
			return events
		}
		if end := strings.Index(t.xmlBuf, "</thinking>"); end >= 0 {
			if body := t.xmlBuf[:end]; body != "" {
				events = append(events, t.emitThinkingDelta(body)...)
			}
			t.inXMLThinking = false
			t.xmlThinkingDone = true
			events = append(events, t.closeThinkingBlock(thinkingSigDummy)...)
			t.xmlBuf = strings.TrimLeft(t.xmlBuf[end+len("</thinking>"):], "\r\n")
			continue
		}
		safe := len(t.xmlBuf) - len("</thinking>")
		if safe > 0 {
			events = append(events, t.emitThinkingDelta(t.xmlBuf[:safe])...)
			t.xmlBuf = t.xmlBuf[safe:]
		}
		return events
	}
}

func (t *StreamTranslator) onToolUse(ev ToolUseEvent) []SSEEvent {
	var events []SSEEvent
	events = append(events, t.closeOpenTextBlock()...)
	if t.thinkingBlockIdx >= 0 {
		events = append(events, t.closeThinkingBlock(thinkingSigDummy)...)
	}

	id := ev.ToolUseID
	if id == "" {
		id = "toolu_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	}
	acc, exists := t.activeTools[id]
	if !exists {
		t.hasToolUse = true
		clientName := ev.Name
		if orig, ok := t.toolReverse[ev.Name]; ok {
			clientName = orig
		}
		idx := t.allocBlock("tool_use")
		acc = &toolAccum{index: idx, id: id, name: clientName}
		t.activeTools[id] = acc
		events = append(events, SSEEvent{
			Event: "content_block_start",
			Data: map[string]any{
				"type":  "content_block_start",
				"index": idx,
				"content_block": map[string]any{
					"type":  "tool_use",
					"id":    id,
					"name":  clientName,
					"input": map[string]any{},
				},
			},
		})
	}
	if ev.Input != "" {
		acc.buf.WriteString(ev.Input)
		t.outputTokens += max(1, len(ev.Input)/4)
		events = append(events, SSEEvent{
			Event: "content_block_delta",
			Data: map[string]any{
				"type":  "content_block_delta",
				"index": acc.index,
				"delta": map[string]any{
					"type":         "input_json_delta",
					"partial_json": ev.Input,
				},
			},
		})
	}
	if ev.Stop {
		if b := t.blocks[acc.index]; b != nil && !b.stopped {
			b.stopped = true
			events = append(events, blockStopEvent(acc.index))
		}
		delete(t.activeTools, id)
	}
	return events
}

func (t *StreamTranslator) allocBlock(kind string) int {
	idx := t.nextIndex
	t.nextIndex++
	t.blocks[idx] = &blockState{kind: kind, started: true}
	return idx
}

func (t *StreamTranslator) emitTextDelta(text string) []SSEEvent {
	if text == "" {
		return nil
	}
	var events []SSEEvent
	if t.textBlockIdx < 0 || t.blocks[t.textBlockIdx].stopped {
		t.textBlockIdx = t.allocBlock("text")
		events = append(events, SSEEvent{
			Event: "content_block_start",
			Data: map[string]any{
				"type":          "content_block_start",
				"index":         t.textBlockIdx,
				"content_block": map[string]any{"type": "text", "text": ""},
			},
		})
	}
	events = append(events, SSEEvent{
		Event: "content_block_delta",
		Data: map[string]any{
			"type":  "content_block_delta",
			"index": t.textBlockIdx,
			"delta": map[string]any{"type": "text_delta", "text": text},
		},
	})
	return events
}

func (t *StreamTranslator) emitThinkingDelta(text string) []SSEEvent {
	var events []SSEEvent
	if t.thinkingBlockIdx < 0 || t.blocks[t.thinkingBlockIdx].stopped {
		t.thinkingBlockIdx = t.allocBlock("thinking")
		events = append(events, SSEEvent{
			Event: "content_block_start",
			Data: map[string]any{
				"type":          "content_block_start",
				"index":         t.thinkingBlockIdx,
				"content_block": map[string]any{"type": "thinking", "thinking": ""},
			},
		})
	}
	if text != "" {
		events = append(events, SSEEvent{
			Event: "content_block_delta",
			Data: map[string]any{
				"type":  "content_block_delta",
				"index": t.thinkingBlockIdx,
				"delta": map[string]any{"type": "thinking_delta", "thinking": text},
			},
		})
	}
	return events
}

func (t *StreamTranslator) closeOpenTextBlock() []SSEEvent {
	if t.textBlockIdx < 0 {
		return nil
	}
	idx := t.textBlockIdx
	t.textBlockIdx = -1
	if b := t.blocks[idx]; b != nil && !b.stopped {
		b.stopped = true
		return []SSEEvent{blockStopEvent(idx)}
	}
	return nil
}

func (t *StreamTranslator) closeThinkingBlock(sig string) []SSEEvent {
	if t.thinkingBlockIdx < 0 {
		return nil
	}
	idx := t.thinkingBlockIdx
	t.thinkingBlockIdx = -1
	b := t.blocks[idx]
	if b == nil || b.stopped {
		return nil
	}
	b.stopped = true
	var events []SSEEvent
	if sig != "" {
		events = append(events, SSEEvent{
			Event: "content_block_delta",
			Data: map[string]any{
				"type":  "content_block_delta",
				"index": idx,
				"delta": map[string]any{"type": "signature_delta", "signature": sig},
			},
		})
	}
	events = append(events, blockStopEvent(idx))
	return events
}

func (t *StreamTranslator) finalUsage() map[string]any {
	if t.exactUsage != nil {
		u := map[string]any{
			"input_tokens":  max(0, t.exactUsage.UncachedInputTokens),
			"output_tokens": max(1, t.exactUsage.OutputTokens),
		}
		if t.exactUsage.CacheReadInputTokens > 0 {
			u["cache_read_input_tokens"] = t.exactUsage.CacheReadInputTokens
		}
		if t.exactUsage.CacheWriteInputTokens > 0 {
			u["cache_creation_input_tokens"] = t.exactUsage.CacheWriteInputTokens
		}
		return u
	}
	inTok := t.estInputTokens
	if t.ctxInputTokens != nil && *t.ctxInputTokens > 0 {
		inTok = *t.ctxInputTokens
	}
	return map[string]any{
		"input_tokens":  max(1, inTok),
		"output_tokens": max(1, t.outputTokens),
	}
}

func blockStopEvent(index int) SSEEvent {
	return SSEEvent{
		Event: "content_block_stop",
		Data:  map[string]any{"type": "content_block_stop", "index": index},
	}
}

func mapStopReason(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "max_tokens", "length":
		return "max_tokens"
	case "stop_sequence":
		return "stop_sequence"
	case "content_filtered", "refusal":
		return "refusal"
	case "tool_use":
		return "tool_use"
	case "end_turn":
		return "end_turn"
	}
	return ""
}

// AssembleMessage collapses collected SSE events into a standard non-streaming Anthropic Message object.
func AssembleMessage(events []SSEEvent) map[string]any {
	msg := map[string]any{
		"id":            "",
		"type":          "message",
		"role":          "assistant",
		"content":       []map[string]any{},
		"model":         "",
		"stop_reason":   "end_turn",
		"stop_sequence": nil,
		"usage":         map[string]any{"input_tokens": 0, "output_tokens": 0},
	}
	blocks := map[int]map[string]any{}
	toolJSON := map[int]*strings.Builder{}

	for _, ev := range events {
		switch ev.Event {
		case "message_start":
			if m, ok := ev.Data["message"].(map[string]any); ok {
				msg["id"] = m["id"]
				msg["model"] = m["model"]
				if u, ok := m["usage"].(map[string]any); ok {
					msg["usage"] = u
				}
			}
		case "content_block_start":
			idx, _ := ev.Data["index"].(int)
			if cb, ok := ev.Data["content_block"].(map[string]any); ok {
				cp := map[string]any{}
				for k, v := range cb {
					cp[k] = v
				}
				blocks[idx] = cp
				if cp["type"] == "tool_use" {
					toolJSON[idx] = &strings.Builder{}
				}
			}
		case "content_block_delta":
			idx, _ := ev.Data["index"].(int)
			delta, _ := ev.Data["delta"].(map[string]any)
			cb := blocks[idx]
			if cb == nil || delta == nil {
				continue
			}
			switch delta["type"] {
			case "text_delta":
				prev, _ := cb["text"].(string)
				add, _ := delta["text"].(string)
				cb["text"] = prev + add
			case "thinking_delta":
				prev, _ := cb["thinking"].(string)
				add, _ := delta["thinking"].(string)
				cb["thinking"] = prev + add
			case "signature_delta":
				if sig, _ := delta["signature"].(string); sig != "" {
					cb["signature"] = sig
				}
			case "input_json_delta":
				if pj, _ := delta["partial_json"].(string); pj != "" && toolJSON[idx] != nil {
					toolJSON[idx].WriteString(pj)
				}
			}
		case "message_delta":
			if d, ok := ev.Data["delta"].(map[string]any); ok {
				if sr, ok := d["stop_reason"]; ok {
					msg["stop_reason"] = sr
				}
			}
			if u, ok := ev.Data["usage"].(map[string]any); ok {
				msg["usage"] = u
			}
		}
	}

	indices := make([]int, 0, len(blocks))
	for idx := range blocks {
		indices = append(indices, idx)
	}
	sort.Ints(indices)
	content := make([]map[string]any, 0, len(indices))
	for _, idx := range indices {
		cb := blocks[idx]
		if cb["type"] == "tool_use" && toolJSON[idx] != nil {
			raw := strings.TrimSpace(toolJSON[idx].String())
			var parsed any
			if raw != "" && json.Unmarshal([]byte(raw), &parsed) == nil && parsed != nil {
				cb["input"] = parsed
			} else {
				cb["input"] = map[string]any{}
			}
		}
		content = append(content, cb)
	}
	msg["content"] = content
	return msg
}
