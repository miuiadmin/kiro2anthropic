package kiro

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func textFrame(content string) Frame {
	payload, _ := json.Marshal(AssistantResponseEvent{Content: content})
	return Frame{MessageType: "event", EventType: "assistantResponseEvent", Payload: payload}
}

func reasoningFrame(text string) Frame {
	payload, _ := json.Marshal(ReasoningContentEvent{Text: text})
	return Frame{MessageType: "event", EventType: "reasoningContentEvent", Payload: payload}
}

func reasoningSignatureFrame(signature string) Frame {
	payload, _ := json.Marshal(ReasoningContentEvent{Signature: signature})
	return Frame{MessageType: "event", EventType: "reasoningContentEvent", Payload: payload}
}

func toolUseFrame(id, name, input string, stop bool) Frame {
	payload, _ := json.Marshal(ToolUseEvent{ToolUseID: id, Name: name, Input: input, Stop: stop})
	return Frame{MessageType: "event", EventType: "toolUseEvent", Payload: payload}
}

func metadataFrame(usage TokenUsage, stopReason string) Frame {
	payload, _ := json.Marshal(MetadataEvent{TokenUsage: &usage, StopReason: stopReason})
	return Frame{MessageType: "event", EventType: "metadataEvent", Payload: payload}
}

func contextUsageFrame(percent float64) Frame {
	payload, _ := json.Marshal(ContextUsageEvent{ContextUsagePercentage: percent})
	return Frame{MessageType: "event", EventType: "contextUsageEvent", Payload: payload}
}

func repeatedTextFrames(n int, content func(int) string) []Frame {
	frames := make([]Frame, n)
	for i := range frames {
		frames[i] = textFrame(content(i))
	}
	return frames
}

func countDeltaEvents(events []SSEEvent, deltaType string) int {
	count := 0
	for _, ev := range events {
		if ev.Event != "content_block_delta" {
			continue
		}
		delta, _ := ev.Data["delta"].(map[string]any)
		if delta != nil && delta["type"] == deltaType {
			count++
		}
	}
	return count
}

func countToolUseStarts(events []SSEEvent) int {
	count := 0
	for _, ev := range events {
		if ev.Event != "content_block_start" {
			continue
		}
		block, _ := ev.Data["content_block"].(map[string]any)
		if block != nil && block["type"] == "tool_use" {
			count++
		}
	}
	return count
}

func findStopReason(events []SSEEvent) string {
	for _, ev := range events {
		if ev.Event != "message_delta" {
			continue
		}
		if delta, ok := ev.Data["delta"].(map[string]any); ok {
			reason, _ := delta["stop_reason"].(string)
			return reason
		}
	}
	return ""
}

func TestStreamTranslatorRepeatFlood(t *testing.T) {
	cases := []struct {
		name          string
		frames        []Frame
		wantTruncated bool
		wantDeltas    int
	}{
		{
			name:          "forty identical short lines are truncated",
			frames:        repeatedTextFrames(40, func(int) string { return "call\n" }),
			wantTruncated: true,
			wantDeltas:    32,
		},
		{
			name:          "threshold boundary truncates on the 32nd line",
			frames:        repeatedTextFrames(32, func(int) string { return "call\n" }),
			wantTruncated: true,
			wantDeltas:    32,
		},
		{
			name:          "forty distinct short lines pass through",
			frames:        repeatedTextFrames(40, func(i int) string { return fmt.Sprintf("l%d\n", i) }),
			wantTruncated: false,
			wantDeltas:    40,
		},
		{
			name:          "long repeated lines are not treated as tokens",
			frames:        repeatedTextFrames(40, func(int) string { return strings.Repeat("x", 20) + "\n" }),
			wantTruncated: false,
			wantDeltas:    40,
		},
		{
			name:          "one frame with forty repeated lines is bounded too",
			frames:        []Frame{textFrame(strings.Repeat("call\n", 40))},
			wantTruncated: true,
			wantDeltas:    1,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tr := NewStreamTranslator("claude-sonnet-4.6", 10, false, nil)
			events := append([]SSEEvent{}, tr.StartEvents()...)
			for i, frame := range tc.frames {
				evs, err := tr.ProcessFrame(frame)
				if err != nil {
					t.Fatalf("ProcessFrame(%d): %v", i, err)
				}
				events = append(events, evs...)
			}
			finish := tr.FinishEvents()
			events = append(events, finish...)

			if tr.RepeatTruncated != tc.wantTruncated {
				t.Fatalf("RepeatTruncated = %v, want %v", tr.RepeatTruncated, tc.wantTruncated)
			}
			if got := countDeltaEvents(events, "text_delta"); got != tc.wantDeltas {
				t.Fatalf("text_delta count = %d, want %d", got, tc.wantDeltas)
			}
			if tc.wantTruncated {
				if reason := findStopReason(finish); reason != "end_turn" {
					t.Fatalf("stop_reason = %q, want end_turn after truncation", reason)
				}
			}
			if err := tr.Validate(); err != nil {
				t.Fatalf("Validate after FinishEvents: %v", err)
			}
		})
	}
}

