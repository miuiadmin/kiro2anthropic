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
			name:      "context usage refines the estimate",
			model:     "claude-haiku-4.6",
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
			name: "tool input without a name or id",
			steps: []step{
				{frame: &anonymous},
			},
			wantToolStarts: 1,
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
			if err := tr.Validate(); err != nil {
				t.Fatalf("Validate after out-of-order deltas: %v", err)
			}
		})
	}
}
