package kiro

import (
	"encoding/json"
	"math"
)

// Prompt-token estimation for /v1/messages/count_tokens.
//
// Kiro exposes no token-count endpoint, so the gateway can only approximate.
// The heuristics below follow Anthropic's published guidance closely enough to
// be useful for context budgeting and pre-consume sizing:
//
//   - Latin text averages ~4 characters per token, CJK ~1.5 characters.
//   - Every tool definition carries a name/description/schema overhead.
//   - Images are billed by area; without dimensions we approximate from the
//     decoded payload size, clamped to Anthropic's 85..1600 token window.
//
// The result is an estimate, never a billing source of truth, and callers must
// not treat it as exact upstream usage.
const (
	asciiCharsPerToken = 4.0
	cjkCharsPerToken   = 1.5

	bytesPerImageToken = 1000
	minImageTokens     = 85
	maxImageTokens     = 1600

	perMessageOverhead = 4
	perToolOverhead    = 8
)

// EstimateRequestTokens estimates the prompt token count of an Anthropic
// Messages request. It always returns at least 1 so callers can divide safely.
func EstimateRequestTokens(req *AnthropicRequest) int {
	if req == nil {
		return 1
	}
	total := 0
	for _, text := range extractSystemTexts(req.System) {
		total += estimateTextTokens(text)
	}
	// Anthropic bills the full tool definition: name, description and schema.
	for _, tool := range req.Tools {
		total += perToolOverhead
		total += estimateTextTokens(tool.Name)
		total += estimateTextTokens(tool.Description)
		if len(tool.InputSchema) > 0 {
			total += estimateTextTokens(string(tool.InputSchema))
		}
	}

	for _, m := range req.Messages {
		text, isString, blocks := decodeContent(m.Content)
		if isString {
			total += estimateTextTokens(text)
			continue
		}
		for _, block := range blocks {
			total += estimateBlockTokens(block)
		}
		total += perMessageOverhead
	}

	if total < 1 {
		return 1
	}
	return total
}

// estimateBlockTokens scores one Anthropic content block.
func estimateBlockTokens(block map[string]any) int {
	blockType, _ := block["type"].(string)
	switch blockType {
	case "text":
		text, _ := block["text"].(string)
		return estimateTextTokens(text)
	case "thinking":
		thinking, _ := block["thinking"].(string)
		return estimateTextTokens(thinking)
	case "tool_use":
		name, _ := block["name"].(string)
		tokens := perToolOverhead + estimateTextTokens(name)
		if input := block["input"]; input != nil {
			if encoded, err := json.Marshal(input); err == nil {
				tokens += estimateTextTokens(string(encoded))
			}
		}
		return tokens
	case "tool_result":
		return estimateTextTokens(extractToolResultText(block["content"]))
	case "image":
		return estimateImageTokens(block)
	default:
		// Unknown blocks still consume framing tokens.
		return perMessageOverhead
	}
}

// estimateImageTokens approximates image cost from the base64 payload size.
func estimateImageTokens(block map[string]any) int {
	source, ok := block["source"].(map[string]any)
	if !ok {
		return minImageTokens
	}
	data, _ := source["data"].(string)
	if data == "" {
		// A URL-referenced image still costs at least the floor amount.
		return minImageTokens
	}
	decodedBytes := len(data) * 3 / 4
	tokens := decodedBytes / bytesPerImageToken
	if tokens < minImageTokens {
		return minImageTokens
	}
	if tokens > maxImageTokens {
		return maxImageTokens
	}
	return tokens
}

// estimateTextTokens applies the Latin/CJK character-density heuristic.
func estimateTextTokens(text string) int {
	if text == "" {
		return 0
	}
	ascii, wide := 0, 0
	for _, r := range text {
		if r < 0x80 {
			ascii++
			continue
		}
		wide++
	}
	tokens := float64(ascii)/asciiCharsPerToken + float64(wide)/cjkCharsPerToken
	if tokens < 1 {
		return 1
	}
	return int(math.Ceil(tokens))
}
