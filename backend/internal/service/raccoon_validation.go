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

// Role, empty reasoning placeholders, heartbeats and accounting frames are not
// model output. Accept genuine reasoning, refusals and tool-only completions.
func chatMessageHasOutput(message gjson.Result) bool {
	for _, field := range []string{"reasoning_content", "reasoning", "thinking", "reasoning_summary", "refusal"} {
		if value := message.Get(field); value.Type == gjson.String && value.String() != "" {
			return true
		}
	}
	content := message.Get("content")
	if content.Type == gjson.String && content.String() != "" {
		return true
	}
	for _, part := range content.Array() {
		if part.Get("text").String() != "" || part.Get("refusal").String() != "" {
			return true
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
			if visible(part.Get("text")) || visible(part.Get("refusal")) {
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

// normalizeRaccoonThinking bridges the native Chat stream to the reasoning
// field understood by all three client protocols. Only an explicit upstream
// start can supply a one-space reasoning delta; role, headers, usage, and an
// empty reasoning placeholder are not evidence that generation has begun.
func normalizeRaccoonThinking(payload string, beforeFirstOutput bool) string {
	if !strings.Contains(payload, `"thinking"`) && !strings.Contains(payload, `"reasoning"`) &&
		!strings.Contains(payload, `"reasoning_summary"`) && !strings.Contains(payload, `"thinking_start"`) && !strings.Contains(payload, `"reasoning_start"`) {
		return payload
	}
	for i, choice := range gjson.Get(payload, "choices").Array() {
		delta := choice.Get("delta")
		canonical := delta.Get("reasoning_content")
		if !delta.IsObject() || (canonical.Type != gjson.Null && (canonical.Type != gjson.String || canonical.Str != "")) {
			continue
		}
		var text string
		for _, key := range []string{"reasoning", "thinking", "reasoning_summary"} {
			if v := delta.Get(key); v.Type == gjson.String && v.Str != "" {
				text = v.Str
				break
			}
		}
		if text == "" && beforeFirstOutput && choice.Get("finish_reason").String() == "" && !chatMessageHasOutput(delta) {
			kind := delta.Get("type").Str
			if kind == "thinking_start" || kind == "reasoning_start" || delta.Get("thinking").Type == gjson.True {
				text = " " // never inject into answer text or tool arguments
				beforeFirstOutput = false
			}
		}
		if text != "" && gjson.Valid(payload) {
			if fixed, err := sjson.Set(payload, "choices."+strconv.Itoa(i)+".delta.reasoning_content", text); err == nil {
				payload = fixed
			}
		}
	}
	return payload
}

func raccoonHasUsage(u *apicompat.ChatUsage) bool {
	return u != nil && (u.PromptTokens > 0 || u.CompletionTokens > 0 || u.TotalTokens > 0)
}

func hasReportedChatUsage(raw gjson.Result) bool {
	u, ok := openAIUsageFromGJSON(raw)
	return ok && (u.InputTokens > 0 || u.OutputTokens > 0 || u.CacheReadInputTokens > 0 || u.CacheCreationInputTokens > 0)
}

type raccoonToolParts struct {
	id, name string
	args     strings.Builder
}
type raccoonStreamValidator struct {
	tools                                map[[2]int]*raccoonToolParts
	finished                             map[int]bool
	bytes                                int
	sawOutput, sawUsage, explicitNonStop bool
	sawReply, sawVisibleText             bool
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
		apicompat.ChatCompletionsChunk
		Error json.RawMessage `json:"error"`
		Type  string          `json:"type"`
	}
	if json.Unmarshal([]byte(payload), &chunk) != nil || chunk == nil {
		return errors.New("invalid Raccoon stream chunk")
	}
	if (len(chunk.Error) != 0 && string(chunk.Error) != "null") || chunk.Type == "error" {
		return errRawChatErrorEvent
	}
	if v.tools == nil {
		v.tools = make(map[[2]int]*raccoonToolParts)
		v.finished = make(map[int]bool)
	}
	if !v.sawUsage && chunk.Usage != nil {
		v.sawUsage = raccoonHasUsage(chunk.Usage) || hasReportedChatUsage(gjson.Get(payload, "usage"))
	}
	if !v.sawVisibleText {
		text, reply := chatPayloadReply(payload)
		v.sawVisibleText = text
		v.sawReply = v.sawReply || reply
	}
	if !v.sawOutput {
		v.sawOutput = v.sawReply || chatPayloadHasOutput(payload)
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
		return errors.New("received a Raccoon stream with no choices")
	}
	for choice, done := range v.finished {
		if !done {
			return errors.New("incomplete Raccoon stream: missing finish_reason")
		}
		if err := v.validateTools(choice); err != nil {
			return err
		}
	}
	if !v.sawReply && !v.sawUsage && !v.explicitNonStop {
		return errRaccoonEmptyCompletion
	}
	return nil
}
func validateRaccoonJSONResponse(raw []byte) error {
	var response apicompat.ChatCompletionsResponse
	if json.Unmarshal(raw, &response) != nil || len(response.Choices) == 0 {
		return errors.New("invalid Raccoon response")
	}
	if !raccoonHasUsage(response.Usage) && !hasReportedChatUsage(gjson.GetBytes(raw, "usage")) {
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
		for _, call := range choice.Message.ToolCalls {
			if call.ID == "" || call.Function.Name == "" || !raccoonValidToolArguments(call.Function.Arguments) {
				return errRaccoonToolArguments
			}
		}
	}
	return nil
}
