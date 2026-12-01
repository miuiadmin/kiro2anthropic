package kiro_test

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"kiro-anthropic-proxy/internal/auth"
	"kiro-anthropic-proxy/internal/kiro"
)

// inboundMessage serializes an Anthropic message content the same way the HTTP
// handler receives it, so the converter takes its real decoding path.
func inboundMessage(t *testing.T, role string, content any) kiro.AnthropicMessage {
	t.Helper()
	raw, err := json.Marshal(content)
	if err != nil {
		t.Fatalf("marshal %q content: %v", role, err)
	}
	return kiro.AnthropicMessage{Role: role, Content: raw}
}

// convertInbound runs the exported inbound translation used by the HTTP handler.
func convertInbound(t *testing.T, req *kiro.AnthropicRequest) *kiro.ConversionResult {
	t.Helper()
	conv, err := kiro.ConvertRequest(req)
	if err != nil {
		t.Fatalf("ConvertRequest: %v", err)
	}
	return conv
}

// inboundToolResults returns the tool results the converter attached to the
// current turn, falling back to the last user history turn. Kiro accepts tool
// results in either place depending on where the tool_result blocks appeared.
func inboundToolResults(conv *kiro.ConversionResult) []kiro.UpstreamToolResult {
	state := conv.Request.ConversationState
	if ctx := state.CurrentMessage.UserInputMessage.UserInputMessageContext; ctx != nil && len(ctx.ToolResults) > 0 {
		return ctx.ToolResults
	}
	for i := len(state.History) - 1; i >= 0; i-- {
		user := state.History[i].User
		if user != nil && user.UserInputMessageContext != nil && len(user.UserInputMessageContext.ToolResults) > 0 {
			return user.UserInputMessageContext.ToolResults
		}
	}
	return nil
}

// inboundImages returns the images the converter attached to the current turn,
// falling back to the last user history turn.
func inboundImages(conv *kiro.ConversionResult) []kiro.UpstreamImage {
	state := conv.Request.ConversationState
	if imgs := state.CurrentMessage.UserInputMessage.Images; len(imgs) > 0 {
		return imgs
	}
	for i := len(state.History) - 1; i >= 0; i-- {
		if user := state.History[i].User; user != nil && len(user.Images) > 0 {
			return user.Images
		}
	}
	return nil
}

// toolResultText flattens an upstream tool result's content parts into text.
func toolResultText(tr kiro.UpstreamToolResult) string {
	parts := make([]string, 0, len(tr.Content))
	for _, part := range tr.Content {
		if s, ok := part["text"].(string); ok {
			parts = append(parts, s)
		}
	}
	return strings.Join(parts, "\n")
}

// effortOf reads the normalized effort from whichever wire field the converter
// chose for the model.
func effortOf(fields *kiro.AdditionalFields) string {
	if fields == nil {
		return ""
	}
	if fields.OutputConfig != nil {
		return fields.OutputConfig.Effort
	}
	if fields.Reasoning != nil {
		return fields.Reasoning.Effort
	}
	return ""
}

