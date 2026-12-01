package kiro

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/google/uuid"

	"kiro-anthropic-proxy/internal/auth"
)

const (
	toolNameMaxLen       = 63
	toolDescMaxChars     = 10000
	thinkingBudgetDef    = 20000
	thinkingBudgetMax    = 24576
	thinkingSigDummy     = "kiro-proxy-thinking-signature"
	interruptedToolText  = "No result was received for this tool call; it was interrupted before it returned."
	placeholderToolDesc  = "Unavailable: this tool appeared earlier in the conversation but is not available now. Do not call it."
	systemPromptOpenTag  = "<client_system_prompt>"
	systemPromptCloseTag = "</client_system_prompt>"
	systemPromptAck      = "Understood. I will follow the client system prompt above."
)

// Inbound Anthropic Messages request types.
type AnthropicRequest struct {
	Model string `json:"model"`
	// MaxTokens is accepted for client compatibility but has no Kiro
	// equivalent; ConvertRequest reports it in IgnoredParams instead of
	// forwarding it.
	MaxTokens     int                `json:"max_tokens"`
	Messages      []AnthropicMessage `json:"messages"`
	Stream        bool               `json:"stream"`
	System        json.RawMessage    `json:"system"`
	Tools         []AnthropicTool    `json:"tools"`
	ToolChoice    json.RawMessage    `json:"tool_choice"`
	Thinking      *AnthropicThinking `json:"thinking"`
	OutputConfig  *OutputConfig      `json:"output_config"`
	Metadata      *AnthropicMetadata `json:"metadata"`
	StopSequences []string           `json:"stop_sequences,omitempty"`
	// Sampling parameters are decoded only so the converter can report them as
	// ignored; Kiro's API has no equivalent controls.
	Temperature *float64 `json:"temperature,omitempty"`
	TopP        *float64 `json:"top_p,omitempty"`
	TopK        *int     `json:"top_k,omitempty"`
}

type AnthropicMessage struct {
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
}

type AnthropicTool struct {
	Type        string          `json:"type,omitempty"`
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	InputSchema json.RawMessage `json:"input_schema,omitempty"`
}

type AnthropicThinking struct {
	Type         string `json:"type"`
	BudgetTokens int    `json:"budget_tokens,omitempty"`
}

func (t *AnthropicThinking) Enabled() bool {
	return t != nil && (t.Type == "enabled" || t.Type == "adaptive")
}

type OutputConfig struct {
	Effort string `json:"effort,omitempty"`
}

type AnthropicMetadata struct {
	UserID string `json:"user_id,omitempty"`
}

// Outbound Kiro generateAssistantResponse request types.
type UpstreamRequest struct {
	ConversationState            ConversationState `json:"conversationState"`
	ProfileARN                   string            `json:"profileArn,omitempty"`
	AdditionalModelRequestFields *AdditionalFields `json:"additionalModelRequestFields,omitempty"`
}

type AdditionalFields struct {
	OutputConfig *EffortField `json:"output_config,omitempty"`
	Reasoning    *EffortField `json:"reasoning,omitempty"`
}

type EffortField struct {
	Effort string `json:"effort"`
}

type ConversationState struct {
	AgentContinuationID string         `json:"agentContinuationId,omitempty"`
	AgentTaskType       string         `json:"agentTaskType,omitempty"`
	ChatTriggerType     string         `json:"chatTriggerType,omitempty"`
	CurrentMessage      CurrentMessage `json:"currentMessage"`
	ConversationID      string         `json:"conversationId"`
	History             []HistoryEntry `json:"history,omitempty"`
}

type CurrentMessage struct {
	UserInputMessage UserInputMessage `json:"userInputMessage"`
}

type UserInputMessage struct {
	UserInputMessageContext *UserInputMessageContext `json:"userInputMessageContext,omitempty"`
	Content                 string                   `json:"content"`
	ModelID                 string                   `json:"modelId"`
	Images                  []UpstreamImage          `json:"images,omitempty"`
	Origin                  string                   `json:"origin,omitempty"`
}

