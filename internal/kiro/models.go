package kiro

import (
	"strconv"
	"strings"
)

const maxModelIDLen = 256

var claudeFamilies = []string{"sonnet", "opus", "haiku", "fable", "mythos"}

// MapModel normalizes Anthropic-style model IDs (e.g. claude-sonnet-4-6-20260217)
// to Kiro dotted IDs (claude-sonnet-4.6), passing other valid IDs through verbatim.
//
// Unknown-model policy: non-Claude IDs (gpt-*, grok-*, qwen*, auto, ...) are
// passed through unchanged because Kiro owns their catalogs. A malformed
// claude-* ID is also passed through instead of being guessed at, so the
// upstream rejects it as an unknown model rather than the proxy silently
// substituting a different Claude version.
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

// IsClaudeModel reports whether model names a Claude model, i.e. whether it has
// the claude-* shape MapModel rewrites. Non-Claude IDs are passed through
// verbatim (see MapModel) and keep their upstream-owned context limits.
func IsClaudeModel(model string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(model)), "claude-")
}

// usesGPTReasoning reports whether model belongs to the gpt-* family, whose
// "-thinking" suffix is a client hint that MapModel strips from the upstream ID.
func usesGPTReasoning(model string) bool {
	return strings.HasPrefix(model, "gpt-")
}

// gptReasoningIDs are the GPT variants whose schema takes a reasoning.effort
// field rather than output_config.
var gptReasoningIDs = map[string]bool{
	"gpt-5.6-sol":   true,
	"gpt-5.6-terra": true,
	"gpt-5.6-luna":  true,
}

// usesGPTReasoningEffort reports whether model carries effort in reasoning.effort.
func usesGPTReasoningEffort(model string) bool {
	return gptReasoningIDs[strings.ToLower(strings.TrimSpace(model))]
}

// usesReasoningEffortField reports which wire field carries effort. GPT-5.6 and
// Grok 4.7 read reasoning.effort; every other model that supports effort at all
// expects output_config instead.
func usesReasoningEffortField(model string) bool {
	id := strings.ToLower(strings.TrimSpace(model))
	return gptReasoningIDs[id] || id == "grok-4.7"
}

// nativeReasoningException names the Claude models that take a native reasoning
// field even though their ID carries no cross-generation marker.
var nativeReasoningException = map[string]bool{
	"claude-opus-4.6":   true,
	"claude-opus-4.7":   true,
	"claude-opus-4.8":   true,
	"claude-sonnet-4.6": true,
}

// nativeReasoningMarker matches whole model generations: any ID containing one of
// these accepts the field.
var nativeReasoningMarker = []string{
	"fable-5", "mythos-5", "sonnet-5", "opus-5", "haiku-5", "claude-5",
}

// xhighMarker names the generations that accept the xhigh tier outright.
var xhighMarker = []string{"opus-4.7", "opus-4.8", "fable-5", "mythos-5", "claude-5"}

// xhighIneligible is the complement: Claude releases that cap at high.
var xhighIneligible = map[string]bool{
	"claude-opus-4.6":   true,
	"claude-sonnet-4.6": true,
	"claude-opus-4.5":   true,
	"claude-sonnet-4.5": true,
	"claude-haiku-4.5":  true,
}

// matchesAny reports whether s contains at least one of the markers.
func matchesAny(s string, markers []string) bool {
	for _, m := range markers {
		if strings.Contains(s, m) {
			return true
		}
	}
	return false
}

// SupportsNativeReasoning reports whether model accepts a native (non-prompt)
// reasoning effort field upstream. Models outside this set reject
// additionalModelRequestFields, so ConvertRequest omits the field instead of
// failing the whole turn. model may be an Anthropic or an already-mapped Kiro ID;
// it is normalized first.
func SupportsNativeReasoning(model string) bool {
	id := strings.ToLower(MapModel(model))
	if usesReasoningEffortField(id) {
		return true
	}
	return nativeReasoningException[id] || matchesAny(id, nativeReasoningMarker)
}

