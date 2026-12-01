package kiro_test

// Regression coverage for the tool-use rekeying, thinking downgrade, stop-reason
// truncation, incomplete-stream and SSE event-ordering contracts of the Kiro
// EventStream translator. The tests exercise only the exported API so they pin
// the observable Anthropic Messages contract rather than translator internals.

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"kiro-anthropic-proxy/internal/kiro"
)

func rekeyToolFrame(id, name, input string, stop bool) kiro.Frame {
	payload, _ := json.Marshal(kiro.ToolUseEvent{ToolUseID: id, Name: name, Input: input, Stop: stop})
	return kiro.Frame{MessageType: "event", EventType: "toolUseEvent", Payload: payload}
}

func rekeyReasoningFrame(text, redacted string) kiro.Frame {
	payload, _ := json.Marshal(kiro.ReasoningContentEvent{Text: text, RedactedContent: redacted})
	return kiro.Frame{MessageType: "event", EventType: "reasoningContentEvent", Payload: payload}
}

func rekeyTextFrame(content string) kiro.Frame {
	payload, _ := json.Marshal(kiro.AssistantResponseEvent{Content: content})
	return kiro.Frame{MessageType: "event", EventType: "assistantResponseEvent", Payload: payload}
}

func rekeyMetadataFrame(stopReason string) kiro.Frame {
	payload, _ := json.Marshal(kiro.MetadataEvent{StopReason: stopReason})
	return kiro.Frame{MessageType: "event", EventType: "metadataEvent", Payload: payload}
}

// rekeyProcess feeds frames through the translator together with the initial
// message_start event and returns every event produced so far.
func rekeyProcess(t *testing.T, tr *kiro.StreamTranslator, frames []kiro.Frame) []kiro.SSEEvent {
	t.Helper()
	events := tr.StartEvents()
	for i, frame := range frames {
		evs, err := tr.ProcessFrame(frame)
		if err != nil {
			t.Fatalf("ProcessFrame(%d) = error %v, want no error", i, err)
		}
		events = append(events, evs...)
	}
	return events
}

// rekeyStartBlocks returns the content_block_start payloads, filtered by block
// type when blockType is non-empty.
func rekeyStartBlocks(events []kiro.SSEEvent, blockType string) []map[string]any {
	var blocks []map[string]any
	for _, ev := range events {
		if ev.Event != "content_block_start" {
			continue
		}
		block, _ := ev.Data["content_block"].(map[string]any)
		if block == nil {
			continue
		}
		if blockType == "" || block["type"] == blockType {
			blocks = append(blocks, block)
		}
	}
	return blocks
}