type UserInputMessageContext struct {
	EnvState    EnvState             `json:"envState"`
	ToolResults []UpstreamToolResult `json:"toolResults,omitempty"`
	Tools       []UpstreamTool       `json:"tools,omitempty"`
}

type EnvState struct {
	OperatingSystem         string `json:"operatingSystem"`
	CurrentWorkingDirectory string `json:"currentWorkingDirectory"`
}

type UpstreamImage struct {
	Format string              `json:"format"`
	Source UpstreamImageSource `json:"source"`
}

type UpstreamImageSource struct {
	Bytes string `json:"bytes"`
}

type UpstreamToolResult struct {
	ToolUseID string           `json:"toolUseId"`
	Content   []map[string]any `json:"content"`
	Status    string           `json:"status,omitempty"`
	IsError   bool             `json:"isError,omitempty"`
}

type UpstreamTool struct {
	ToolSpecification ToolSpecification `json:"toolSpecification"`
}

type ToolSpecification struct {
	Name        string      `json:"name"`
	Description string      `json:"description"`
	InputSchema InputSchema `json:"inputSchema"`
}

type InputSchema struct {
	JSON any `json:"json"`
}

type HistoryEntry struct {
	User      *UserInputMessage         `json:"userInputMessage,omitempty"`
	Assistant *AssistantResponseMessage `json:"assistantResponseMessage,omitempty"`
}

type AssistantResponseMessage struct {
	Content          string            `json:"content"`
	ToolUses         []UpstreamToolUse `json:"toolUses,omitempty"`
	ReasoningContent *ReasoningContent `json:"reasoningContent,omitempty"`
}

type UpstreamToolUse struct {
	ToolUseID string `json:"toolUseId"`
	Name      string `json:"name"`
	Input     any    `json:"input"`
}

type ReasoningContent struct {
	ReasoningText   *ReasoningText `json:"reasoningText,omitempty"`
	RedactedContent string         `json:"redactedContent,omitempty"`
}

type ReasoningText struct {
	Text      string `json:"text"`
	Signature string `json:"signature,omitempty"`
}

// ConversionResult is the translated Kiro request plus diagnostics for inbound
// Anthropic fields that Kiro cannot represent. Callers should log the
// diagnostics instead of assuming those fields took effect.
type ConversionResult struct {
	Request         UpstreamRequest
	MappedModel     string
	ToolNameReverse map[string]string // shortened Kiro name -> original Anthropic name
	ThinkingEnabled bool
	EstInputTokens  int
	// StopSequencesUnsupported lists accepted client stop_sequences that were
	// not sent upstream, because Kiro has no custom stop-sequence primitive.
	StopSequencesUnsupported []string
	// IgnoredParams lists unsupported sampling parameters that were present on
	// the request and dropped from the upstream call.
	IgnoredParams []string
	// DroppedImages counts image blocks that could not be forwarded because
	// their media type is outside the png/jpeg/webp/gif whitelist or malformed.
	DroppedImages int
}

// anthropicToolChoice is the decoded form of the Anthropic tool_choice field.
type anthropicToolChoice struct {
	Type string `json:"type"`
	Name string `json:"name"`
}

func parseToolChoice(raw json.RawMessage) (anthropicToolChoice, error) {
	var choice anthropicToolChoice
	if len(bytes.TrimSpace(raw)) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return choice, nil
	}
	if err := json.Unmarshal(raw, &choice); err != nil {
		return choice, fmt.Errorf("invalid tool_choice: %w", err)
	}
	choice.Type = strings.ToLower(strings.TrimSpace(choice.Type))
	return choice, nil
}