func TestStreamTranslatorValidateAfterFinish(t *testing.T) {
	cases := []struct {
		name   string
		frames []Frame
	}{
		{name: "empty message"},
		{
			name:   "text only",
			frames: []Frame{textFrame("hello"), textFrame(" world")},
		},
		{
			name:   "thinking then text",
			frames: []Frame{reasoningFrame("let me think"), reasoningSignatureFrame("sig_test"), textFrame("done")},
		},
		{
			name:   "tool use without an explicit stop",
			frames: []Frame{toolUseFrame("toolu_1", "lookup", `{"a":1}`, false)},
		},
		{
			name:   "interleaved text and completed tool",
			frames: []Frame{textFrame("calling a tool"), toolUseFrame("toolu_2", "lookup", `{}`, true)},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tr := NewStreamTranslator("claude-sonnet-4.6", 12, true, nil)
			tr.StartEvents()
			for i, frame := range tc.frames {
				if _, err := tr.ProcessFrame(frame); err != nil {
					t.Fatalf("ProcessFrame(%d): %v", i, err)
				}
			}
			finish := tr.FinishEvents()
			if len(finish) < 2 {
				t.Fatalf("FinishEvents returned %d events, want message_delta and message_stop", len(finish))
			}
			if err := tr.Validate(); err != nil {
				t.Fatalf("Validate after a normal finish: %v", err)
			}
		})
	}
}

func TestStreamTranslatorUsageSnapshot(t *testing.T) {
	cases := []struct {
		name      string
		model     string
		estimate  int
		frames    []Frame
		wantInput int
		wantOut   int
		wantRead  int
		wantWrite int
	}{
		{
			name:      "exact usage wins over the estimate",
			model:     "claude-sonnet-4.6",
			estimate:  999,
			frames:    []Frame{textFrame("hello"), metadataFrame(TokenUsage{UncachedInputTokens: 120, OutputTokens: 35, CacheReadInputTokens: 50, CacheWriteInputTokens: 7}, "")},
			wantInput: 120,
			wantOut:   35,
			wantRead:  50,
			wantWrite: 7,
		},
		{
			name:      "zero exact usage still overrides the estimate",
			model:     "claude-sonnet-4.6",
			estimate:  999,
			frames:    []Frame{textFrame("hello"), metadataFrame(TokenUsage{}, "")},
			wantInput: 0,
			wantOut:   0,
			wantRead:  0,
			wantWrite: 0,
		},
		{
			name:      "estimate is used without metadata",
			model:     "claude-sonnet-4.6",
			estimate:  42,
			frames:    []Frame{textFrame("12345678")},
			wantInput: 42,
			wantOut:   2,
			wantRead:  0,
			wantWrite: 0,
		},
		{
			// Uses a 200k-window generation so the expected token count stays
			// stable as the newer Claude context tiers change.
			name:      "context usage refines the estimate",
			model:     "claude-3-5-sonnet-20241022",
			estimate:  42,
			frames:    []Frame{contextUsageFrame(10)},
			wantInput: 20000,
			wantOut:   0,
			wantRead:  0,
			wantWrite: 0,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tr := NewStreamTranslator(tc.model, tc.estimate, false, nil)
			for i, frame := range tc.frames {
				if _, err := tr.ProcessFrame(frame); err != nil {
					t.Fatalf("ProcessFrame(%d): %v", i, err)
				}
			}
			in, out, read, write := tr.UsageSnapshot()
			if in != tc.wantInput || out != tc.wantOut || read != tc.wantRead || write != tc.wantWrite {
				t.Fatalf("UsageSnapshot = (%d,%d,%d,%d), want (%d,%d,%d,%d)",
					in, out, read, write, tc.wantInput, tc.wantOut, tc.wantRead, tc.wantWrite)
			}
		})
	}
}