func rekeyCountDeltas(events []kiro.SSEEvent, deltaType string) int {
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

func rekeyTextDeltas(events []kiro.SSEEvent) []string {
	var texts []string
	for _, ev := range events {
		if ev.Event != "content_block_delta" {
			continue
		}
		delta, _ := ev.Data["delta"].(map[string]any)
		if delta != nil && delta["type"] == "text_delta" {
			text, _ := delta["text"].(string)
			texts = append(texts, text)
		}
	}
	return texts
}

func rekeyCountEvent(events []kiro.SSEEvent, name string) int {
	count := 0
	for _, ev := range events {
		if ev.Event == name {
			count++
		}
	}
	return count
}

// rekeyStopReason returns the stop_reason carried by message_delta and the
// number of message_delta events observed.
func rekeyStopReason(t *testing.T, events []kiro.SSEEvent) (string, int) {
	t.Helper()
	reason := ""
	count := 0
	for _, ev := range events {
		if ev.Event != "message_delta" {
			continue
		}
		count++
		delta, ok := ev.Data["delta"].(map[string]any)
		if !ok {
			t.Fatalf("message_delta without a delta object: %+v", ev.Data)
		}
		got, ok := delta["stop_reason"].(string)
		if !ok {
			t.Fatalf("message_delta stop_reason is not a string: %+v", delta["stop_reason"])
		}
		reason = got
	}
	return reason, count
}

func rekeyAssembledContent(t *testing.T, events []kiro.SSEEvent) []map[string]any {
	t.Helper()
	content, ok := kiro.AssembleMessage(events)["content"].([]map[string]any)
	if !ok {
		t.Fatalf("assembled content has unexpected type %T", kiro.AssembleMessage(events)["content"])
	}
	return content
}

func rekeyEventNames(events []kiro.SSEEvent) string {
	names := make([]string, 0, len(events))
	for _, ev := range events {
		names = append(names, ev.Event)
	}
	return strings.Join(names, ",")
}

// F1: an id-less opening tool fragment followed by the real upstream id must be
// rekeyed in place, producing a single tool_use block whose assembled input is
// the concatenation of both fragments.
func TestStreamRekeyImplicitIDFragmentReassemblesToolUse(t *testing.T) {
	frames := []kiro.Frame{
		rekeyToolFrame("", "get_weather", `{"city":`, false),
		rekeyToolFrame("toolu_real", "", `"SZ"}`, true),
	}
	tr := kiro.NewStreamTranslator("claude-sonnet-4.6", 12, false, nil)
	events := rekeyProcess(t, tr, frames)

	starts := rekeyStartBlocks(events, "tool_use")
	if len(starts) != 1 {
		t.Fatalf("tool_use content_block_start count = %d, want exactly 1 (events: %s)", len(starts), rekeyEventNames(events))
	}
	if got := starts[0]["id"]; got != "toolu_real" {
		t.Fatalf("tool_use id = %v, want the real upstream id toolu_real", got)
	}
	if got := starts[0]["name"]; got != "get_weather" {
		t.Fatalf("tool_use name = %v, want get_weather", got)
	}

	events = append(events, tr.FinishEvents()...)
	content := rekeyAssembledContent(t, events)
	if len(content) != 1 {
		t.Fatalf("assembled content length = %d, want 1: %+v", len(content), content)
	}
	if content[0]["type"] != "tool_use" {
		t.Fatalf("assembled block type = %v, want tool_use", content[0]["type"])
	}
	if got := content[0]["id"]; got != "toolu_real" {
		t.Fatalf("assembled tool_use id = %v, want toolu_real", got)
	}
	wantInput := map[string]any{"city": "SZ"}
	gotInput, ok := content[0]["input"].(map[string]any)
	if !ok || !reflect.DeepEqual(gotInput, wantInput) {
		t.Fatalf("assembled input = %#v, want %#v", content[0]["input"], wantInput)
	}
	if reason := tr.IncompleteReason(); reason != "" {
		t.Fatalf("IncompleteReason = %q, want empty for a complete tool_use", reason)
	}
	if err := tr.Validate(); err != nil {
		t.Fatalf("Validate after a rekeyed tool_use = %v, want nil", err)
	}
}

// F1: fragments with neither an id nor a name (or with only an unknown id and
// no name) have nothing to attach to and must not open an empty-named block.
func TestStreamRekeyDropsOrphanInputFragments(t *testing.T) {
	cases := []struct {
		name  string
		frame kiro.Frame
	}{
		{name: "no id and no name", frame: rekeyToolFrame("", "", `{"city":"SZ"}`, false)},
		{name: "unknown id and no name", frame: rekeyToolFrame("toolu_orphan", "", `{"city":"SZ"}`, false)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tr := kiro.NewStreamTranslator("claude-sonnet-4.6", 12, false, nil)
			events := rekeyProcess(t, tr, []kiro.Frame{tc.frame})
			events = append(events, tr.FinishEvents()...)

			if starts := rekeyStartBlocks(events, ""); len(starts) != 0 {
				t.Fatalf("content_block_start count = %d, want 0 for an orphan fragment: %+v", len(starts), starts)
			}
			if content := rekeyAssembledContent(t, events); len(content) != 0 {
				t.Fatalf("assembled content = %+v, want no content blocks", content)
			}
			if reason := tr.IncompleteReason(); reason != "empty upstream stream" {
				t.Fatalf("IncompleteReason = %q, want empty upstream stream", reason)
			}
		})
	}
}