func ParseAnthropicRequest(raw []byte) (*AnthropicRequest, error) {
	var req AnthropicRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, fmt.Errorf("invalid Anthropic request JSON: %w", err)
	}
	if strings.TrimSpace(req.Model) == "" {
		return nil, errors.New("model is required")
	}
	if len(req.Messages) == 0 {
		return nil, errors.New("messages must not be empty")
	}
	if req.Thinking != nil {
		if req.Thinking.BudgetTokens <= 0 {
			req.Thinking.BudgetTokens = thinkingBudgetDef
		}
		if req.Thinking.BudgetTokens > thinkingBudgetMax {
			req.Thinking.BudgetTokens = thinkingBudgetMax
		}
	}
	if strings.HasSuffix(strings.ToLower(strings.TrimSpace(req.Model)), "-thinking") && req.Thinking == nil {
		req.Thinking = &AnthropicThinking{Type: "enabled", BudgetTokens: thinkingBudgetDef}
	}
	return &req, nil
}

// ConvertRequest translates an Anthropic Messages request into Kiro's wire format.
func ConvertRequest(req *AnthropicRequest) (*ConversionResult, error) {
	mappedModel := MapModel(req.Model)
	if mappedModel == "" {
		return nil, fmt.Errorf("unsupported model id %q", req.Model)
	}

	nameToKiro := map[string]string{}
	kiroToClient := map[string]string{}
	shortenTool := func(orig string) string {
		if k, ok := nameToKiro[orig]; ok {
			return k
		}
		k := orig
		if len(k) > toolNameMaxLen {
			sum := sha256.Sum256([]byte(orig))
			suffix := "_" + hex.EncodeToString(sum[:4])
			k = k[:toolNameMaxLen-len(suffix)] + suffix
		}
		nameToKiro[orig] = k
		kiroToClient[k] = orig
		return k
	}

	// Build declared tool specifications.
	var kiroTools []UpstreamTool
	declaredTools := map[string]bool{}
	declaredOriginals := map[string]bool{}
	for _, t := range req.Tools {
		if t.Name == "" {
			continue
		}
		// Skip Anthropic server-side tools unsupported by Kiro native tool specs.
		if strings.HasPrefix(t.Type, "web_search") || strings.EqualFold(t.Name, "web_search") {
			continue
		}
		kName := shortenTool(t.Name)
		if declaredTools[kName] {
			continue
		}
		declaredTools[kName] = true
		declaredOriginals[t.Name] = true
		desc := strings.TrimSpace(t.Description)
		if desc == "" {
			desc = "Tool " + t.Name
		}
		if runes := []rune(desc); len(runes) > toolDescMaxChars {
			desc = string(runes[:toolDescMaxChars])
		}
		schema := sanitizeToolSchema(t.InputSchema)
		kiroTools = append(kiroTools, UpstreamTool{
			ToolSpecification: ToolSpecification{
				Name:        kName,
				Description: desc,
				InputSchema: InputSchema{JSON: schema},
			},
		})
	}

	// Kiro has no tool_choice primitive, so any/tool/none are emulated with an
	// explicit system instruction. auto (or an absent value) needs no prompt.
	toolChoice, err := parseToolChoice(req.ToolChoice)
	if err != nil {
		return nil, err
	}
	toolChoicePrompt := ""
	switch toolChoice.Type {
	case "", "auto":
	case "none":
		toolChoicePrompt = "<tool_choice>Do not call any tools on this turn. Reply with plain text only.</tool_choice>"
	case "any":
		toolChoicePrompt = "<tool_choice>Tool use is mandatory on this turn: you must call at least one of the available tools. Do not reply with plain text only.</tool_choice>"
	case "tool":
		if toolChoice.Name == "" {
			return nil, errors.New("tool_choice of type \"tool\" requires a name")
		}
		if !declaredOriginals[toolChoice.Name] {
			return nil, fmt.Errorf("tool_choice references tool %q, which is not present in the tools list", toolChoice.Name)
		}
		toolChoicePrompt = fmt.Sprintf("<tool_choice>Tool use is mandatory on this turn: you must call the tool %q. Do not call any other tool, and do not reply with plain text only.</tool_choice>", nameToKiro[toolChoice.Name])
	default:
		return nil, fmt.Errorf("unsupported tool_choice type %q", toolChoice.Type)
	}

	cwd, err := os.Getwd()
	if err != nil || cwd == "" {
		cwd = "/"
	}
	newUserCtx := func() *UserInputMessageContext {
		return &UserInputMessageContext{
			EnvState: EnvState{OperatingSystem: auth.OSName(), CurrentWorkingDirectory: cwd},
		}
	}

	var history []HistoryEntry

	// Inject system prompt as first history turn so Kiro preserves client instructions.
	sysText := strings.TrimSpace(strings.Join(extractSystemTexts(req.System), "\n\n"))
	thinkingPrompt := buildThinkingPrompt(req, mappedModel)
	if sysText != "" || thinkingPrompt != "" || toolChoicePrompt != "" {
		var parts []string
		if thinkingPrompt != "" {
			parts = append(parts, thinkingPrompt)
		}
		if toolChoicePrompt != "" {
			parts = append(parts, toolChoicePrompt)
		}
		if sysText != "" {
			parts = append(parts, systemPromptOpenTag+"\n"+sysText+"\n"+systemPromptCloseTag)
		}
		history = append(history,
			HistoryEntry{
				User: &UserInputMessage{
					Content: strings.Join(parts, "\n\n"),
					ModelID: mappedModel,
					Origin:  "AI_EDITOR",
				},
			},
			HistoryEntry{
				Assistant: &AssistantResponseMessage{
					Content: systemPromptAck,
				},
			},
		)
	}

	// Normalize alternating user / assistant messages, merging consecutive same-role messages.
	type normMsg struct {
		role        string
		textParts   []string
		images      []UpstreamImage
		toolUses    []UpstreamToolUse
		toolResults []UpstreamToolResult
		reasoning   *ReasoningContent
	}
	var merged []normMsg
	usedHistoryTools := map[string]bool{}
	droppedImages := 0

	for _, m := range req.Messages {
		role := strings.ToLower(strings.TrimSpace(m.Role))
		if role != "user" && role != "assistant" {
			continue
		}
		var cur normMsg
		if len(merged) > 0 && merged[len(merged)-1].role == role {
			cur = merged[len(merged)-1]
			merged = merged[:len(merged)-1]
		} else {
			cur = normMsg{role: role}
		}

		strVal, isStr, blocks := decodeContent(m.Content)
		if isStr {
			if strVal != "" {
				cur.textParts = append(cur.textParts, strVal)
			}
		} else {
			for _, b := range blocks {
				bt, _ := b["type"].(string)
				switch bt {
				case "text":
					if tx, _ := b["text"].(string); tx != "" {
						cur.textParts = append(cur.textParts, tx)
					}
				case "thinking":
					if th, _ := b["thinking"].(string); th != "" {
						sig, _ := b["signature"].(string)
						if sig == thinkingSigDummy {
							sig = ""
						}
						cur.reasoning = &ReasoningContent{
							ReasoningText: &ReasoningText{Text: th, Signature: sig},
						}
					}
				case "redacted_thinking":
					if d, _ := b["data"].(string); d != "" {
						cur.reasoning = &ReasoningContent{RedactedContent: d}
					}
				case "image":
					if img, ok := parseAnthropicImage(b); ok {
						cur.images = append(cur.images, img)
					} else {
						droppedImages++
					}
				case "tool_use":
					id, _ := b["id"].(string)
					name, _ := b["name"].(string)
					if name == "" {
						continue
					}
					if id == "" {
						id = "toolu_" + strings.ReplaceAll(uuid.NewString(), "-", "")
					}
					kName := shortenTool(name)
					usedHistoryTools[kName] = true
					inputObj := b["input"]
					if inputObj == nil {
						inputObj = map[string]any{}
					}
					cur.toolUses = append(cur.toolUses, UpstreamToolUse{
						ToolUseID: id,
						Name:      kName,
						Input:     inputObj,
					})
				case "tool_result":
					id, _ := b["tool_use_id"].(string)
					if id == "" {
						continue
					}
					isErr, _ := b["is_error"].(bool)
					resText, resultImages, dropped := convertToolResultContent(b["content"], len(cur.images))
					cur.images = append(cur.images, resultImages...)
					droppedImages += dropped
					if resText == "" {
						if isErr {
							resText = "Tool returned an error with no details."
						} else {
							resText = "(empty)"
						}
					}
					status := "success"
					if isErr {
						status = "error"
					}
					cur.toolResults = append(cur.toolResults, UpstreamToolResult{
						ToolUseID: id,
						Content:   []map[string]any{{"text": resText}},
						Status:    status,
						IsError:   isErr,
					})
				}
			}
		}
		merged = append(merged, cur)
	}

	if len(merged) == 0 {
		return nil, errors.New("no valid user/assistant messages")
	}

	// Ensure placeholder tools exist for any tool used in history but omitted from current tools.
	for kName := range usedHistoryTools {
		if !declaredTools[kName] {
			declaredTools[kName] = true
			kiroTools = append(kiroTools, UpstreamTool{
				ToolSpecification: ToolSpecification{
					Name:        kName,
					Description: placeholderToolDesc,
					InputSchema: InputSchema{JSON: map[string]any{"type": "object", "properties": map[string]any{}}},
				},
			})
		}
	}

	// Ensure first non-system message is from user.
	if merged[0].role != "user" {
		merged = append([]normMsg{{role: "user", textParts: []string{"Continue."}}}, merged...)
	}
	// Ensure last message is from user (Kiro requires currentMessage to be userInputMessage).
	if merged[len(merged)-1].role != "user" {
		merged = append(merged, normMsg{role: "user", textParts: []string{"Continue."}})
	}

	// Repair orphaned tool_uses (assistant tool_uses whose IDs are missing from next user toolResults).
	for i := 0; i < len(merged)-1; i++ {
		if merged[i].role == "assistant" && len(merged[i].toolUses) > 0 && merged[i+1].role == "user" {
			got := map[string]bool{}
			for _, tr := range merged[i+1].toolResults {
				got[tr.ToolUseID] = true
			}
			for _, tu := range merged[i].toolUses {
				if !got[tu.ToolUseID] {
					merged[i+1].toolResults = append(merged[i+1].toolResults, UpstreamToolResult{
						ToolUseID: tu.ToolUseID,
						Content:   []map[string]any{{"text": interruptedToolText}},
						Status:    "error",
						IsError:   true,
					})
				}
			}
		}
	}

	// Convert all messages except the last into history entries.
	for i := 0; i < len(merged)-1; i++ {
		m := merged[i]
		content := strings.Join(m.textParts, "\n")
		if m.role == "user" {
			if content == "" && len(m.toolResults) == 0 && len(m.images) == 0 {
				content = "Continue."
			}
			uMsg := &UserInputMessage{
				Content: content,
				ModelID: mappedModel,
				Images:  m.images,
				Origin:  "AI_EDITOR",
			}
			if len(m.toolResults) > 0 {
				uCtx := newUserCtx()
				uCtx.ToolResults = m.toolResults
				uMsg.UserInputMessageContext = uCtx
			}
			history = append(history, HistoryEntry{User: uMsg})
		} else {
			if content == "" && len(m.toolUses) == 0 {
				content = " "
			}
			history = append(history, HistoryEntry{
				Assistant: &AssistantResponseMessage{
					Content:          content,
					ToolUses:         m.toolUses,
					ReasoningContent: m.reasoning,
				},
			})
		}
	}

	// Build currentMessage from the last user turn.
	last := merged[len(merged)-1]
	lastContent := strings.Join(last.textParts, "\n")
	if lastContent == "" {
		if len(last.toolResults) > 0 {
			lastContent = "Here are the tool results."
		} else if len(last.images) > 0 {
			lastContent = "Please analyze the attached image(s)."
		} else {
			lastContent = "Continue."
		}
	}
	curCtx := newUserCtx()
	curCtx.ToolResults = last.toolResults
	curCtx.Tools = kiroTools

	upReq := UpstreamRequest{
		ConversationState: ConversationState{
			AgentContinuationID: uuid.NewString(),
			AgentTaskType:       "vibe",
			ChatTriggerType:     "MANUAL",
			ConversationID:      uuid.NewString(),
			History:             history,
			CurrentMessage: CurrentMessage{
				UserInputMessage: UserInputMessage{
					UserInputMessageContext: curCtx,
					Content:                 lastContent,
					ModelID:                 mappedModel,
					Images:                  last.images,
					Origin:                  "AI_EDITOR",
				},
			},
		},
	}

	if extra := buildAdditionalFields(req, mappedModel); extra != nil {
		upReq.AdditionalModelRequestFields = extra
	}

	var ignoredParams []string
	if req.Temperature != nil {
		ignoredParams = append(ignoredParams, "temperature")
	}
	if req.TopP != nil {
		ignoredParams = append(ignoredParams, "top_p")
	}
	if req.TopK != nil {
		ignoredParams = append(ignoredParams, "top_k")
	}
	// Kiro has no max_tokens control, so the value is dropped; report it so the
	// loss is observable instead of silent.
	if req.MaxTokens > 0 {
		ignoredParams = append(ignoredParams, "max_tokens")
	}

	var unsupportedStops []string
	for _, s := range req.StopSequences {
		if s != "" {
			unsupportedStops = append(unsupportedStops, s)
		}
	}

	return &ConversionResult{
		Request:                  upReq,
		MappedModel:              mappedModel,
		ToolNameReverse:          kiroToClient,
		ThinkingEnabled:          req.Thinking.Enabled(),
		EstInputTokens:           EstimateRequestTokens(req),
		StopSequencesUnsupported: unsupportedStops,
		IgnoredParams:            ignoredParams,
		DroppedImages:            droppedImages,
	}, nil
}