// TestConvertRequestToolResultContentShapes covers the three inbound
// tool_result content shapes (string, multi-block array, null), the is_error
// mapping, and dropping blocks that carry no tool_use_id.
func TestConvertRequestToolResultContentShapes(t *testing.T) {
	type wantResult struct {
		id           string
		text         string
		textContains string
		status       string
		isError      bool
	}
	cases := []struct {
		name     string
		messages []kiro.AnthropicMessage // used when set instead of blocks
		blocks   []map[string]any
		want     []wantResult
	}{
		{
			name: "string content is forwarded verbatim",
			blocks: []map[string]any{
				{"type": "tool_result", "tool_use_id": "tu_text", "content": "first line\nsecond line"},
			},
			want: []wantResult{{id: "tu_text", text: "first line\nsecond line", status: "success"}},
		},
		{
			name: "multi segment text content is newline joined",
			blocks: []map[string]any{
				{"type": "tool_result", "tool_use_id": "tu_parts", "content": []any{
					map[string]any{"type": "text", "text": "alpha"},
					map[string]any{"type": "text", "text": "beta"},
				}},
			},
			want: []wantResult{{id: "tu_parts", text: "alpha\nbeta", status: "success"}},
		},
		{
			name: "nil content without error becomes the empty marker",
			blocks: []map[string]any{
				{"type": "tool_result", "tool_use_id": "tu_nil", "content": nil},
			},
			want: []wantResult{{id: "tu_nil", text: "(empty)", status: "success"}},
		},
		{
			name: "nil content with error keeps an error explanation",
			blocks: []map[string]any{
				{"type": "tool_result", "tool_use_id": "tu_nil_err", "content": nil, "is_error": true},
			},
			want: []wantResult{{id: "tu_nil_err", textContains: "Tool returned an error", status: "error", isError: true}},
		},
		{
			name: "error flag sets status and isError",
			blocks: []map[string]any{
				{"type": "tool_result", "tool_use_id": "tu_err", "content": "boom", "is_error": true},
			},
			want: []wantResult{{id: "tu_err", text: "boom", status: "error", isError: true}},
		},
		{
			name: "block without tool_use_id is dropped",
			blocks: []map[string]any{
				{"type": "tool_result", "tool_use_id": "tu_keep", "content": "kept"},
				{"type": "tool_result", "content": "orphan without id"},
			},
			want: []wantResult{{id: "tu_keep", text: "kept", status: "success"}},
		},
		{
			name: "results also reach the last user history turn",
			messages: []kiro.AnthropicMessage{
				inboundMessage(t, "user", "run the tool"),
				inboundMessage(t, "assistant", []any{
					map[string]any{"type": "tool_use", "id": "tu_hist", "name": "lookup", "input": map[string]any{}},
				}),
				inboundMessage(t, "user", []any{
					map[string]any{"type": "tool_result", "tool_use_id": "tu_hist", "content": "history output"},
				}),
				inboundMessage(t, "assistant", "done"),
				inboundMessage(t, "user", "thanks"),
			},
			want: []wantResult{{id: "tu_hist", text: "history output", status: "success"}},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			messages := tc.messages
			if messages == nil {
				content := make([]any, 0, len(tc.blocks))
				for _, block := range tc.blocks {
					content = append(content, block)
				}
				messages = []kiro.AnthropicMessage{inboundMessage(t, "user", content)}
			}
			conv := convertInbound(t, &kiro.AnthropicRequest{
				Model:    "claude-sonnet-4.6",
				Messages: messages,
			})
			got := inboundToolResults(conv)
			if len(got) != len(tc.want) {
				t.Fatalf("tool results = %#v, want %d entries", got, len(tc.want))
			}
			for i, want := range tc.want {
				tr := got[i]
				if tr.ToolUseID != want.id {
					t.Errorf("tool result[%d].ToolUseID = %q, want %q", i, tr.ToolUseID, want.id)
				}
				if tr.Status != want.status {
					t.Errorf("tool result[%d].Status = %q, want %q", i, tr.Status, want.status)
				}
				if tr.IsError != want.isError {
					t.Errorf("tool result[%d].IsError = %v, want %v", i, tr.IsError, want.isError)
				}
				text := toolResultText(tr)
				if text == "" {
					t.Errorf("tool result[%d] has empty content", i)
				}
				if want.text != "" && text != want.text {
					t.Errorf("tool result[%d] text = %q, want %q", i, text, want.text)
				}
				if want.textContains != "" && !strings.Contains(text, want.textContains) {
					t.Errorf("tool result[%d] text = %q, want it to contain %q", i, text, want.textContains)
				}
			}
			for _, tr := range got {
				if tr.ToolUseID == "" {
					t.Errorf("dropped tool_result block still produced a tool result: %#v", tr)
				}
			}
		})
	}
}