// F1: an id-only continuation reuses the name recorded for that id, so no block
// is ever started with an empty name.
func TestStreamRekeyIDOnlyContinuationReusesRecordedName(t *testing.T) {
	frames := []kiro.Frame{
		rekeyToolFrame("toolu_known", "get_weather", `{"city":`, false),
		rekeyToolFrame("toolu_known", "", `"SZ"}`, true),
	}
	tr := kiro.NewStreamTranslator("claude-sonnet-4.6", 12, false, nil)
	events := rekeyProcess(t, tr, frames)

	starts := rekeyStartBlocks(events, "tool_use")
	if len(starts) != 1 {
		t.Fatalf("tool_use content_block_start count = %d, want exactly 1 (events: %s)", len(starts), rekeyEventNames(events))
	}
	for _, block := range starts {
		if name, _ := block["name"].(string); name == "" {
			t.Fatalf("tool_use block started with an empty name: %+v", block)
		}
	}
	if got := starts[0]["name"]; got != "get_weather" {
		t.Fatalf("tool_use name = %v, want the recorded name get_weather", got)
	}

	events = append(events, tr.FinishEvents()...)
	content := rekeyAssembledContent(t, events)
	if len(content) != 1 || content[0]["name"] != "get_weather" {
		t.Fatalf("assembled content = %+v, want one block named get_weather", content)
	}
	if got := content[0]["id"]; got != "toolu_known" {
		t.Fatalf("assembled tool_use id = %v, want toolu_known", got)
	}
	if reason := tr.IncompleteReason(); reason != "" {
		t.Fatalf("IncompleteReason = %q, want empty for a complete tool_use", reason)
	}
}

// F8: with thinking disabled, reasoning content degrades to plain text and
// redacted reasoning is dropped; no thinking or redacted_thinking block (and no
// signature/thinking delta) may reach the client.
func TestStreamRekeyThinkingDisabledEmitsPlainText(t *testing.T) {
	frames := []kiro.Frame{
		rekeyReasoningFrame("let me think", ""),
		rekeyReasoningFrame("", "opaque-redacted-blob"),
	}
	tr := kiro.NewStreamTranslator("claude-sonnet-4.6", 12, false, nil)
	events := rekeyProcess(t, tr, frames)
	events = append(events, tr.FinishEvents()...)

	for _, blockType := range []string{"thinking", "redacted_thinking"} {
		if blocks := rekeyStartBlocks(events, blockType); len(blocks) != 0 {
			t.Fatalf("%s block emitted with thinking disabled: %+v", blockType, blocks)
		}
	}
	if got := rekeyCountDeltas(events, "thinking_delta"); got != 0 {
		t.Fatalf("thinking_delta count = %d, want 0 when thinking is disabled", got)
	}
	if got := rekeyCountDeltas(events, "signature_delta"); got != 0 {
		t.Fatalf("signature_delta count = %d, want 0 when thinking is disabled", got)
	}
	wantTexts := []string{"let me think"}
	if got := rekeyTextDeltas(events); !reflect.DeepEqual(got, wantTexts) {
		t.Fatalf("text_delta payloads = %#v, want %#v", got, wantTexts)
	}
	content := rekeyAssembledContent(t, events)
	if len(content) != 1 || content[0]["type"] != "text" {
		t.Fatalf("assembled content = %+v, want one text block", content)
	}
	if got := content[0]["text"]; got != "let me think" {
		t.Fatalf("assembled text = %q, want the downgraded reasoning text", got)
	}
}