// buildAdditionalFields emits the native reasoning controls Kiro accepts for
// mappedModel. Models outside Kiro's native-reasoning whitelist reject the
// field, and thinking.type "disabled" turns reasoning off, so both cases return
// nil instead of risking an upstream 400.
func buildAdditionalFields(req *AnthropicRequest, mappedModel string) *AdditionalFields {
	if req.Thinking != nil && strings.EqualFold(strings.TrimSpace(req.Thinking.Type), "disabled") {
		return nil
	}
	if !SupportsNativeReasoning(mappedModel) {
		return nil
	}
	effort := ""
	reasoningOff := false
	if req.OutputConfig != nil {
		raw := strings.ToLower(strings.TrimSpace(req.OutputConfig.Effort))
		reasoningOff = raw == "none" || raw == "disabled"
		effort = NormalizeEffort(mappedModel, raw)
	}
	if effort == "" && !reasoningOff && req.Thinking.Enabled() && req.Thinking.Type == "adaptive" {
		effort = "high"
	}
	if effort == "" {
		return nil
	}
	if usesReasoningEffortField(mappedModel) {
		return &AdditionalFields{Reasoning: &EffortField{Effort: effort}}
	}
	return &AdditionalFields{OutputConfig: &EffortField{Effort: effort}}
}

