package kiro

import (
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"

	"kiro-anthropic-proxy/internal/auth"
)

// testRequestJSON builds a minimal valid Anthropic request body, letting each
// case override or add top-level fields.
func testRequestJSON(t *testing.T, extra map[string]any) []byte {
	t.Helper()
	body := map[string]any{
		"model":      "claude-sonnet-4-6",
		"max_tokens": 128,
		"messages":   []any{map[string]any{"role": "user", "content": "hello"}},
	}
	for k, v := range extra {
		body[k] = v
	}
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal test request: %v", err)
	}
	return raw
}

// testToolSpecs returns Anthropic tool declarations for the given names.
func testToolSpecs(names ...string) []any {
	tools := make([]any, 0, len(names))
	for _, name := range names {
		tools = append(tools, map[string]any{
			"name":         name,
			"description":  "test tool",
			"input_schema": map[string]any{"type": "object", "properties": map[string]any{}},
		})
	}
	return tools
}

// allHistoryUserText joins the user-side history content, which is where the
// converter injects the synthetic system prompt and tool_choice instructions.
func allHistoryUserText(conv *ConversionResult) string {
	var parts []string
	for _, h := range conv.Request.ConversationState.History {
		if h.User != nil {
			parts = append(parts, h.User.Content)
		}
	}
	return strings.Join(parts, "\n")
}

func TestConvertRequestUnsupportedDiagnostics(t *testing.T) {
	cases := []struct {
		name        string
		extra       map[string]any
		wantStops   []string
		wantIgnored []string
	}{
		{
			name:        "stop sequences are reported instead of sent upstream",
			extra:       map[string]any{"stop_sequences": []string{"END", "", "HALT"}},
			wantStops:   []string{"END", "HALT"},
			wantIgnored: []string{"max_tokens"},
		},
		{
			name:        "sampling parameters are reported as ignored",
			extra:       map[string]any{"temperature": 0.2, "top_p": 0.9, "top_k": 5},
			wantIgnored: []string{"temperature", "top_p", "top_k", "max_tokens"},
		},
		{
			name:        "clean request still reports the dropped max_tokens",
			extra:       map[string]any{},
			wantIgnored: []string{"max_tokens"},
		},
		{
			name:        "zero max_tokens means the client omitted it",
			extra:       map[string]any{"max_tokens": 0},
			wantIgnored: nil,
		},
		{
			name:        "stop sequences and sampling together",
			extra:       map[string]any{"stop_sequences": []string{"DONE"}, "temperature": 1.0, "top_p": 0.5},
			wantStops:   []string{"DONE"},
			wantIgnored: []string{"temperature", "top_p", "max_tokens"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req, err := ParseAnthropicRequest(testRequestJSON(t, tc.extra))
			if err != nil {
				t.Fatalf("ParseAnthropicRequest: %v", err)
			}
			conv, err := ConvertRequest(req)
			if err != nil {
				t.Fatalf("ConvertRequest: %v", err)
			}
			if !reflect.DeepEqual(conv.StopSequencesUnsupported, tc.wantStops) {
				t.Fatalf("StopSequencesUnsupported = %#v, want %#v", conv.StopSequencesUnsupported, tc.wantStops)
			}
			if !reflect.DeepEqual(conv.IgnoredParams, tc.wantIgnored) {
				t.Fatalf("IgnoredParams = %#v, want %#v", conv.IgnoredParams, tc.wantIgnored)
			}
		})
	}
}

