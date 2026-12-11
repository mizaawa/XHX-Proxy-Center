package raccoonoauth

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/pkg/apicompat"
)

// MessagesReasoningEffort preserves a client's native level (notably max vs
// xhigh). Unlike the generic OpenAI bridge, absence is not a request for medium.
func MessagesReasoningEffort(req *apicompat.AnthropicRequest) string {
	if req.Thinking != nil && req.Thinking.Type == "disabled" {
		return "none"
	}
	if req.OutputConfig != nil && req.OutputConfig.Effort != "" {
		return req.OutputConfig.Effort
	}
	if req.Thinking == nil || (req.Thinking.Type != "enabled" && req.Thinking.Type != "adaptive") {
		return ""
	}
	switch n := req.Thinking.BudgetTokens; {
	case n <= 0:
		return "medium"
	case n <= 1024:
		return "low"
	case n <= 4096:
		return "medium"
	case n <= 10240:
		return "high"
	case n <= 32768:
		return "xhigh"
	default:
		return "max"
	}
}

func present(v json.RawMessage) bool {
	return len(v) > 0 && !bytes.Equal(bytes.TrimSpace(v), []byte("null"))
}

// Raccoon's native client controls thinking with raccoon_thinking_level. The
// generic OpenAI reasoning_effort/thinking fields are accepted by the endpoint
// but ignored by DeepSeek, so relaying them alone silently disables reasoning.
// Only model families with a verified native contract are rewritten; unknown
// models keep their bytes untouched.
func raccoonManagedThinkingModel(model string) bool {
	for _, prefix := range []string{
		"sn-deepseek-", "deepseek-",
		"sn-doubao-", "doubao-",
		"sn-glm-", "glm-",
		"sn-kimi-", "kimi-",
		"sn-minimax-", "minimax-",
		"sn-qwen", "qwen",
		"sn-sensenova-", "sensenova-",
		"raccoon-",
	} {
		if strings.HasPrefix(model, prefix) {
			return true
		}
	}
	return false
}

// nativeLevelForEffort maps the OpenAI/Anthropic effort vocabulary onto the
// five levels exposed by the official Raccoon client.
func nativeLevelForEffort(effort string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(effort)) {
	case "off", "none", "disabled", "level_0", "0":
		return "off", true
	case "minimal", "level_1", "1":
		return "level_1", true
	case "low", "level_2", "2":
		return "level_2", true
	case "medium", "level_3", "3":
		return "level_3", true
	case "high", "level_4", "4":
		return "level_4", true
	case "xhigh", "max", "ultra", "level_5", "5":
		return "level_5", true
	default:
		return "", false
	}
}

func parseNativeThinkingLevel(v json.RawMessage) (string, bool, error) {
	if !present(v) {
		return "", false, nil
	}
	var s string
	if json.Unmarshal(v, &s) == nil {
		level, ok := nativeLevelForEffort(s)
		if !ok {
			return "", false, fmt.Errorf("unsupported Raccoon thinking level")
		}
		return level, true, nil
	}
	var n int
	if json.Unmarshal(v, &n) == nil && n >= 0 && n <= 5 {
		if n == 0 {
			return "off", true, nil
		}
		return fmt.Sprintf("level_%d", n), true, nil
	}
	return "", false, fmt.Errorf("invalid Raccoon thinking level: expected a string or integer 0-5")
}

type raccoonThinkingSpec struct {
	level    string
	enabled  bool
	disabled bool
}

func parseThinkingSpec(v json.RawMessage) (raccoonThinkingSpec, error) {
	var spec raccoonThinkingSpec
	if !present(v) {
		return spec, nil
	}
	var enabled bool
	if json.Unmarshal(v, &enabled) == nil {
		spec.enabled = enabled
		spec.disabled = !enabled
		if !enabled {
			spec.level = "off"
		}
		return spec, nil
	}
	var mode struct {
		Type         string `json:"type"`
		BudgetTokens int    `json:"budget_tokens"`
	}
	if err := json.Unmarshal(v, &mode); err != nil {
		return spec, fmt.Errorf("invalid Raccoon thinking: expected an object")
	}
	switch strings.ToLower(strings.TrimSpace(mode.Type)) {
	case "disabled", "off":
		spec.disabled = true
		spec.level = "off"
	case "enabled", "adaptive":
		spec.enabled = true
		switch n := mode.BudgetTokens; {
		case n <= 0:
			// A bare switch keeps whichever explicit level the client sent.
		case n <= 1024:
			spec.level = "level_2"
		case n <= 4096:
			spec.level = "level_3"
		case n <= 10240:
			spec.level = "level_4"
		default:
			spec.level = "level_5"
		}
	}
	return spec, nil
}