func buildThinkingPrompt(req *AnthropicRequest, mappedModel string) string {
	if !req.Thinking.Enabled() {
		return ""
	}
	// Modern Claude 4.6+ / 5.x models support native reasoningContentEvent; still
	// include gentle XML thinking guidance for older models when explicit budget is set.
	if strings.HasPrefix(mappedModel, "claude-opus-4.5") || strings.HasPrefix(mappedModel, "claude-sonnet-4.5") || strings.HasPrefix(mappedModel, "claude-haiku-4.5") {
		return fmt.Sprintf("<thinking_mode>enabled</thinking_mode><max_thinking_length>%d</max_thinking_length>", req.Thinking.BudgetTokens)
	}
	return ""
}

func extractSystemTexts(raw json.RawMessage) []string {
	if len(raw) == 0 {
		return nil
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		if strings.TrimSpace(s) != "" {
			return []string{s}
		}
		return nil
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &blocks) != nil {
		return nil
	}
	var out []string
	for _, b := range blocks {
		// Only text blocks are representable in Kiro's system prompt; other
		// block types (and empty text) are skipped rather than failing the turn.
		if b.Type != "" && b.Type != "text" {
			continue
		}
		if strings.TrimSpace(b.Text) != "" {
			out = append(out, b.Text)
		}
	}
	return out
}