func TestConvertRequestToolChoice(t *testing.T) {
	cases := []struct {
		name       string
		toolChoice any
		wantSubstr string
		wantAbsent string
		wantErr    string
	}{
		{
			name:       "any injects mandatory tool constraint",
			toolChoice: map[string]any{"type": "any"},
			wantSubstr: "<tool_choice>Tool use is mandatory on this turn: you must call at least one of the available tools.",
		},
		{
			name:       "named tool constraint mentions the tool",
			toolChoice: map[string]any{"type": "tool", "name": "lookup"},
			wantSubstr: `you must call the tool "lookup"`,
		},
		{
			name:       "named tool without name fails",
			toolChoice: map[string]any{"type": "tool"},
			wantErr:    `requires a name`,
		},
		{
			name:       "named tool not in tools list fails",
			toolChoice: map[string]any{"type": "tool", "name": "missing_tool"},
			wantErr:    `not present in the tools list`,
		},
		{
			name:       "unsupported tool_choice type fails",
			toolChoice: map[string]any{"type": "bogus"},
			wantErr:    `unsupported tool_choice type`,
		},
		{
			name:       "auto adds no constraint",
			toolChoice: map[string]any{"type": "auto"},
			wantAbsent: "<tool_choice>",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw := testRequestJSON(t, map[string]any{
				"tools":       testToolSpecs("lookup"),
				"tool_choice": tc.toolChoice,
			})
			req, err := ParseAnthropicRequest(raw)
			if err != nil {
				t.Fatalf("ParseAnthropicRequest: %v", err)
			}
			conv, err := ConvertRequest(req)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("ConvertRequest error = %v, want substring %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("ConvertRequest: %v", err)
			}
			text := allHistoryUserText(conv)
			if tc.wantSubstr != "" && !strings.Contains(text, tc.wantSubstr) {
				t.Fatalf("injected system text %q does not contain %q", text, tc.wantSubstr)
			}
			if tc.wantAbsent != "" && strings.Contains(text, tc.wantAbsent) {
				t.Fatalf("injected system text %q unexpectedly contains %q", text, tc.wantAbsent)
			}
		})
	}
}

func TestConvertRequestImages(t *testing.T) {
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
		name        string
		blocks      []any
		wantFormats []string
		wantDropped int
	}{
		{
			name: "supported formats are preserved",
			blocks: []any{
				imageBlock("image/png"),
				imageBlock("image/jpeg"),
				imageBlock("image/webp"),
				imageBlock("image/gif"),
			},
			wantFormats: []string{"png", "jpeg", "webp", "gif"},
		},
		{
			name:        "unsupported formats are dropped and counted",
			blocks:      []any{imageBlock("image/bmp"), imageBlock("image/svg+xml")},
			wantDropped: 2,
		},
		{
			name:        "mixed formats keep the whitelist only",
			blocks:      []any{imageBlock("image/png"), imageBlock("image/tiff")},
			wantFormats: []string{"png"},
			wantDropped: 1,
		},
		{
			name:        "url sources are dropped",
			blocks:      []any{urlBlock},
			wantDropped: 1,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			content := append([]any{map[string]any{"type": "text", "text": "describe these"}}, tc.blocks...)
			raw := testRequestJSON(t, map[string]any{
				"messages": []any{map[string]any{"role": "user", "content": content}},
			})
			req, err := ParseAnthropicRequest(raw)
			if err != nil {
				t.Fatalf("ParseAnthropicRequest: %v", err)
			}
			conv, err := ConvertRequest(req)
			if err != nil {
				t.Fatalf("ConvertRequest: %v", err)
			}
			if conv.DroppedImages != tc.wantDropped {
				t.Fatalf("DroppedImages = %d, want %d", conv.DroppedImages, tc.wantDropped)
			}
			imgs := conv.Request.ConversationState.CurrentMessage.UserInputMessage.Images
			gotFormats := make([]string, 0, len(imgs))
			for _, img := range imgs {
				gotFormats = append(gotFormats, img.Format)
			}
			if !slices.Equal(gotFormats, tc.wantFormats) {
				t.Fatalf("image formats = %#v, want %#v", gotFormats, tc.wantFormats)
			}
		})
	}
}

