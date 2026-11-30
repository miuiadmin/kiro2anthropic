package kiro

import (
	"strings"
)

const maxModelIDLen = 256

var claudeFamilies = []string{"sonnet", "opus", "haiku", "fable", "mythos"}

// MapModel normalizes Anthropic-style model IDs (e.g. claude-sonnet-4-6-20260217)
// to Kiro dotted IDs (claude-sonnet-4.6), passing other valid IDs through verbatim.
func MapModel(model string) string {
	model = strings.TrimSpace(model)
	if model == "" || len(model) > maxModelIDLen {
		return ""
	}
	for _, r := range model {
		if r < 0x20 || r == 0x7f {
			return ""
		}
	}
	lower := strings.ToLower(model)
	if base, ok := strings.CutSuffix(lower, "-thinking"); ok && usesGPTReasoning(base) {
		return base
	}
	if norm := normalizeClaudeModel(model); norm != "" {
		return norm
	}
	return model
}

func usesGPTReasoning(model string) bool {
	return strings.HasPrefix(model, "gpt-")
}

func normalizeClaudeModel(model string) string {
	norm := strings.ToLower(model)
	for {
		stripped := false
		for _, suffix := range []string{"-thinking", "-latest"} {
			if base, ok := strings.CutSuffix(norm, suffix); ok {
				norm, stripped = base, true
			}
		}
		if !stripped {
			break
		}
	}
	// Anthropic model IDs often carry a trailing release date, for example
	// claude-sonnet-4-5-20250929. Strip exactly eight trailing digits so the
	// version pair before the date (4-5) still normalizes to 4.5.
	if idx := strings.LastIndex(norm, "-"); idx >= 0 && len(norm)-idx-1 == 8 && isDigits(norm[idx+1:]) {
		norm = norm[:idx]
	}
	body, ok := strings.CutPrefix(norm, "claude-")
	if !ok {
		return ""
	}
	for _, fam := range claudeFamilies {
		if rest, ok := strings.CutPrefix(body, fam); ok {
			if t, cut := strings.CutPrefix(rest, "-"); cut {
				rest = t
			} else if t, cut := strings.CutPrefix(rest, "."); cut {
				rest = t
			}
			ver := canonicalVersion(strings.Split(rest, "-"))
			if ver == "" {
				return ""
			}
			return "claude-" + fam + "-" + ver
		}
	}
	parts := strings.Split(body, "-")
	for i, part := range parts {
		for _, fam := range claudeFamilies {
			if part == fam && i > 0 && i+1 == len(parts) {
				ver := canonicalVersion(parts[:i])
				if ver != "" {
					return "claude-" + fam + "-" + ver
				}
			}
		}
	}
	return ""
}

func canonicalVersion(parts []string) string {
	if len(parts) == 0 {
		return ""
	}
	first := parts[0]
	if len(parts) == 1 && strings.Contains(first, ".") {
		for _, p := range strings.Split(first, ".") {
			if !isDigits(p) {
				return ""
			}
		}
		return first
	}
	if !isDigits(first) {
		return ""
	}
	if len(parts) == 1 {
		return first
	}
	if len(parts) == 2 && isDigits(parts[1]) {
		return first + "." + parts[1]
	}
	return ""
}

func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

var millionContextModels = map[string]int{
	"auto":              1_000_000,
	"claude-opus-5.5":   1_000_000,
	"claude-sonnet-5.5": 1_000_000,
	"claude-haiku-5.5":  1_000_000,
	"claude-opus-5":     1_000_000,
	"claude-sonnet-5":   1_000_000,
	"claude-opus-4.8":   1_000_000,
	"claude-opus-4.7":   1_000_000,
	"claude-opus-4.6":   1_000_000,
	"claude-sonnet-4.6": 1_000_000,
	"gpt-6.2-astra":     986_000,
	"gpt-6-luna":        986_000,
	"gpt-5.6-sol":       986_000,
	"gpt-5.6-terra":     986_000,
	"gpt-5.6-luna":      986_000,
	"grok-4.7":          500_000,
	"qwen3-coder-next":  256_000,
}

// ContextWindow returns the effective context window in tokens for model.
// Models listed in millionContextModels advertise their explicit limit;
// everything else falls back to 200_000, the standard Claude context window
// that Kiro enforces for models without a larger documented limit.
func ContextWindow(model string) int {
	if w, ok := millionContextModels[MapModel(model)]; ok {
		return w
	}
	return 200_000
}

type ModelCatalogItem struct {
	ModelID        string  `json:"modelId"`
	ModelName      string  `json:"modelName"`
	Description    string  `json:"description,omitempty"`
	RateMultiplier float64 `json:"rateMultiplier,omitempty"`
	TokenLimits    *struct {
		MaxInputTokens  int `json:"maxInputTokens,omitempty"`
		MaxOutputTokens int `json:"maxOutputTokens,omitempty"`
	} `json:"tokenLimits,omitempty"`
}
