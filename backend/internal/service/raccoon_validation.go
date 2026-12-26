package service

import (
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/pkg/apicompat"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

var errRaccoonToolArguments = errors.New("invalid or incomplete Raccoon tool arguments")

var errRaccoonEmptyCompletion = fmt.Errorf("empty Raccoon completion: %w", errRawChatEmptyStream)

var raccoonReasoningStringFields = []string{
	"reasoning_content",
	"reasoning",
	"thinking",
	"thought",
	"thinking_content",
	"reasoning_summary",
}

func raccoonReasoningDetailsText(details gjson.Result) string {
	if details.Type == gjson.String {
		return details.Str
	}
	if !details.IsArray() {
		return ""
	}
	var b strings.Builder
	details.ForEach(func(_, item gjson.Result) bool {
		switch {
		case item.Type == gjson.String:
			_, _ = b.WriteString(item.Str)
		case item.IsObject():
			if text := item.Get("text"); text.Type == gjson.String && text.Str != "" {
				_, _ = b.WriteString(text.Str)
			} else if summary := item.Get("summary"); summary.Type == gjson.String && summary.Str != "" {
				_, _ = b.WriteString(summary.Str)
			}
		}
		return true
	})
	return b.String()
}

func chatMessageReasoningText(message gjson.Result) string {
	for _, field := range raccoonReasoningStringFields {
		if value := message.Get(field); value.Type == gjson.String && value.Str != "" {
			return value.Str
		}
	}
	return raccoonReasoningDetailsText(message.Get("reasoning_details"))
}

func chatMessageHasVisibleReasoning(message gjson.Result) bool {
	for _, field := range raccoonReasoningStringFields {
		if value := message.Get(field); value.Type == gjson.String && strings.TrimSpace(value.Str) != "" {
			return true
		}
	}
	return strings.TrimSpace(raccoonReasoningDetailsText(message.Get("reasoning_details"))) != ""
}

// Role, empty reasoning placeholders, heartbeats and accounting frames are not
// model output. Accept genuine reasoning, refusals and tool-only completions.
func chatMessageHasOutput(message gjson.Result) bool {
	if chatMessageReasoningText(message) != "" {
		return true
	}
	if refusal := message.Get("refusal"); refusal.Type == gjson.String && refusal.Str != "" {
		return true
	}
	content := message.Get("content")
	if content.Type == gjson.String && content.Str != "" {
		return true
	}
	if content.IsArray() {
		for _, part := range content.Array() {
			if (part.Get("text").Type == gjson.String && part.Get("text").Str != "") ||
				(part.Get("output_text").Type == gjson.String && part.Get("output_text").Str != "") ||
				(part.Get("refusal").Type == gjson.String && part.Get("refusal").Str != "") {
				return true
			}
		}
	}
	return chatMessageHasNonTextReply(message)
}

func chatMessageHasNonTextReply(message gjson.Result) bool {
	for _, field := range []string{"audio.data", "audio.transcript"} {
		if value := message.Get(field); value.Type == gjson.String && value.Str != "" {
			return true
		}
	}
	for _, tool := range message.Get("tool_calls").Array() {
		if tool.Get("id").String() != "" || tool.Get("function.name").String() != "" || tool.Get("function.arguments").String() != "" {
			return true
		}
	}
	return len(message.Get("images").Array()) > 0 || message.Get("function_call.name").String() != "" || message.Get("function_call.arguments").String() != ""
}

// Visible text is a separate milestone from reasoning, tool calls or an audio delta.
// Until the first non-whitespace text event we must still forward all such frames.
func chatMessageReply(message gjson.Result) (visibleText, reply bool) {
	visible := func(v gjson.Result) bool { return v.Type == gjson.String && strings.TrimSpace(v.Str) != "" }
	content := message.Get("content")
	if visible(content) || visible(message.Get("refusal")) {
		return true, true
	}
	if content.IsArray() {
		for _, part := range content.Array() {
			if visible(part.Get("text")) || visible(part.Get("output_text")) || visible(part.Get("refusal")) {
				return true, true
			}
		}
	}
	return false, chatMessageHasNonTextReply(message)
}

func chatPayloadReply(payload string) (visibleText, reply bool) {
	for _, choice := range gjson.Get(payload, "choices").Array() {
		text, nonempty := chatMessageReply(choice.Get("delta"))
		if text {
			return true, true
		}
		reply = reply || nonempty
	}
	return false, reply
}

func chatPayloadHasOutput(payload string) bool {
	for _, choice := range gjson.Get(payload, "choices").Array() {
		if chatMessageHasOutput(choice.Get("delta")) {
			return true
		}
	}
	return false
}

// A progress notification, whitespace placeholder or usage detail is not a
// model reasoning delta. Share the same predicate for validation and dispatch.
func raccoonPayloadHasReasoning(payload string) bool {
	for _, choice := range gjson.Get(payload, "choices").Array() {
		if chatMessageHasVisibleReasoning(choice.Get("delta")) {
			return true
		}
	}
	return false
}

// Preserve provider reasoning, but do not manufacture a reasoning token for a
// start notification. Its client-visible text marker is emitted separately.
func normalizeRaccoonThinking(payload string) string {
	if !strings.Contains(payload, `"thinking"`) &&
		!strings.Contains(payload, `"reasoning"`) &&
		!strings.Contains(payload, `"thought"`) &&
		!strings.Contains(payload, `"thinking_content"`) &&
		!strings.Contains(payload, `"reasoning_summary"`) &&
		!strings.Contains(payload, `"reasoning_details"`) {
		return payload
	}
	for i, choice := range gjson.Get(payload, "choices").Array() {
		d := choice.Get("delta")
		if !d.IsObject() || d.Get("reasoning_content").Str != "" {
			continue
		}
		text := ""
		for _, key := range []string{"reasoning", "thinking", "thought", "thinking_content", "reasoning_summary"} {
			if v := d.Get(key); v.Type == gjson.String && v.Str != "" {
				text = v.Str
				break
			}
		}
		if text == "" {
			text = raccoonReasoningDetailsText(d.Get("reasoning_details"))
		}
		if text != "" {
			if fixed, e := sjson.Set(payload, "choices."+strconv.Itoa(i)+".delta.reasoning_content", text); e == nil {
				payload = fixed
			}
		}
	}
	return payload
}

type raccoonToolParts struct {
	id, name string
	args     strings.Builder
}
type raccoonStreamValidator struct {
	tools                                     map[[2]int]*raccoonToolParts
	finished                                  map[int]bool
	bytes                                     int
	sawAnyDelta                               bool
	sawOutput, meteredOutput, explicitNonStop bool
	sawReply, sawVisibleText                  bool
}

type raccoonValidatorDelta struct {
	ToolCalls []apicompat.ChatToolCall `json:"tool_calls"`
}

type raccoonValidatorChoice struct {
	Index        int                   `json:"index"`
	Delta        raccoonValidatorDelta `json:"delta"`
	FinishReason *string               `json:"finish_reason"`
}

func raccoonValidToolArguments(raw string) bool {
	if strings.TrimSpace(raw) == "" {
		return true
	}
	var object map[string]json.RawMessage
	return json.Unmarshal([]byte(raw), &object) == nil && object != nil
}
func (v *raccoonStreamValidator) observe(payload string) error {
	if payload == "" {
		return nil
	}
	if payload == "[DONE]" {
		return v.finish()
	}
	var chunk *struct {
		Choices []raccoonValidatorChoice `json:"choices"`
		Usage   json.RawMessage          `json:"usage"`
		Error   json.RawMessage          `json:"error"`
		Type    string                   `json:"type"`
	}
	if json.Unmarshal([]byte(payload), &chunk) != nil || chunk == nil {
		return errors.New("invalid Raccoon stream chunk")
	}
	if (len(chunk.Error) != 0 && string(chunk.Error) != "null") || chunk.Type == "error" || gjson.Get(payload, "code").Int() != 0 {
		return errRawChatErrorEvent
	}
	if v.tools == nil {
		v.tools = make(map[[2]int]*raccoonToolParts)
		v.finished = make(map[int]bool)
	}
	if !v.meteredOutput && len(chunk.Usage) != 0 && string(chunk.Usage) != "null" {
		u, _ := openAIUsageFromGJSON(gjson.Get(payload, "usage"))
		v.meteredOutput = u.OutputTokens > 0
	}
	if !v.sawAnyDelta {
		v.sawAnyDelta = chatPayloadHasOutput(payload)
	}
	if !v.sawVisibleText {
		text, reply := chatPayloadReply(payload)
		v.sawVisibleText = text
		v.sawReply = v.sawReply || reply
	}
	if !v.sawOutput {
		v.sawOutput = v.sawReply || raccoonPayloadHasReasoning(payload)
	}
	for _, choice := range chunk.Choices {
		if _, ok := v.finished[choice.Index]; !ok {
			v.finished[choice.Index] = false
		}
		for _, call := range choice.Delta.ToolCalls {
			if call.Index == nil || *call.Index < 0 {
				return errRaccoonToolArguments
			}
			key := [2]int{choice.Index, *call.Index}
			part := v.tools[key]
			if part == nil {
				part = &raccoonToolParts{}
				v.tools[key] = part
			}
			if call.ID != "" {
				part.id = call.ID
			}
			if call.Function.Name != "" {
				part.name = call.Function.Name
			}
			v.bytes += len(call.Function.Arguments)
			if v.bytes > 4*1024*1024 || len(v.tools) > 128 {
				return errRaccoonToolArguments
			}
			_, _ = part.args.WriteString(call.Function.Arguments)
		}
		if choice.FinishReason != nil && *choice.FinishReason != "" {
			v.finished[choice.Index] = true
			v.explicitNonStop = v.explicitNonStop || *choice.FinishReason == "content_filter" || *choice.FinishReason == "length"
			if err := v.validateTools(choice.Index); err != nil {
				return err
			}
		}
	}
	return nil
}
func (v *raccoonStreamValidator) validateTools(choice int) error {
	for key, part := range v.tools {
		if key[0] == choice && (part.id == "" || part.name == "" || !raccoonValidToolArguments(part.args.String())) {
			return errRaccoonToolArguments
		}
	}
	return nil
}
func (v *raccoonStreamValidator) finish() error {
	if len(v.finished) == 0 {
		return errRaccoonEmptyCompletion
	}
	for choice, done := range v.finished {
		if !done {
			if !v.sawOutput && !v.meteredOutput && len(v.tools) == 0 {
				return errRaccoonEmptyCompletion
			}
			return errors.New("incomplete Raccoon stream: missing finish_reason")
		}
		if err := v.validateTools(choice); err != nil {
			return err
		}
	}
	if !v.sawReply && !v.meteredOutput && !v.explicitNonStop {
		return errRaccoonEmptyCompletion
	}
	return nil
}

func validateRaccoonMeteredJSON(raw []byte, output int) error {
	var response apicompat.ChatCompletionsResponse
	if json.Unmarshal(raw, &response) != nil || gjson.GetBytes(raw, "error").Type != gjson.Null || gjson.GetBytes(raw, "code").Int() != 0 {
		return errors.New("invalid Raccoon response")
	}
	if len(response.Choices) == 0 {
		if output <= 0 && gjson.GetBytes(raw, "choices").IsArray() {
			return errRaccoonEmptyCompletion
		}
		return errors.New("invalid Raccoon response: missing choices")
	}
	if output <= 0 {
		meaningful := false
		for _, choice := range gjson.GetBytes(raw, "choices").Array() {
			reason := choice.Get("finish_reason").String()
			_, reply := chatMessageReply(choice.Get("message"))
			meaningful = meaningful || reply || reason == "content_filter" || reason == "length"
		}
		if !meaningful {
			return errRaccoonEmptyCompletion
		}
	}
	for _, choice := range response.Choices {
		if strings.TrimSpace(choice.FinishReason) == "" {
			return errors.New("incomplete Raccoon response: missing finish_reason")
		}
		for _, call := range choice.Message.ToolCalls {
			if call.ID == "" || call.Function.Name == "" || !raccoonValidToolArguments(call.Function.Arguments) {
				return errRaccoonToolArguments
			}
		}
	}
	return nil
}