func TestConvertRequestSystemBlocks(t *testing.T) {
	cases := []struct {
		name           string
		system         any
		wantContains   []string
		wantAbsent     string
		wantSystemTurn bool
	}{
		{
			name: "empty text and unknown block types are skipped",
			system: []any{
				map[string]any{"type": "text", "text": "keep me"},
				map[string]any{"type": "text", "text": "   "},
				map[string]any{"type": "image", "source": map[string]any{"type": "base64", "media_type": "image/png", "data": "AAAA"}},
				map[string]any{"type": "tool_result", "text": "unknown block text"},
				map[string]any{"type": "text", "text": "also keep me"},
			},
			wantContains:   []string{"keep me", "also keep me"},
			wantAbsent:     "unknown block text",
			wantSystemTurn: true,
		},
		{
			name: "only unusable blocks inject no system turn",
			system: []any{
				map[string]any{"type": "text", "text": ""},
				map[string]any{"type": "tool_result", "text": "unknown block text"},
			},
			wantAbsent:     "unknown block text",
			wantSystemTurn: false,
		},
		{
			name:           "plain string system is kept",
			system:         "plain system prompt",
			wantContains:   []string{"plain system prompt"},
			wantSystemTurn: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw := testRequestJSON(t, map[string]any{"system": tc.system})
			req, err := ParseAnthropicRequest(raw)
			if err != nil {
				t.Fatalf("ParseAnthropicRequest: %v", err)
			}
			conv, err := ConvertRequest(req)
			if err != nil {
				t.Fatalf("ConvertRequest: %v", err)
			}
			text := allHistoryUserText(conv)
			hasSystemTurn := strings.Contains(text, systemPromptOpenTag)
			if hasSystemTurn != tc.wantSystemTurn {
				t.Fatalf("system turn present = %v, want %v (history text %q)", hasSystemTurn, tc.wantSystemTurn, text)
			}
			for _, want := range tc.wantContains {
				if !strings.Contains(text, want) {
					t.Fatalf("history text %q does not contain %q", text, want)
				}
			}
			if tc.wantAbsent != "" && strings.Contains(text, tc.wantAbsent) {
				t.Fatalf("history text %q unexpectedly contains %q", text, tc.wantAbsent)
			}
		})
	}
}

// toolUseBlock builds an assistant tool_use block for converter tests.
func toolUseBlock(id, name string) map[string]any {
	return map[string]any{
		"type":  "tool_use",
		"id":    id,
		"name":  name,
		"input": map[string]any{},
	}
}

// toolResultBlock builds a user tool_result block carrying arbitrary content,
// including image blocks, so tests can exercise the Kiro toolResults path.
func toolResultBlock(id string, content any) map[string]any {
	return map[string]any{
		"type":        "tool_result",
		"tool_use_id": id,
		"content":     content,
	}
}