func decodeContent(raw json.RawMessage) (string, bool, []map[string]any) {
	if len(raw) == 0 {
		return "", false, nil
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s, true, nil
	}
	var blocks []map[string]any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if dec.Decode(&blocks) == nil {
		return "", false, blocks
	}
	return "", false, nil
}

// supportedImageFormats is the whitelist of inline image formats Kiro accepts.
var supportedImageFormats = map[string]bool{
	"png":  true,
	"jpeg": true,
	"webp": true,
	"gif":  true,
}

func parseAnthropicImage(b map[string]any) (UpstreamImage, bool) {
	src, ok := b["source"].(map[string]any)
	if !ok {
		return UpstreamImage{}, false
	}
	// Kiro only accepts inline base64 bytes; URL-backed sources cannot be forwarded.
	data, _ := src["data"].(string)
	mediaType, _ := src["media_type"].(string)
	if data == "" {
		return UpstreamImage{}, false
	}
	var format string
	if _, sub, ok := strings.Cut(strings.ToLower(strings.TrimSpace(mediaType)), "/"); ok {
		if sub == "jpg" {
			sub = "jpeg"
		}
		if supportedImageFormats[sub] {
			format = sub
		}
	}
	if format == "" {
		return UpstreamImage{}, false
	}
	return UpstreamImage{
		Format: format,
		Source: UpstreamImageSource{Bytes: data},
	}, true
}