// supportsXHighEffort reports whether model accepts the xhigh tier. Everything
// is assumed to accept it except the older Claude generations that stop at high.
func supportsXHighEffort(model string) bool {
	id := strings.ToLower(strings.TrimSpace(model))
	if matchesAny(id, xhighMarker) {
		return true
	}
	return !xhighIneligible[id]
}

// NormalizeEffort maps a client-supplied reasoning effort onto the tier model
// accepts. It returns "" when the effort disables reasoning and the upstream
// field must be omitted entirely. Unknown values fall back to "high", and
// "xhigh"/"x-high" degrades to "high" for models without the xhigh tier. model
// may be an Anthropic or an already-mapped Kiro ID; it is normalized first.
func NormalizeEffort(model, effort string) string {
	model = MapModel(model)
	effort = strings.ToLower(strings.TrimSpace(effort))
	switch effort {
	case "":
		return ""
	case "x-high", "x_high":
		effort = "xhigh"
	}
	switch effort {
	case "none", "disabled":
		return ""
	case "low", "medium", "high":
		return effort
	case "xhigh":
		if !supportsXHighEffort(model) {
			return "high"
		}
		return "xhigh"
	case "max":
		if strings.EqualFold(strings.TrimSpace(model), "grok-4.7") {
			return "xhigh"
		}
		return "max"
	default:
		return "high"
	}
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

// ContextWindow returns the effective context window in tokens for model. The
// stream translator multiplies contextUsageEvent's percentage by this value when
// it reports input tokens, so under-sizing the window shrinks both the client's
// context meter and its auto-compaction threshold by the same factor.
//
// Resolution order:
//  1. millionContextModels, the explicit override table (wins for any model);
//  2. Claude generation rules: 5.x and 4.6+ advertise 1_000_000, older Claude
//     IDs keep the 200_000 default;
//  3. non-Claude IDs by name from the same table (gpt-*, grok-*, qwen*, ...);
//  4. 200_000, the window Kiro enforces for models without a larger documented
//     limit.
func ContextWindow(model string) int {
	mapped := MapModel(model)
	if w, ok := millionContextModels[mapped]; ok {
		return w
	}
	if IsClaudeModel(mapped) {
		return claudeContextWindow(mapped)
	}
	return 200_000
}

// claudeContextWindow applies the Claude generation tiers. Kiro advertises the
// 1M window for the 5.x generation and for 4.6 and newer; earlier 4.x and 3.x
// IDs stay at 200_000.
func claudeContextWindow(model string) int {
	major, minor, ok := firstVersionPair(model)
	if !ok {
		return 200_000
	}
	if major >= 5 || (major == 4 && minor >= 6) {
		return 1_000_000
	}
	return 200_000
}

// firstVersionPair extracts the first two numbers from a Claude model ID after
// the claude- prefix. It handles Kiro's dotted form (claude-sonnet-4.6) as well
// as legacy dated forms (claude-3-5-sonnet-20241022), whose first number is the
// major version.
func firstVersionPair(model string) (major, minor int, ok bool) {
	rest, found := strings.CutPrefix(strings.ToLower(strings.TrimSpace(model)), "claude-")
	if !found {
		return 0, 0, false
	}
	nums := make([]int, 0, 2)
	appendNumber := func(part string) bool {
		n, err := strconv.Atoi(part)
		if err != nil || n < 0 {
			return false
		}
		nums = append(nums, n)
		return len(nums) >= 2
	}
	for _, field := range strings.FieldsFunc(rest, func(r rune) bool {
		return (r < '0' || r > '9') && r != '.'
	}) {
		for _, part := range strings.Split(field, ".") {
			if part == "" {
				continue
			}
			if appendNumber(part) {
				return nums[0], nums[1], true
			}
		}
	}
	if len(nums) == 1 {
		return nums[0], 0, true
	}
	return 0, 0, false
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