func TestConvertRequestToolResultImages(t *testing.T) {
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
		name        string
		toolUses    []any
		toolResults []any
		wantFormats []string
		wantDropped int
		wantText    []string
		wantAbsent  string
	}{
		{
			name:        "inline image is attached to the user message",
			toolUses:    []any{toolUseBlock("tu_1", "lookup")},
			toolResults: []any{toolResultBlock("tu_1", []any{map[string]any{"type": "text", "text": "see screenshot"}, imageBlock("image/png")})},
			wantFormats: []string{"png"},
			wantText:    []string{"see screenshot", "[image #1 attached to this message]"},
		},
		{
			name:     "images from several tool results keep message-level numbering",
			toolUses: []any{toolUseBlock("tu_1", "lookup"), toolUseBlock("tu_2", "lookup")},
			toolResults: []any{
				toolResultBlock("tu_1", []any{imageBlock("image/png")}),
				toolResultBlock("tu_2", []any{imageBlock("image/jpeg")}),
			},
			wantFormats: []string{"png", "jpeg"},
			wantText:    []string{"[image #1 attached to this message]", "[image #2 attached to this message]"},
		},
		{
			name:        "url image is dropped with an explicit placeholder",
			toolUses:    []any{toolUseBlock("tu_1", "lookup")},
			toolResults: []any{toolResultBlock("tu_1", []any{urlBlock})},
			wantDropped: 1,
			wantText:    []string{"[image omitted"},
			wantAbsent:  "(empty)",
		},
		{
			name:        "unsupported format is dropped with an explicit placeholder",
			toolUses:    []any{toolUseBlock("tu_1", "lookup")},
			toolResults: []any{toolResultBlock("tu_1", []any{imageBlock("image/bmp")})},
			wantDropped: 1,
			wantText:    []string{"[image omitted"},
			wantAbsent:  "(empty)",
		},
		{
			name:        "text-only tool result is unchanged",
			toolUses:    []any{toolUseBlock("tu_1", "lookup")},
			toolResults: []any{toolResultBlock("tu_1", "plain output")},
			wantText:    []string{"plain output"},
		},
		{
			name:        "empty tool result keeps the empty marker",
			toolUses:    []any{toolUseBlock("tu_1", "lookup")},
			toolResults: []any{toolResultBlock("tu_1", nil)},
			wantText:    []string{"(empty)"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw := testRequestJSON(t, map[string]any{
				"messages": []any{
					map[string]any{"role": "user", "content": "run the tool"},
					map[string]any{"role": "assistant", "content": tc.toolUses},
					map[string]any{"role": "user", "content": tc.toolResults},
				},
			})
			req, err := ParseAnthropicRequest(raw)
			if err != nil {
				t.Fatalf("ParseAnthropicRequest: %v", err)
			}
			conv, err := ConvertRequest(req)
			if err != nil {
				t.Fatalf("ConvertRequest: %v", err)
			}
			userMsg := conv.Request.ConversationState.CurrentMessage.UserInputMessage
			gotFormats := make([]string, 0, len(userMsg.Images))
			for _, img := range userMsg.Images {
				gotFormats = append(gotFormats, img.Format)
			}
			if !slices.Equal(gotFormats, tc.wantFormats) {
				t.Fatalf("image formats = %#v, want %#v", gotFormats, tc.wantFormats)
			}
			if conv.DroppedImages != tc.wantDropped {
				t.Fatalf("DroppedImages = %d, want %d", conv.DroppedImages, tc.wantDropped)
			}
			var texts []string
			for _, tr := range userMsg.UserInputMessageContext.ToolResults {
				for _, part := range tr.Content {
					if s, ok := part["text"].(string); ok {
						texts = append(texts, s)
					}
				}
			}
			joined := strings.Join(texts, "\n")
			for _, want := range tc.wantText {
				if !strings.Contains(joined, want) {
					t.Fatalf("tool result text %q does not contain %q", joined, want)
				}
			}
			if tc.wantAbsent != "" && strings.Contains(joined, tc.wantAbsent) {
				t.Fatalf("tool result text %q unexpectedly contains %q", joined, tc.wantAbsent)
			}
		})
	}
}