func TestStreamTranslatorOutOfOrderToolDeltas(t *testing.T) {
	type step struct {
		frame  *Frame
		finish bool
	}
	start := toolUseFrame("toolu_1", "lookup", `{"a":`, false)
	afterFinish := toolUseFrame("toolu_1", "lookup", `1}`, false)
	lateStop := toolUseFrame("toolu_1", "lookup", "", true)
	anonymous := toolUseFrame("", "", `{"x":1}`, false)
	signatureOnly := reasoningSignatureFrame("sig_before_block")

	cases := []struct {
		name           string
		steps          []step
		wantToolStarts int
	}{
		{
			name: "input delta after the block was closed by FinishEvents",
			steps: []step{
				{frame: &start},
				{finish: true},
				{frame: &afterFinish},
				{finish: true},
			},
			wantToolStarts: 1,
		},
		{
			name: "stop for a tool already closed by FinishEvents",
			steps: []step{
				{frame: &start},
				{finish: true},
				{frame: &lateStop},
			},
			wantToolStarts: 1,
		},
		{
			name: "orphan tool input without a name or id is dropped",
			steps: []step{
				{frame: &anonymous},
			},
			wantToolStarts: 0,
		},
		{
			name: "signature before any thinking block",
			steps: []step{
				{frame: &signatureOnly},
			},
			wantToolStarts: 0,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tr := NewStreamTranslator("claude-sonnet-4.6", 10, true, nil)
			events := append([]SSEEvent{}, tr.StartEvents()...)
			for i, s := range tc.steps {
				if s.finish {
					events = append(events, tr.FinishEvents()...)
					continue
				}
				evs, err := tr.ProcessFrame(*s.frame)
				if err != nil {
					t.Fatalf("ProcessFrame(%d): %v", i, err)
				}
				events = append(events, evs...)
			}
			events = append(events, tr.FinishEvents()...)
			if got := countToolUseStarts(events); got != tc.wantToolStarts {
				t.Fatalf("tool_use block starts = %d, want %d", got, tc.wantToolStarts)
			}
			for _, block := range toolUseStartBlocks(events) {
				if id, _ := block["id"].(string); id == "" {
					t.Fatalf("tool_use block started with an empty id: %+v", block)
				}
				if name, _ := block["name"].(string); name == "" {
					t.Fatalf("tool_use block started with an empty name: %+v", block)
				}
			}
			if err := tr.Validate(); err != nil {
				t.Fatalf("Validate after out-of-order deltas: %v", err)
			}
		})
	}
}

func reasoningRedactedFrame(data string) Frame {
	payload, _ := json.Marshal(ReasoningContentEvent{RedactedContent: data})
	return Frame{MessageType: "event", EventType: "reasoningContentEvent", Payload: payload}
}

func toolUseStartBlocks(events []SSEEvent) []map[string]any {
	var blocks []map[string]any
	for _, ev := range events {
		if ev.Event != "content_block_start" {
			continue
		}
		block, _ := ev.Data["content_block"].(map[string]any)
		if block != nil && block["type"] == "tool_use" {
			blocks = append(blocks, block)
		}
	}
	return blocks
}

func collectFrames(t *testing.T, tr *StreamTranslator, frames []Frame) []SSEEvent {
	t.Helper()
	events := append([]SSEEvent{}, tr.StartEvents()...)
	for i, frame := range frames {
		evs, err := tr.ProcessFrame(frame)
		if err != nil {
			t.Fatalf("ProcessFrame(%d): %v", i, err)
		}
		events = append(events, evs...)
	}
	return events
}

func assembledContent(t *testing.T, events []SSEEvent) []map[string]any {
	t.Helper()
	msg := AssembleMessage(events)
	content, ok := msg["content"].([]map[string]any)
	if !ok {
		t.Fatalf("assembled content has unexpected type: %T", msg["content"])
	}
	return content
}

func TestStreamTranslatorRekeysGeneratedToolID(t *testing.T) {
	frames := []Frame{
		toolUseFrame("", "lookup", `{"query":`, false),
		toolUseFrame("toolu_real", "lookup", `"kiro"}`, true),
	}
	tr := NewStreamTranslator("claude-sonnet-4.6", 10, false, nil)
	events := collectFrames(t, tr, frames)
	events = append(events, tr.FinishEvents()...)

	starts := toolUseStartBlocks(events)
	if len(starts) != 1 {
		t.Fatalf("tool_use block starts = %d, want exactly 1: %+v", len(starts), starts)
	}
	if starts[0]["id"] != "toolu_real" {
		t.Fatalf("tool_use id = %v, want the rekeyed real id", starts[0]["id"])
	}
	content := assembledContent(t, events)
	if len(content) != 1 || content[0]["type"] != "tool_use" {
		t.Fatalf("assembled content = %+v, want one tool_use block", content)
	}
	input := content[0]["input"].(map[string]any)
	if input["query"] != "kiro" {
		t.Fatalf("assembled input = %+v, want the joined fragments", input)
	}
	if reason := tr.IncompleteReason(); reason != "" {
		t.Fatalf("IncompleteReason = %q, want empty for a complete tool use", reason)
	}
}