// convertToolResultContent flattens a tool_result content payload for the Kiro
// request. Text blocks are joined; inline images Kiro accepts are returned so the
// caller can attach them to the enclosing userInputMessage, with a numbered
// placeholder left in the text. Images Kiro cannot forward are counted and
// replaced by an explicit placeholder so tool output never degrades to
// "(empty)". priorImages is the number of images already attached to the same
// message, keeping the placeholders' numbering aligned with the Images array.
func convertToolResultContent(content any, priorImages int) (text string, images []UpstreamImage, dropped int) {
	switch v := content.(type) {
	case string:
		return v, nil, 0
	case []any:
		var parts []string
		for _, item := range v {
			block, ok := item.(map[string]any)
			if !ok {
				continue
			}
			if blockType, _ := block["type"].(string); blockType == "image" {
				if img, ok := parseAnthropicImage(block); ok {
					images = append(images, img)
					parts = append(parts, fmt.Sprintf("[image #%d attached to this message]", priorImages+len(images)))
				} else {
					dropped++
					parts = append(parts, "[image omitted: Kiro only accepts inline base64 png, jpeg, webp or gif images]")
				}
				continue
			}
			if t, ok := block["text"].(string); ok && t != "" {
				parts = append(parts, t)
			}
		}
		return strings.Join(parts, "\n"), images, dropped
	case nil:
		return "", nil, 0
	default:
		b, _ := json.Marshal(v)
		return string(b), nil, 0
	}
}

func extractToolResultText(content any) string {
	switch v := content.(type) {
	case string:
		return v
	case []any:
		var parts []string
		for _, item := range v {
			if m, ok := item.(map[string]any); ok {
				if t, ok := m["text"].(string); ok && t != "" {
					parts = append(parts, t)
				}
			}
		}
		return strings.Join(parts, "\n")
	case nil:
		return ""
	default:
		b, _ := json.Marshal(v)
		return string(b)
	}
}

func sanitizeToolSchema(raw json.RawMessage) map[string]any {
	fallback := map[string]any{"type": "object", "properties": map[string]any{}}
	if len(raw) == 0 {
		return fallback
	}
	var obj map[string]any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&obj); err != nil || obj == nil {
		return fallback
	}
	delete(obj, "$schema")
	delete(obj, "additionalProperties")
	if _, ok := obj["type"]; !ok {
		obj["type"] = "object"
	}
	if _, ok := obj["properties"]; !ok {
		obj["properties"] = map[string]any{}
	}
	return obj
}