func TestConvertRequestAdditionalModelFields(t *testing.T) {
	cases := []struct {
		name             string
		model            string
		outputEffort     string
		thinking         map[string]any
		wantNil          bool
		wantOutputConfig string
		wantReasoning    string
	}{
		{
			name:         "model without native reasoning omits the field",
			model:        "gpt-6.2-astra",
			outputEffort: "high",
			wantNil:      true,
		},
		{
			name:     "legacy claude omits the field even with adaptive thinking",
			model:    "claude-sonnet-4-5",
			thinking: map[string]any{"type": "adaptive"},
			wantNil:  true,
		},
		{
			name:         "disabled thinking omits the field",
			model:        "claude-opus-4.7",
			outputEffort: "high",
			thinking:     map[string]any{"type": "disabled"},
			wantNil:      true,
		},
		{
			name:             "xhigh is preserved where supported",
			model:            "claude-opus-4-7",
			outputEffort:     "xhigh",
			wantOutputConfig: "xhigh",
		},
		{
			name:             "x-high degrades to high on older claude",
			model:            "claude-opus-4-6",
			outputEffort:     "x-high",
			wantOutputConfig: "high",
		},
		{
			name:             "unknown effort falls back to high",
			model:            "claude-sonnet-4-6",
			outputEffort:     "ultra",
			wantOutputConfig: "high",
		},
		{
			name:         "none effort omits the field",
			model:        "claude-opus-4.7",
			outputEffort: "none",
			wantNil:      true,
		},
		{
			name:         "disabled effort omits the field",
			model:        "claude-opus-4.7",
			outputEffort: "disabled",
			wantNil:      true,
		},
		{
			name:          "gpt uses the reasoning wire field",
			model:         "gpt-5.6-sol",
			outputEffort:  "medium",
			wantReasoning: "medium",
		},
		{
			name:          "grok max maps to xhigh on the reasoning wire field",
			model:         "grok-4.7",
			outputEffort:  "max",
			wantReasoning: "xhigh",
		},
		{
			name:             "adaptive thinking defaults to high",
			model:            "claude-sonnet-4-6",
			thinking:         map[string]any{"type": "adaptive"},
			wantOutputConfig: "high",
		},
		{
			name:    "no effort means no additional fields",
			model:   "claude-opus-4.7",
			wantNil: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			extra := map[string]any{"model": tc.model}
			if tc.outputEffort != "" {
				extra["output_config"] = map[string]any{"effort": tc.outputEffort}
			}
			if tc.thinking != nil {
				extra["thinking"] = tc.thinking
			}
			req, err := ParseAnthropicRequest(testRequestJSON(t, extra))
			if err != nil {
				t.Fatalf("ParseAnthropicRequest: %v", err)
			}
			conv, err := ConvertRequest(req)
			if err != nil {
				t.Fatalf("ConvertRequest: %v", err)
			}
			fields := conv.Request.AdditionalModelRequestFields
			if tc.wantNil {
				if fields != nil {
					t.Fatalf("AdditionalModelRequestFields = %+v, want nil", fields)
				}
				return
			}
			if fields == nil {
				t.Fatalf("AdditionalModelRequestFields = nil, want output_config=%q reasoning=%q", tc.wantOutputConfig, tc.wantReasoning)
			}
			if tc.wantOutputConfig != "" {
				if fields.OutputConfig == nil || fields.OutputConfig.Effort != tc.wantOutputConfig {
					t.Fatalf("OutputConfig = %+v, want effort %q", fields.OutputConfig, tc.wantOutputConfig)
				}
				if fields.Reasoning != nil {
					t.Fatalf("Reasoning = %+v, want nil", fields.Reasoning)
				}
				return
			}
			if fields.Reasoning == nil || fields.Reasoning.Effort != tc.wantReasoning {
				t.Fatalf("Reasoning = %+v, want effort %q", fields.Reasoning, tc.wantReasoning)
			}
			if fields.OutputConfig != nil {
				t.Fatalf("OutputConfig = %+v, want nil", fields.OutputConfig)
			}
		})
	}
}

func TestNormalizeEffort(t *testing.T) {
	cases := []struct {
		model  string
		effort string
		want   string
	}{
		{"claude-opus-4.7", "", ""},
		{"claude-opus-4.7", "none", ""},
		{"claude-opus-4.7", "NONE", ""},
		{"claude-opus-4.7", "disabled", ""},
		{"claude-opus-4.7", "low", "low"},
		{"claude-opus-4.7", " Medium ", "medium"},
		{"claude-opus-4.7", "HIGH", "high"},
		{"claude-opus-4.7", "xhigh", "xhigh"},
		{"claude-opus-4.7", "x-high", "xhigh"},
		{"claude-opus-4.7", "x_high", "xhigh"},
		{"claude-opus-4.6", "xhigh", "high"},
		{"claude-sonnet-4.6", "x-high", "high"},
		{"claude-opus-4-6", "x-high", "high"},
		{"claude-opus-4-7", "xhigh", "xhigh"},
		{"claude-sonnet-4-6", "xhigh", "high"},
		{"claude-sonnet-4.5", "xhigh", "high"},
		{"claude-opus-4.7", "ultra", "high"},
		{"claude-opus-4.7", "max", "max"},
		{"claude-opus-4.7", "MAX", "max"},
		{"grok-4.7", "max", "xhigh"},
		{"gpt-5.6-sol", "none", ""},
	}
	for _, tc := range cases {
		if got := NormalizeEffort(tc.model, tc.effort); got != tc.want {
			t.Errorf("NormalizeEffort(%q, %q) = %q, want %q", tc.model, tc.effort, got, tc.want)
		}
	}
}