// TestConvertRequestToolResultImageAttachments covers images embedded in tool_result
// content: inline png images are forwarded and referenced by a placeholder, while
// images Kiro cannot forward are dropped, counted, and replaced by an explicit
// placeholder instead of degrading to "(empty)".
func TestConvertRequestToolResultImageAttachments(t *testing.T) {
	imageBlock := func(mediaType string) map[string]any {
		return map[string]any{
			"type": "image",
			"source": map[string]any{
				"type":       "base64",
				"media_type": mediaType,
				"data":       "aGVsbG8=",
			},
		}
	}
	urlBlock := map[string]any{
		"type": "image",
		"source": map[string]any{
			"type": "url",
			"url":  "https://example.com/image.png",
		},
	}
	cases := []struct {
		name             string
		content          []any
		wantImages       int
		wantFormat       string
		wantBytes        string
		wantDropped      int
		wantTextContains string
	}{
		{
			name:             "inline png attaches an image and a placeholder",
			content:          []any{imageBlock("image/png")},
			wantImages:       1,
			wantFormat:       "png",
			wantBytes:        "aGVsbG8=",
			wantTextContains: "[image #",
		},
		{
			name:             "url source is dropped with an explicit placeholder",
			content:          []any{urlBlock},
			wantDropped:      1,
			wantTextContains: "[image omitted",
		},
		{
			name:             "bmp format is dropped with an explicit placeholder",
			content:          []any{imageBlock("image/bmp")},
			wantDropped:      1,
			wantTextContains: "[image omitted",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			conv := convertInbound(t, &kiro.AnthropicRequest{
				Model: "claude-sonnet-4.6",
				Messages: []kiro.AnthropicMessage{
					inboundMessage(t, "user", []any{
						map[string]any{"type": "tool_result", "tool_use_id": "tu_img", "content": tc.content},
					}),
				},
			})
			if conv.DroppedImages != tc.wantDropped {
				t.Fatalf("DroppedImages = %d, want %d", conv.DroppedImages, tc.wantDropped)
			}
			images := inboundImages(conv)
			if len(images) != tc.wantImages {
				t.Fatalf("message images = %#v, want %d", images, tc.wantImages)
			}
			if tc.wantFormat != "" {
				if images[0].Format != tc.wantFormat {
					t.Errorf("image format = %q, want %q", images[0].Format, tc.wantFormat)
				}
				if images[0].Source.Bytes != tc.wantBytes {
					t.Errorf("image bytes = %q, want %q", images[0].Source.Bytes, tc.wantBytes)
				}
			}
			results := inboundToolResults(conv)
			if len(results) != 1 {
				t.Fatalf("tool results = %#v, want 1 entry", results)
			}
			text := toolResultText(results[0])
			if !strings.Contains(text, tc.wantTextContains) {
				t.Errorf("tool result text = %q, want it to contain %q", text, tc.wantTextContains)
			}
			if text == "(empty)" {
				t.Errorf("tool result text degraded to the empty marker")
			}
		})
	}
}

// TestConvertRequestMaxTokensIgnored covers the max_tokens diagnostic: the value
// is never forwarded and only reported when the client actually set it.
func TestConvertRequestMaxTokensIgnored(t *testing.T) {
	intPtr := func(v int) *int { return &v }
	cases := []struct {
		name      string
		maxTokens *int
		want      bool
	}{
		{"positive max_tokens is reported as ignored", intPtr(1024), true},
		{"absent max_tokens is not reported", nil, false},
		{"zero max_tokens is not reported", intPtr(0), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := &kiro.AnthropicRequest{
				Model:    "claude-sonnet-4.6",
				Messages: []kiro.AnthropicMessage{inboundMessage(t, "user", "hello")},
			}
			if tc.maxTokens != nil {
				req.MaxTokens = *tc.maxTokens
			}
			conv := convertInbound(t, req)
			if got := slices.Contains(conv.IgnoredParams, "max_tokens"); got != tc.want {
				t.Fatalf("IgnoredParams = %#v, max_tokens present = %v, want %v", conv.IgnoredParams, got, tc.want)
			}
		})
	}
}

