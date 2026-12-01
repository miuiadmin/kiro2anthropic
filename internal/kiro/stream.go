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

const (
	// repeatTokenMaxLen is the maximum line length considered a short token.
	repeatTokenMaxLen = 8
	// repeatTokenThreshold is the number of identical consecutive lines that
	// marks an upstream repetition loop as degenerate.
	repeatTokenThreshold = 32
)

type blockState struct {
	kind    string
	started bool
	stopped bool
}

type toolAccum struct {
	index       int
	id          string
	name        string
	generatedID bool
	buf         strings.Builder
	// startBlock is the content_block map emitted in content_block_start. It is
	// kept so that a real upstream id arriving after a synthetic one can be
	// rekeyed in place (and so the assembled message keeps the real id).
	startBlock map[string]any
}

// StreamTranslator converts Kiro EventStream frames into Anthropic Messages SSE events
// and also supports assembling a non-streaming Anthropic Message JSON response.
type StreamTranslator struct {
	messageID       string
	model           string
	thinkingEnabled bool
	toolReverse     map[string]string

	estInputTokens    int
	outputTokens      int
	exactUsage        *TokenUsage
	ctxInputTokens    *int
	contextWindowFull bool
	stopReason        string
	hasToolUse        bool

	// RepeatTruncated reports that the upstream emitted a degenerate run of
	// identical short lines and that all later text deltas were dropped.
	RepeatTruncated bool

	// Truncated reports that upstream stopped because the model context window
	// was exhausted (stopReason model_context_window_exceeded or
	// context_window_exceeded) and the response was mapped to max_tokens.
	Truncated bool

	// finished marks that FinishEvents has been called; it makes FinishEvents
	// idempotent and stops further upstream frames from opening new blocks.
	finished bool
	// incompleteReason records why the stream is not complete; empty means the
	// stream ended normally.
	incompleteReason string
	// sawContent records that at least one text, thinking, redacted-thinking or
	// tool_use content block was produced.
	sawContent bool

	// Repeat detection state. repeatPartial holds the byte prefix of the current
	// (newline-free) line, capped at repeatTokenMaxLen; repeatOverflow records
	// that the current line already grew past that cap.
	repeatLast     string
	repeatCount    int
	repeatPartial  string
	repeatOverflow bool

	messageStarted bool
	nextIndex      int
	blocks         map[int]*blockState

	textBlockIdx     int
	thinkingBlockIdx int
	inXMLThinking    bool
	xmlThinkingDone  bool
	xmlBuf           string

	activeTools map[string]*toolAccum
	// toolOrder keeps the still-open tool calls in arrival order so an id-less
	// continuation fragment can be attached to the current one.
	toolOrder []*toolAccum
	// lastTool is the most recently opened or continued tool call.
	lastTool *toolAccum
	// toolAccums keeps every tool call keyed by block index, including closed
	// ones, for the end-of-stream completeness check.
	toolAccums map[int]*toolAccum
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
		toolAccums:       map[int]*toolAccum{},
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
	// Once the stream has been finished, late frames must not open new content
	// blocks: the message_stop was already emitted.
	if t.finished {
		return nil, nil
	}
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
		if err != nil {
			return nil, nil
		}
		// Percentages outside [0, 100] are unusable; keep the previous estimate.
		if ev.ContextUsagePercentage < 0 || ev.ContextUsagePercentage > 100 {
			return nil, nil
		}
		if ev.ContextUsagePercentage >= 100 {
			t.contextWindowFull = true
		}
		if ev.ContextUsagePercentage > 0 {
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
			if isContextWindowStopReason(ev.StopReason) {
				t.Truncated = true
			}
		}
		return nil, nil
	}
	return nil, nil
}

