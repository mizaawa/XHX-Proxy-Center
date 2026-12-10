package service

import (
	"encoding/json"
	"errors"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/pkg/apicompat"
	"github.com/tidwall/gjson"
)

var errRaccoonToolArguments = errors.New("invalid or incomplete Raccoon tool arguments")

var errRaccoonEmptyCompletion = errors.New("empty Raccoon completion: no output or token usage")

// Role, empty reasoning placeholders, heartbeats and accounting frames are not
// model output. Accept genuine reasoning, refusals and tool-only completions.
func chatMessageHasOutput(message gjson.Result) bool {
	for _, field := range []string{"reasoning_content", "reasoning", "refusal"} {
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
	return len(message.Get("tool_calls").Array()) != 0 || message.Get("function_call.name").String() != "" || message.Get("function_call.arguments").String() != ""
}

func chatPayloadHasOutput(payload string) bool {
	for _, choice := range gjson.Get(payload, "choices").Array() {
		if chatMessageHasOutput(choice.Get("delta")) {
			return true
		}
	}
	return false
}

func raccoonHasUsage(u *apicompat.ChatUsage) bool {
	return u != nil && (u.PromptTokens > 0 || u.CompletionTokens > 0 || u.TotalTokens > 0)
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
	var chunk apicompat.ChatCompletionsChunk
	var envelope map[string]json.RawMessage
	if json.Unmarshal([]byte(payload), &envelope) != nil || envelope == nil || envelope["error"] != nil || json.Unmarshal([]byte(payload), &chunk) != nil {
		return errors.New("invalid Raccoon stream chunk")
	}
	if v.tools == nil {
		v.tools = make(map[[2]int]*raccoonToolParts)
		v.finished = make(map[int]bool)
	}
	v.sawUsage = v.sawUsage || raccoonHasUsage(chunk.Usage)
	if !v.sawOutput {
		v.sawOutput = chatPayloadHasOutput(payload)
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
	if !v.sawOutput && !v.sawUsage && !v.explicitNonStop {
		return errRaccoonEmptyCompletion
	}
	return nil
}
func validateRaccoonJSONResponse(raw []byte) error {
	var response apicompat.ChatCompletionsResponse
	if json.Unmarshal(raw, &response) != nil || len(response.Choices) == 0 {
		return errors.New("invalid Raccoon response")
	}
	if !raccoonHasUsage(response.Usage) {
		meaningful := false
		for _, choice := range gjson.GetBytes(raw, "choices").Array() {
			reason := choice.Get("finish_reason").String()
			meaningful = meaningful || chatMessageHasOutput(choice.Get("message")) || reason == "content_filter" || reason == "length"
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