// F13: an upstream context-window stop reason must be surfaced as max_tokens
// and flag the response as truncated.
func TestStreamRekeyContextWindowStopReasonMapsToMaxTokens(t *testing.T) {
	tr := kiro.NewStreamTranslator("claude-sonnet-4.6", 12, false, nil)
	events := rekeyProcess(t, tr, []kiro.Frame{
		rekeyTextFrame("partial answer"),
		rekeyMetadataFrame("model_context_window_exceeded"),
	})
	events = append(events, tr.FinishEvents()...)

	if !tr.Truncated {
		t.Fatal("Truncated = false, want true after a context-window stop reason")
	}
	reason, deltas := rekeyStopReason(t, events)
	if deltas != 1 {
		t.Fatalf("message_delta count = %d, want exactly 1", deltas)
	}
	if reason != "max_tokens" {
		t.Fatalf("stop_reason = %q, want max_tokens", reason)
	}
	if got := tr.IncompleteReason(); got != "" {
		t.Fatalf("IncompleteReason = %q, want empty for a truncated but content-bearing stream", got)
	}
}

// F14: the incompleteness reason names the offending tool call for a tool_use
// that never stopped, reports an empty stream verbatim, and stays empty for a
// normal complete stream.
func TestStreamRekeyIncompleteReason(t *testing.T) {
	t.Run("tool use without stop", func(t *testing.T) {
		cases := []struct {
			name  string
			frame kiro.Frame
			want  string
		}{
			{name: "real id is reported", frame: rekeyToolFrame("toolu_open", "get_weather", `{"city":"SZ"}`, false), want: "toolu_open"},
			{name: "synthetic id falls back to the tool name", frame: rekeyToolFrame("", "get_weather", `{"city":"SZ"}`, false), want: "get_weather"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				tr := kiro.NewStreamTranslator("claude-sonnet-4.6", 12, false, nil)
				_ = rekeyProcess(t, tr, []kiro.Frame{tc.frame})

				before := tr.IncompleteReason()
				if before == "" {
					t.Fatal("IncompleteReason = empty, want a cause for an open tool_use")
				}
				if !strings.Contains(before, tc.want) {
					t.Fatalf("IncompleteReason = %q, want it to contain %q", before, tc.want)
				}
				tr.FinishEvents()
				if after := tr.IncompleteReason(); after != before {
					t.Fatalf("IncompleteReason after FinishEvents = %q, want the stable value %q", after, before)
				}
			})
		}
	})

	t.Run("empty stream", func(t *testing.T) {
		tr := kiro.NewStreamTranslator("claude-sonnet-4.6", 12, false, nil)
		if got := tr.IncompleteReason(); got != "empty upstream stream" {
			t.Fatalf("IncompleteReason before FinishEvents = %q, want empty upstream stream", got)
		}
		tr.FinishEvents()
		if got := tr.IncompleteReason(); got != "empty upstream stream" {
			t.Fatalf("IncompleteReason after FinishEvents = %q, want empty upstream stream", got)
		}
	})

	t.Run("complete stream", func(t *testing.T) {
		tr := kiro.NewStreamTranslator("claude-sonnet-4.6", 12, false, nil)
		_ = rekeyProcess(t, tr, []kiro.Frame{
			rekeyTextFrame("all good"),
			rekeyMetadataFrame("end_turn"),
		})
		if got := tr.IncompleteReason(); got != "" {
			t.Fatalf("IncompleteReason = %q, want empty for a complete stream", got)
		}
		tr.FinishEvents()
		if got := tr.IncompleteReason(); got != "" {
			t.Fatalf("IncompleteReason after FinishEvents = %q, want empty for a complete stream", got)
		}
	})
}

// F47: FinishEvents is idempotent - the second call returns nil, Finished flips
// to true, and message_stop is never appended twice - and late frames are
// ignored once the stream is finished.
func TestStreamRekeyFinishEventsIdempotent(t *testing.T) {
	tr := kiro.NewStreamTranslator("claude-sonnet-4.6", 12, false, nil)
	prefix := rekeyProcess(t, tr, []kiro.Frame{rekeyTextFrame("done")})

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
	if first[len(first)-1].Event != "message_stop" {
		t.Fatalf("last finish event = %q, want message_stop", first[len(first)-1].Event)
	}
	if second := tr.FinishEvents(); second != nil {
		t.Fatalf("second FinishEvents = %d events, want nil", len(second))
	}

	events := append(append([]kiro.SSEEvent{}, prefix...), first...)
	if got := rekeyCountEvent(events, "message_stop"); got != 1 {
		t.Fatalf("message_stop count = %d, want exactly 1", got)
	}
	if got := rekeyCountEvent(events, "message_delta"); got != 1 {
		t.Fatalf("message_delta count = %d, want exactly 1", got)
	}

	late, err := tr.ProcessFrame(rekeyTextFrame("late text"))
	if err != nil {
		t.Fatalf("ProcessFrame after finish = error %v, want nil", err)
	}
	if len(late) != 0 {
		t.Fatalf("ProcessFrame after finish = %d events, want none (no second message_stop)", len(late))
	}
	if got := rekeyEventNames(late); strings.Contains(got, "message_stop") {
		t.Fatalf("late frame appended another message_stop: %s", got)
	}
}