func TestStreamTranslatorIDFirstThenIDLessContinuation(t *testing.T) {
	frames := []Frame{
		toolUseFrame("toolu_1", "lookup", `{"query":"a`, false),
		toolUseFrame("", "", `b`, false),
		toolUseFrame("", "", `c"}`, true),
	}
	tr := NewStreamTranslator("claude-sonnet-4.6", 10, false, nil)
	events := collectFrames(t, tr, frames)
	events = append(events, tr.FinishEvents()...)

	if got := countToolUseStarts(events); got != 1 {
		t.Fatalf("tool_use block starts = %d, want exactly 1", got)
	}
	content := assembledContent(t, events)
	input, _ := content[0]["input"].(map[string]any)
	if input["query"] != "abc" {
		t.Fatalf("assembled input = %+v, want the three fragments joined to \"abc\"", input)
	}
	if reason := tr.IncompleteReason(); reason != "" {
		t.Fatalf("IncompleteReason = %q, want empty", reason)
	}
}

func TestStreamTranslatorIDOnlyFragmentUsesRecordedName(t *testing.T) {
	frames := []Frame{
		toolUseFrame("toolu_9", "lookup", `{"a":`, false),
		toolUseFrame("toolu_9", "", `1}`, true),
	}
	tr := NewStreamTranslator("claude-sonnet-4.6", 10, false, nil)
	events := collectFrames(t, tr, frames)
	events = append(events, tr.FinishEvents()...)

	starts := toolUseStartBlocks(events)
	if len(starts) != 1 || starts[0]["name"] != "lookup" {
		t.Fatalf("tool_use starts = %+v, want one block named lookup", starts)
	}
	if reason := tr.IncompleteReason(); reason != "" {
		t.Fatalf("IncompleteReason = %q, want empty", reason)
	}
}

func TestStreamTranslatorThinkingDisabledDowngradesReasoning(t *testing.T) {
	frames := []Frame{
		reasoningFrame("let me think"),
		reasoningRedactedFrame("opaque-redacted-blob"),
		reasoningSignatureFrame("sig_should_be_ignored"),
		textFrame("done"),
	}
	tr := NewStreamTranslator("claude-sonnet-4.6", 10, false, nil)
	events := collectFrames(t, tr, frames)
	events = append(events, tr.FinishEvents()...)

	for _, ev := range events {
		if ev.Event != "content_block_start" {
			continue
		}
		block, _ := ev.Data["content_block"].(map[string]any)
		switch block["type"] {
		case "thinking", "redacted_thinking":
			t.Fatalf("thinking disabled but block type %v was emitted: %+v", block["type"], block)
		}
	}
	if got := countDeltaEvents(events, "thinking_delta"); got != 0 {
		t.Fatalf("thinking_delta count = %d, want 0 when thinking is disabled", got)
	}
	if got := countDeltaEvents(events, "signature_delta"); got != 0 {
		t.Fatalf("signature_delta count = %d, want 0 when thinking is disabled", got)
	}
	content := assembledContent(t, events)
	if len(content) != 1 || content[0]["type"] != "text" {
		t.Fatalf("assembled content = %+v, want one text block", content)
	}
	if content[0]["text"] != "let me thinkdone" {
		t.Fatalf("text = %q, want reasoning downgraded into the text block", content[0]["text"])
	}
}

func TestStreamTranslatorRedactedThinkingDroppedWhenDisabled(t *testing.T) {
	tr := NewStreamTranslator("claude-sonnet-4.6", 10, false, nil)
	events := collectFrames(t, tr, []Frame{reasoningRedactedFrame("blob")})
	events = append(events, tr.FinishEvents()...)
	if got := countToolUseStarts(events); got != 0 {
		t.Fatalf("unexpected tool_use blocks: %d", got)
	}
	if content := assembledContent(t, events); len(content) != 0 {
		t.Fatalf("assembled content = %+v, want no content blocks", content)
	}
	if reason := tr.IncompleteReason(); reason != "empty upstream stream" {
		t.Fatalf("IncompleteReason = %q, want empty upstream stream", reason)
	}
}