func (t *StreamTranslator) FinishEvents() []SSEEvent {
	// FinishEvents is idempotent: a second call must not emit duplicate
	// message_delta/message_stop or restart content blocks.
	if t.finished {
		return nil
	}
	t.finished = true
	t.incompleteReason = t.computeIncompleteReason()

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
		if b == nil || !b.started || b.stopped {
			continue
		}
		if b.kind == "thinking" && t.thinkingBlockIdx == idx {
			events = append(events, t.closeThinkingBlock(thinkingSigDummy)...)
			continue
		}
		// Any other open block (text, tool_use, or an orphaned thinking block)
		// is stopped directly so the emitted sequence stays well paired.
		b.stopped = true
		events = append(events, blockStopEvent(idx))
	}
	// Every block is closed now; no tool call is still in flight.
	t.activeTools = map[string]*toolAccum{}
	t.toolOrder = nil
	t.lastTool = nil

	stopReason := t.stopReason
	if t.RepeatTruncated {
		// A degenerate repetition loop ends the turn cleanly instead of surfacing
		// a synthetic error event to the client.
		stopReason = "end_turn"
	} else if stopReason == "" {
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

// Finished reports whether FinishEvents has already been called. Once it
// returns true, later ProcessFrame calls are ignored and FinishEvents returns
// nil.
func (t *StreamTranslator) Finished() bool {
	return t.finished
}

// IncompleteReason reports why the upstream stream did not complete. An empty
// string means the stream was complete. It is safe to call before FinishEvents:
// open tool calls, unparsable partial tool JSON and a stream that produced no
// content are reported immediately.
func (t *StreamTranslator) IncompleteReason() string {
	if t.finished {
		return t.incompleteReason
	}
	return t.computeIncompleteReason()
}

// computeIncompleteReason derives the incompleteness cause from the buffered
// translator state. Incomplete tool calls take precedence over an otherwise
// empty stream because they carry the actionable failure.
func (t *StreamTranslator) computeIncompleteReason() string {
	indices := make([]int, 0, len(t.toolAccums))
	for idx := range t.toolAccums {
		indices = append(indices, idx)
	}
	sort.Ints(indices)
	for _, idx := range indices {
		if acc := t.toolAccums[idx]; acc != nil && t.toolBlockOpen(acc.index) {
			return "incomplete tool input for " + acc.label()
		}
	}
	for _, idx := range indices {
		acc := t.toolAccums[idx]
		if acc == nil {
			continue
		}
		raw := strings.TrimSpace(acc.buf.String())
		if raw == "" {
			continue
		}
		var parsed any
		if json.Unmarshal([]byte(raw), &parsed) != nil {
			return "incomplete tool input for " + acc.label()
		}
	}
	if !t.sawContent {
		return "empty upstream stream"
	}
	return ""
}

// label identifies a tool call for diagnostics, preferring the real upstream id
// and falling back to the (more readable) tool name for synthetic ids.
func (a *toolAccum) label() string {
	if a.id != "" && !a.generatedID {
		return a.id
	}
	if a.name != "" {
		return a.name
	}
	if a.id != "" {
		return a.id
	}
	return "unknown tool"
}

// Validate checks that every content block which was started also has been
// stopped. After FinishEvents it should return nil; it exists so tests and
// diagnostics can assert that content_block_start/content_block_stop pairs are
// balanced.
func (t *StreamTranslator) Validate() error {
	indices := make([]int, 0, len(t.blocks))
	for idx := range t.blocks {
		indices = append(indices, idx)
	}
	sort.Ints(indices)
	for _, idx := range indices {
		b := t.blocks[idx]
		if b != nil && b.started && !b.stopped {
			return fmt.Errorf("content block %d (%s) started but never stopped", idx, b.kind)
		}
	}
	return nil
}

// UsageSnapshot returns the best-known token usage for the message. Exact usage
// reported through metadataEvent.tokenUsage wins; otherwise the values are
// estimated from the request and the generated text.
func (t *StreamTranslator) UsageSnapshot() (inputTokens, outputTokens, cacheRead, cacheWrite int) {
	if t.exactUsage != nil {
		return max(0, t.exactUsage.UncachedInputTokens),
			max(0, t.exactUsage.OutputTokens),
			max(0, t.exactUsage.CacheReadInputTokens),
			max(0, t.exactUsage.CacheWriteInputTokens)
	}
	inputTokens = t.estInputTokens
	if t.ctxInputTokens != nil && *t.ctxInputTokens > 0 {
		inputTokens = *t.ctxInputTokens
	}
	return max(0, inputTokens), max(0, t.outputTokens), 0, 0
}

func (t *StreamTranslator) onReasoning(ev ReasoningContentEvent) []SSEEvent {
	// When thinking is disabled the client must never receive thinking,
	// signature or redacted_thinking blocks. Reasoning text degrades to plain
	// text and redacted reasoning is dropped entirely.
	if !t.thinkingEnabled {
		if ev.RedactedContent != "" {
			return nil
		}
		if ev.Text == "" {
			return nil
		}
		t.sawContent = true
		t.outputTokens += max(1, len(ev.Text)/4)
		return t.emitTextDelta(ev.Text)
	}

	var events []SSEEvent
	if ev.RedactedContent != "" {
		t.sawContent = true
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
		t.sawContent = true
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
	if text != "" {
		t.sawContent = true
	}
	var events []SSEEvent
	// Close any native reasoning block before assistant text begins.
	if t.thinkingBlockIdx >= 0 && !t.inXMLThinking {
		events = append(events, t.closeThinkingBlock(thinkingSigDummy)...)
	}
	if !t.RepeatTruncated {
		t.outputTokens += max(1, len(text)/4)
	}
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
	id := ev.ToolUseID
	name := t.clientToolName(ev.Name)
	knownID := id != "" && t.activeTools[id] != nil

	// Orphan fragments carry neither a usable id nor a name: dropping them
	// avoids emitting a tool_use block with an empty name. An unknown id with
	// no name only counts as usable when it can be rekeyed onto the synthetic
	// entry opened for an earlier id-less fragment.
	if name == "" {
		if id != "" && !knownID {
			if !(t.lastTool != nil && t.lastTool.generatedID && t.toolBlockOpen(t.lastTool.index)) {
				return nil
			}
		} else if id == "" && (t.lastTool == nil || !t.toolBlockOpen(t.lastTool.index)) {
			return nil
		}
	}

	var events []SSEEvent
	// A content block start must follow the closure of the preceding text or
	// thinking block, so close those before touching the tool state.
	events = append(events, t.closeContentBeforeTool()...)

	var acc *toolAccum
	created := false
	switch {
	case id != "":
		if existing := t.activeTools[id]; existing != nil {
			acc = existing
			if name != "" && acc.name == "" {
				t.setToolName(acc, name)
			}
		} else if prev := t.lastTool; prev != nil && prev.generatedID &&
			t.toolBlockOpen(prev.index) && (name == "" || prev.name == name) {
			// The opening fragment had no id and we minted a synthetic one.
			// Adopt the real id instead of splitting the call into two blocks.
			t.rekeyTool(prev, id)
			acc = prev
		} else if name == "" {
			return events
		} else {
			acc = t.openTool(id, name, false)
			created = true
		}
	case t.lastTool != nil && t.toolBlockOpen(t.lastTool.index):
		acc = t.lastTool
		if name != "" && acc.name != "" && acc.name != name {
			// Name changed on an id-less fragment: close the call in flight
			// rather than appending foreign arguments to it.
			events = append(events, t.stopTool(acc)...)
			acc = t.openTool(newToolID(), name, true)
			created = true
		} else if name != "" && acc.name == "" {
			t.setToolName(acc, name)
		}
	default:
		acc = t.openTool(newToolID(), name, true)
		created = true
	}

	t.lastTool = acc
	if created {
		events = append(events, SSEEvent{
			Event: "content_block_start",
			Data: map[string]any{
				"type":          "content_block_start",
				"index":         acc.index,
				"content_block": acc.startBlock,
			},
		})
	}
	// A block start always precedes its input deltas for a newly seen tool, but
	// an input delta for an already closed (or missing) block would produce an
	// illegal SSE sequence, so drop it instead of emitting or panicking.
	if ev.Input != "" && t.toolBlockOpen(acc.index) {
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
		events = append(events, t.stopTool(acc)...)
	}
	return events
}

// clientToolName maps a (possibly shortened) upstream tool name back to the
// name the client sent.
func (t *StreamTranslator) clientToolName(upstream string) string {
	if upstream == "" {
		return ""
	}
	if orig, ok := t.toolReverse[upstream]; ok {
		return orig
	}
	return upstream
}

func newToolID() string {
	return "toolu_" + strings.ReplaceAll(uuid.NewString(), "-", "")
}

// openTool registers a new tool_use block. The caller is responsible for
// emitting its content_block_start event.
func (t *StreamTranslator) openTool(id, name string, generated bool) *toolAccum {
	idx := t.allocBlock("tool_use")
	cb := map[string]any{"type": "tool_use", "id": id, "name": name, "input": map[string]any{}}
	acc := &toolAccum{
		index:       idx,
		id:          id,
		name:        name,
		generatedID: generated,
		startBlock:  cb,
	}
	t.activeTools[id] = acc
	t.toolAccums[idx] = acc
	t.toolOrder = append(t.toolOrder, acc)
	t.hasToolUse = true
	t.sawContent = true
	return acc
}

// setToolName fills in a name that was unknown when the block was opened.
func (t *StreamTranslator) setToolName(acc *toolAccum, name string) {
	acc.name = name
	if acc.startBlock != nil && fmt.Sprint(acc.startBlock["name"]) == "" {
		acc.startBlock["name"] = name
	}
}

// rekeyTool replaces the synthetic id of a tool call with the real upstream id,
// keeping the block and its accumulated input in place.
func (t *StreamTranslator) rekeyTool(acc *toolAccum, id string) {
	if acc.id == id {
		return
	}
	delete(t.activeTools, acc.id)
	acc.id = id
	acc.generatedID = false
	t.activeTools[id] = acc
	if acc.startBlock != nil {
		acc.startBlock["id"] = id
	}
}

// stopTool closes the tool_use block and forgets the active entry.
func (t *StreamTranslator) stopTool(acc *toolAccum) []SSEEvent {
	var events []SSEEvent
	if b := t.blocks[acc.index]; b != nil && b.started && !b.stopped {
		b.stopped = true
		events = append(events, blockStopEvent(acc.index))
	}
	delete(t.activeTools, acc.id)
	for i, open := range t.toolOrder {
		if open == acc {
			t.toolOrder = append(t.toolOrder[:i], t.toolOrder[i+1:]...)
			break
		}
	}
	if t.lastTool == acc {
		t.lastTool = nil
		if n := len(t.toolOrder); n > 0 {
			t.lastTool = t.toolOrder[n-1]
		}
	}
	return events
}

// closeContentBeforeTool closes any open text or thinking block so that a
// tool_use block start follows a balanced event sequence.
func (t *StreamTranslator) closeContentBeforeTool() []SSEEvent {
	var events []SSEEvent
	events = append(events, t.closeOpenTextBlock()...)
	if t.thinkingBlockIdx >= 0 {
		events = append(events, t.closeThinkingBlock(thinkingSigDummy)...)
	}
	return events
}

func (t *StreamTranslator) allocBlock(kind string) int {
	idx := t.nextIndex
	t.nextIndex++
	t.blocks[idx] = &blockState{kind: kind, started: true}
	return idx
}

// toolBlockOpen reports whether index refers to a tool_use block that has been
// started and not yet stopped. Input JSON deltas are only emitted for such
// blocks.
func (t *StreamTranslator) toolBlockOpen(index int) bool {
	b := t.blocks[index]
	return b != nil && b.started && !b.stopped && b.kind == "tool_use"
}

func (t *StreamTranslator) emitTextDelta(text string) []SSEEvent {
	text = t.guardRepeatedText(text)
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

// guardRepeatedText filters text deltas to break a degenerate upstream loop that
// repeats the same short token on every line (for example "call\ncall\n..."). It
// keeps the line that reaches repeatTokenThreshold, sets RepeatTruncated, and
// drops everything after it. A line qualifies only when its complete content is
// at most repeatTokenMaxLen bytes and does not end with a space.
func (t *StreamTranslator) guardRepeatedText(text string) string {
	if text == "" || t.RepeatTruncated {
		return ""
	}
	var out strings.Builder
	for {
		nl := strings.IndexByte(text, '\n')
		if nl < 0 {
			t.trackRepeatPartial(text)
			out.WriteString(text)
			return out.String()
		}
		line := text[:nl]
		text = text[nl+1:]
		token, short := t.repeatLineToken(line)
		if short {
			if token == t.repeatLast {
				t.repeatCount++
			} else {
				t.repeatLast = token
				t.repeatCount = 1
			}
		} else {
			t.repeatLast = ""
			t.repeatCount = 0
		}
		out.WriteString(line)
		out.WriteByte('\n')
		if short && t.repeatCount >= repeatTokenThreshold {
			t.RepeatTruncated = true
			t.repeatPartial = ""
			t.repeatOverflow = false
			return out.String()
		}
	}
}

// trackRepeatPartial records the newline-free tail of the current line, keeping
// only enough bytes to tell whether the completed line is a short token.
func (t *StreamTranslator) trackRepeatPartial(fragment string) {
	if t.repeatOverflow || fragment == "" {
		return
	}
	if len(t.repeatPartial)+len(fragment) > repeatTokenMaxLen {
		t.repeatOverflow = true
		t.repeatPartial = ""
		return
	}
	t.repeatPartial += fragment
}

// repeatLineToken resolves the complete text of a line and reports whether it
// qualifies as a repeated short token.
func (t *StreamTranslator) repeatLineToken(line string) (string, bool) {
	overflow := t.repeatOverflow
	token := t.repeatPartial + line
	t.repeatPartial = ""
	t.repeatOverflow = false
	if overflow || token == "" || len(token) > repeatTokenMaxLen || strings.HasSuffix(token, " ") {
		return "", false
	}
	return token, true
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
	case "max_tokens", "length", "model_context_window_exceeded", "context_window_exceeded":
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

// isContextWindowStopReason reports whether the upstream stop reason means the
// model context window was exhausted.
func isContextWindowStopReason(raw string) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "model_context_window_exceeded", "context_window_exceeded":
		return true
	}
	return false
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
				// A delta that arrives before its content_block_start has no block
				// to attach to; drop it rather than panicking.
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