// Event-sequence contract: one complete turn has exactly one message_start,
// exactly one trailing message_stop, and every started content block is stopped
// exactly once after its start.
func TestStreamRekeyEventSequenceContract(t *testing.T) {
	tr := kiro.NewStreamTranslator("claude-sonnet-4.6", 12, false, nil)
	events := rekeyProcess(t, tr, []kiro.Frame{
		rekeyTextFrame("hello"),
		rekeyToolFrame("toolu_1", "get_weather", `{"city":"SZ"}`, true),
		rekeyMetadataFrame("tool_use"),
	})
	events = append(events, tr.FinishEvents()...)

	if got := rekeyCountEvent(events, "message_start"); got != 1 {
		t.Fatalf("message_start count = %d, want exactly 1", got)
	}
	if events[0].Event != "message_start" {
		t.Fatalf("first event = %q, want message_start", events[0].Event)
	}
	if got := rekeyCountEvent(events, "message_stop"); got != 1 {
		t.Fatalf("message_stop count = %d, want exactly 1", got)
	}
	if last := events[len(events)-1]; last.Event != "message_stop" {
		t.Fatalf("last event = %q, want message_stop", last.Event)
	}

	startPos := map[int]int{}
	stopPos := map[int]int{}
	for pos, ev := range events {
		switch ev.Event {
		case "content_block_start":
			idx, ok := ev.Data["index"].(int)
			if !ok {
				t.Fatalf("content_block_start index is not an int: %+v", ev.Data)
			}
			if _, dup := startPos[idx]; dup {
				t.Fatalf("duplicate content_block_start for index %d", idx)
			}
			startPos[idx] = pos
		case "content_block_stop":
			idx, ok := ev.Data["index"].(int)
			if !ok {
				t.Fatalf("content_block_stop index is not an int: %+v", ev.Data)
			}
			if _, dup := stopPos[idx]; dup {
				t.Fatalf("duplicate content_block_stop for index %d", idx)
			}
			stopPos[idx] = pos
		}
	}
	if len(startPos) == 0 {
		t.Fatal("no content_block_start emitted for a stream with text and a tool_use")
	}
	if len(stopPos) != len(startPos) {
		t.Fatalf("content_block_start count = %d, content_block_stop count = %d, want them balanced", len(startPos), len(stopPos))
	}
	for idx, sp := range startPos {
		ep, ok := stopPos[idx]
		if !ok {
			t.Fatalf("content_block_start for index %d has no matching content_block_stop", idx)
		}
		if ep <= sp {
			t.Fatalf("content_block_stop for index %d (pos %d) does not follow its start (pos %d)", idx, ep, sp)
		}
	}
	if got := rekeyCountEvent(events, "message_delta"); got != 1 {
		t.Fatalf("message_delta count = %d, want exactly 1", got)
	}
	reason, _ := rekeyStopReason(t, events)
	if reason != "tool_use" {
		t.Fatalf("stop_reason = %q, want tool_use", reason)
	}
	if err := tr.Validate(); err != nil {
		t.Fatalf("Validate after a complete turn = %v, want nil", err)
	}
	if !tr.Finished() {
		t.Fatal("Finished() = false after FinishEvents")
	}
	if got := tr.IncompleteReason(); got != "" {
		t.Fatalf("IncompleteReason = %q, want empty for a complete turn", got)
	}
}