func TestStreamTranslatorContextWindowStopReason(t *testing.T) {
	cases := []struct {
		raw           string
		wantTruncated bool
	}{
		{raw: "model_context_window_exceeded", wantTruncated: true},
		{raw: "context_window_exceeded", wantTruncated: true},
		{raw: "end_turn", wantTruncated: false},
	}
	for _, tc := range cases {
		t.Run(tc.raw, func(t *testing.T) {
			tr := NewStreamTranslator("claude-sonnet-4.6", 10, false, nil)
			_ = collectFrames(t, tr, []Frame{
				textFrame("partial"),
				metadataFrame(TokenUsage{}, tc.raw),
			})
			finish := tr.FinishEvents()
			if tr.Truncated != tc.wantTruncated {
				t.Fatalf("Truncated = %v, want %v", tr.Truncated, tc.wantTruncated)
			}
			wantStop := "end_turn"
			if tc.wantTruncated {
				wantStop = "max_tokens"
			}
			if got := findStopReason(finish); got != wantStop {
				t.Fatalf("stop_reason = %q, want %q", got, wantStop)
			}
			if reason := tr.IncompleteReason(); reason != "" {
				t.Fatalf("IncompleteReason = %q, want empty", reason)
			}
		})
	}
}

func TestStreamTranslatorFinishEventsIdempotent(t *testing.T) {
	tr := NewStreamTranslator("claude-sonnet-4.6", 10, false, nil)
	if tr.Finished() {
		t.Fatal("Finished() = true before FinishEvents")
	}
	first := tr.FinishEvents()
	if len(first) == 0 {
		t.Fatal("first FinishEvents returned no events")
	}
	if !tr.Finished() {
		t.Fatal("Finished() = false after FinishEvents")
	}
	if second := tr.FinishEvents(); second != nil {
		t.Fatalf("second FinishEvents = %d events, want nil", len(second))
	}
}

func TestStreamTranslatorIncompleteReasons(t *testing.T) {
	cases := []struct {
		name   string
		frames []Frame
		want   string
	}{
		{
			name: "empty stream",
			want: "empty upstream stream",
		},
		{
			name:   "tool without stop",
			frames: []Frame{toolUseFrame("toolu_open", "lookup", `{"a":1}`, false)},
			want:   "incomplete tool input for toolu_open",
		},
		{
			name:   "id-less tool without stop falls back to its name",
			frames: []Frame{toolUseFrame("", "lookup", `{"a":1}`, false)},
			want:   "incomplete tool input for lookup",
		},
		{
			name:   "tool with invalid partial json",
			frames: []Frame{toolUseFrame("toolu_bad", "lookup", `{"a":`, true)},
			want:   "incomplete tool input for toolu_bad",
		},
		{
			name:   "complete text",
			frames: []Frame{textFrame("all good")},
			want:   "",
		},
		{
			name:   "complete tool",
			frames: []Frame{toolUseFrame("toolu_ok", "lookup", `{"a":1}`, true)},
			want:   "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tr := NewStreamTranslator("claude-sonnet-4.6", 10, false, nil)
			_ = collectFrames(t, tr, tc.frames)
			// The reason must be available at EOF, before FinishEvents closes
			// any still-open block.
			if got := tr.IncompleteReason(); got != tc.want {
				t.Fatalf("IncompleteReason before finish = %q, want %q", got, tc.want)
			}
			tr.FinishEvents()
			if got := tr.IncompleteReason(); got != tc.want {
				t.Fatalf("IncompleteReason after finish = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestStreamTranslatorIDLessNameChangeOpensNewTool(t *testing.T) {
	frames := []Frame{
		toolUseFrame("toolu_first", "first_tool", `{"a":1}`, false),
		toolUseFrame("", "second_tool", `{"b":2}`, false),
	}
	tr := NewStreamTranslator("claude-sonnet-4.6", 10, false, nil)
	events := collectFrames(t, tr, frames)
	events = append(events, tr.FinishEvents()...)

	starts := toolUseStartBlocks(events)
	if len(starts) != 2 {
		t.Fatalf("tool_use block starts = %d, want 2: %+v", len(starts), starts)
	}
	if starts[0]["name"] != "first_tool" || starts[1]["name"] != "second_tool" {
		t.Fatalf("tool names = [%v %v], want [first_tool second_tool]", starts[0]["name"], starts[1]["name"])
	}
	if err := tr.Validate(); err != nil {
		t.Fatalf("Validate after a name change: %v", err)
	}
}
