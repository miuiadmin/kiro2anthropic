package kiro

import (
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"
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
			name:      "stop sequences are reported instead of sent upstream",
			extra:     map[string]any{"stop_sequences": []string{"END", "", "HALT"}},
			wantStops: []string{"END", "HALT"},
		},
		{
			name:        "sampling parameters are reported as ignored",
			extra:       map[string]any{"temperature": 0.2, "top_p": 0.9, "top_k": 5},
			wantIgnored: []string{"temperature", "top_p", "top_k"},
		},
		{
			name:  "clean request has no diagnostics",
			extra: map[string]any{},
		},
		{
			name:        "stop sequences and sampling together",
			extra:       map[string]any{"stop_sequences": []string{"DONE"}, "temperature": 1.0, "top_p": 0.5},
			wantStops:   []string{"DONE"},
			wantIgnored: []string{"temperature", "top_p"},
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