func TestSupportsNativeReasoning(t *testing.T) {
	cases := map[string]bool{
		"claude-opus-4.6":   true,
		"claude-opus-4.7":   true,
		"claude-opus-4.8":   true,
		"claude-sonnet-4.6": true,
		"claude-opus-5":     true,
		"claude-sonnet-5.5": true,
		"claude-fable-5":    true,
		"claude-sonnet-4.5": false,
		"claude-haiku-4.5":  false,
		"claude-sonnet-4.9": false,
		"claude-sonnet-4-6": true,
		"claude-opus-4-5":   false,
		"gpt-5.6-sol":       true,
		"gpt-6.2-astra":     false,
		"grok-4.7":          true,
		"auto":              false,
		"":                  false,
	}
	for model, want := range cases {
		if got := SupportsNativeReasoning(model); got != want {
			t.Errorf("SupportsNativeReasoning(%q) = %v, want %v", model, got, want)
		}
	}
}

func TestIsClaudeModel(t *testing.T) {
	cases := map[string]bool{
		"claude-sonnet-4-6": true,
		"Claude-Opus-4-6":   true,
		"  claude-opus-5 ":  true,
		"claude-sonet-4-6":  true,
		"gpt-5.6-sol":       false,
		"auto":              false,
		"claude":            false,
		"":                  false,
	}
	for model, want := range cases {
		if got := IsClaudeModel(model); got != want {
			t.Errorf("IsClaudeModel(%q) = %v, want %v", model, got, want)
		}
	}
}

func TestContextWindow(t *testing.T) {
	cases := []struct {
		model string
		want  int
	}{
		{"auto", 1_000_000},
		{"claude-sonnet-4-5", 200_000},
		{"claude-sonnet-4.5", 200_000},
		{"claude-opus-4.5", 200_000},
		{"claude-haiku-4-5", 200_000},
		{"claude-3-5-sonnet", 200_000},
		{"claude-sonnet-4-6", 1_000_000},
		{"claude-sonnet-4-6-20260217", 1_000_000},
		{"claude-opus-4-8", 1_000_000},
		{"claude-opus-4-9", 1_000_000},
		{"claude-haiku-5-5", 1_000_000},
		{"claude-5", 1_000_000},
		{"claude-unknown", 200_000},
		{"gpt-5.6-sol", 986_000},
		{"gpt-6.2-astra", 986_000},
		{"grok-4.7", 500_000},
		{"qwen3-coder-next", 256_000},
		{"some-unknown-model", 200_000},
	}
	for _, tc := range cases {
		if got := ContextWindow(tc.model); got != tc.want {
			t.Errorf("ContextWindow(%q) = %d, want %d", tc.model, got, tc.want)
		}
	}
}

func TestMapModelUnknownModelPolicy(t *testing.T) {
	// Non-Claude IDs pass through verbatim, and a misspelled claude-* ID is also
	// passed through so the upstream rejects it instead of the proxy guessing a
	// different Claude version.
	cases := map[string]string{
		"gpt-6.2-astra":    "gpt-6.2-astra",
		"qwen3-coder-next": "qwen3-coder-next",
		"grok-4.7":         "grok-4.7",
		"claude-sonet-4-6": "claude-sonet-4-6",
		"claude-sonnet":    "claude-sonnet",
	}
	for in, want := range cases {
		if got := MapModel(in); got != want {
			t.Errorf("MapModel(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestConvertRequestEnvStateOperatingSystem(t *testing.T) {
	req, err := ParseAnthropicRequest(testRequestJSON(t, nil))
	if err != nil {
		t.Fatalf("ParseAnthropicRequest: %v", err)
	}
	conv, err := ConvertRequest(req)
	if err != nil {
		t.Fatalf("ConvertRequest: %v", err)
	}
	got := conv.Request.ConversationState.CurrentMessage.UserInputMessage.UserInputMessageContext.EnvState.OperatingSystem
	if want := auth.OSName(); got != want {
		t.Fatalf("EnvState.OperatingSystem = %q, want auth.OSName() = %q", got, want)
	}
}