// Normalize only models with a known native wire contract. RawMessage keeps
// unrelated tools, vendor extensions and large integer values lossless.
func normalizeChatReasoning(raw []byte, fields map[string]json.RawMessage) ([]byte, error) {
	if fields["reasoning_effort"] == nil && fields["reasoningEffort"] == nil && fields["thinking"] == nil && fields["extra_body"] == nil && fields["raccoon_thinking_level"] == nil {
		return raw, nil
	}
	var model string
	_ = json.Unmarshal(fields["model"], &model)
	model = strings.ToLower(strings.TrimSpace(model[strings.LastIndexByte(model, '/')+1:]))
	if !raccoonManagedThinkingModel(model) {
		return raw, nil
	}

	var extra map[string]json.RawMessage
	if present(fields["extra_body"]) && json.Unmarshal(fields["extra_body"], &extra) != nil {
		return nil, fmt.Errorf("invalid Raccoon extra_body: expected an object")
	}
	if extra == nil {
		extra = make(map[string]json.RawMessage)
	}

	var level string
	setLevel := func(v string) error {
		if v == "" {
			return nil
		}
		if level != "" && level != v {
			return fmt.Errorf("conflicting Raccoon reasoning fields")
		}
		level = v
		return nil
	}
	for _, container := range []map[string]json.RawMessage{fields, extra} {
		for _, key := range []string{"raccoon_thinking_level"} {
			v, ok, err := parseNativeThinkingLevel(container[key])
			if err != nil {
				return nil, err
			}
			if ok {
				if err := setLevel(v); err != nil {
					return nil, err
				}
			}
		}
	}

	var enabled, disabled bool
	for _, container := range []map[string]json.RawMessage{fields, extra} {
		for _, key := range []string{"reasoning_effort", "reasoningEffort"} {
			if !present(container[key]) {
				continue
			}
			var effort string
			if json.Unmarshal(container[key], &effort) != nil {
				return nil, fmt.Errorf("invalid Raccoon reasoning effort: expected a string")
			}
			mapped, ok := nativeLevelForEffort(effort)
			if !ok {
				return nil, fmt.Errorf("unsupported Raccoon reasoning effort")
			}
			if err := setLevel(mapped); err != nil {
				return nil, err
			}
		}
		spec, err := parseThinkingSpec(container["thinking"])
		if err != nil {
			return nil, err
		}
		if spec.enabled {
			enabled = true
		}
		if spec.disabled {
			disabled = true
		}
		if err := setLevel(spec.level); err != nil {
			return nil, err
		}
	}
	if enabled && disabled {
		return nil, fmt.Errorf("conflicting Raccoon thinking switches")
	}
	if disabled && level != "off" {
		return nil, fmt.Errorf("conflicting Raccoon thinking switch and effort")
	}
	if enabled && level == "off" {
		return nil, fmt.Errorf("conflicting Raccoon thinking switch and effort")
	}
	if level == "" {
		if enabled {
			level = "level_3"
		} else if disabled {
			level = "off"
		}
	}

	changed, extraChanged := false, false
	if level != "" {
		for _, key := range []string{"reasoning_effort", "reasoningEffort", "thinking"} {
			if fields[key] != nil {
				delete(fields, key)
				changed = true
			}
			if extra[key] != nil {
				delete(extra, key)
				extraChanged = true
			}
		}
		value, _ := json.Marshal(level)
		if !bytes.Equal(fields["raccoon_thinking_level"], value) {
			fields["raccoon_thinking_level"] = value
			changed = true
		}
		if extra["raccoon_thinking_level"] != nil {
			delete(extra, "raccoon_thinking_level")
			extraChanged = true
		}
	}
	if extraChanged {
		var err error
		fields["extra_body"], err = json.Marshal(extra)
		if err != nil {
			return nil, err
		}
	}
	if !changed && !extraChanged {
		return raw, nil
	}
	return json.Marshal(fields)
}