// TestConvertRequestEffortGate covers the native-reasoning gate: effort is only
// sent for models whose upstream accepts it, disabled thinking suppresses the
// field entirely, and the tier is either preserved or degraded to one the model
// allows.
func TestConvertRequestEffortGate(t *testing.T) {
	cases := []struct {
		name        string
		model       string
		effort      string
		thinking    *kiro.AnthropicThinking
		wantNil     bool
		wantEfforts []string
	}{
		{
			name:    "model without native reasoning omits the field",
			model:   "claude-haiku-4.5",
			effort:  "xhigh",
			wantNil: true,
		},
		{
			name:        "native reasoning model keeps a supported tier",
			model:       "claude-opus-5.5",
			effort:      "xhigh",
			wantEfforts: []string{"high", "xhigh"},
		},
		{
			name:     "disabled thinking omits the field",
			model:    "claude-opus-5.5",
			effort:   "xhigh",
			thinking: &kiro.AnthropicThinking{Type: "disabled"},
			wantNil:  true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			conv := convertInbound(t, &kiro.AnthropicRequest{
				Model:        tc.model,
				Messages:     []kiro.AnthropicMessage{inboundMessage(t, "user", "hello")},
				OutputConfig: &kiro.OutputConfig{Effort: tc.effort},
				Thinking:     tc.thinking,
			})
			fields := conv.Request.AdditionalModelRequestFields
			if tc.wantNil {
				if fields != nil {
					t.Fatalf("AdditionalModelRequestFields = %+v, want nil", fields)
				}
				return
			}
			if fields == nil {
				t.Fatalf("AdditionalModelRequestFields = nil, want one of %v", tc.wantEfforts)
			}
			effort := effortOf(fields)
			if !slices.Contains(tc.wantEfforts, effort) {
				t.Fatalf("effort = %q, want one of %v", effort, tc.wantEfforts)
			}
		})
	}
}

// TestContextWindowRules pins the advertised context windows clients use for
// their context meter and auto-compaction threshold.
func TestContextWindowRules(t *testing.T) {
	cases := []struct {
		model string
		want  int
	}{
		{"claude-sonnet-4.8", 1_000_000},
		{"claude-fable-5", 1_000_000},
		{"claude-opus-6", 1_000_000},
		{"claude-sonnet-4.5", 200_000},
		{"gpt-6.2-astra", 986_000},
		{"totally-unknown-model", 200_000},
	}
	for _, tc := range cases {
		if got := kiro.ContextWindow(tc.model); got != tc.want {
			t.Errorf("ContextWindow(%q) = %d, want %d", tc.model, got, tc.want)
		}
	}
}

// TestMapModelCustomModelPolicy pins the unknown-model policy: non-Claude IDs
// pass through verbatim, malformed/oversized IDs are rejected rather than
// guessed at, and IsClaudeModel only recognizes claude-* shapes.
func TestMapModelCustomModelPolicy(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"custom non claude id passes through", "my-custom-model", "my-custom-model"},
		{"empty model is rejected", "", ""},
		{"model at the length limit passes through", strings.Repeat("a", 256), strings.Repeat("a", 256)},
		{"model over the length limit is rejected", strings.Repeat("a", 257), ""},
		{"control character is rejected", "claude-sonnet-4.6\x01", ""},
		{"delete character is rejected", "claude-sonnet-4.6\x7f", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := kiro.MapModel(tc.in); got != tc.want {
				t.Fatalf("MapModel(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

// TestIsClaudeModelDetection covers the claude-* recognition used to decide whether a
// model keeps Claude generation rules.
func TestIsClaudeModelDetection(t *testing.T) {
	cases := []struct {
		model string
		want  bool
	}{
		{"claude-sonnet-4.6", true},
		{"Claude-Opus-5", true},
		{"my-custom-model", false},
		{"gpt-6.2-astra", false},
		{"", false},
	}
	for _, tc := range cases {
		if got := kiro.IsClaudeModel(tc.model); got != tc.want {
			t.Errorf("IsClaudeModel(%q) = %v, want %v", tc.model, got, tc.want)
		}
	}
}

// TestConvertRequestEnvStateUsesHostOS verifies the Kiro envState fingerprint
// reports the platform through auth.OSName, not the raw runtime.GOOS value.
func TestConvertRequestEnvStateUsesHostOS(t *testing.T) {
	conv := convertInbound(t, &kiro.AnthropicRequest{
		Model:    "claude-sonnet-4.6",
		Messages: []kiro.AnthropicMessage{inboundMessage(t, "user", "hello")},
	})
	ctx := conv.Request.ConversationState.CurrentMessage.UserInputMessage.UserInputMessageContext
	if ctx == nil {
		t.Fatal("current message has no UserInputMessageContext")
	}
	if got, want := ctx.EnvState.OperatingSystem, auth.OSName(); got != want {
		t.Fatalf("EnvState.OperatingSystem = %q, want auth.OSName() = %q", got, want)
	}
}
