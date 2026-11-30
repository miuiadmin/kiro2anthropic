package kiro

import (
	"encoding/json"
	"fmt"
	"io"

	"github.com/aws/aws-sdk-go-v2/aws/protocol/eventstream"
)

// Frame is a single decoded AWS EventStream binary frame returned by Kiro.
type Frame struct {
	MessageType   string
	EventType     string
	ErrorCode     string
	ExceptionType string
	Payload       []byte
}

type FrameReader struct {
	source  io.Reader
	decoder *eventstream.Decoder
	buf     []byte
}

func NewFrameReader(r io.Reader) *FrameReader {
	return &FrameReader{
		source:  r,
		decoder: eventstream.NewDecoder(),
	}
}

func (r *FrameReader) Next() (Frame, error) {
	msg, err := r.decoder.Decode(r.source, r.buf[:0])
	if err != nil {
		return Frame{}, err
	}
	r.buf = msg.Payload[:0]

	header := func(name string) string {
		if h := msg.Headers.Get(name); h != nil {
			return fmt.Sprint(h.Get())
		}
		return ""
	}
	f := Frame{
		MessageType:   header(":message-type"),
		EventType:     header(":event-type"),
		ErrorCode:     header(":error-code"),
		ExceptionType: header(":exception-type"),
		Payload:       append([]byte(nil), msg.Payload...),
	}
	if f.MessageType == "" {
		f.MessageType = "event"
	}
	return f, nil
}

type AssistantResponseEvent struct {
	Content string `json:"content"`
}

type ToolUseEvent struct {
	Name      string `json:"name"`
	ToolUseID string `json:"toolUseId"`
	Input     string `json:"input"`
	Stop      bool   `json:"stop"`
}

type ReasoningContentEvent struct {
	Text            string `json:"text"`
	Signature       string `json:"signature"`
	RedactedContent string `json:"redactedContent"`
}

type ContextUsageEvent struct {
	ContextUsagePercentage float64 `json:"contextUsagePercentage"`
}

type TokenUsage struct {
	UncachedInputTokens   int `json:"uncachedInputTokens"`
	OutputTokens          int `json:"outputTokens"`
	CacheReadInputTokens  int `json:"cacheReadInputTokens"`
	CacheWriteInputTokens int `json:"cacheWriteInputTokens"`
}

type MetadataEvent struct {
	TokenUsage *TokenUsage `json:"tokenUsage"`
	StopReason string      `json:"stopReason"`
}

func decodePayload[T any](f Frame) (T, error) {
	var out T
	if len(f.Payload) == 0 {
		return out, nil
	}
	err := json.Unmarshal(f.Payload, &out)
	return out, err
}
