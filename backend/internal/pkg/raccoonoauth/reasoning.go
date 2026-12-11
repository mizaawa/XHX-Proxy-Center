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

// Normalize only models with a known native wire contract. RawMessage keeps
// unrelated tools, vendor extensions and large integer values lossless.
func normalizeChatReasoning(raw []byte, fields map[string]json.RawMessage) ([]byte, error) {
	if fields["reasoning_effort"] == nil && fields["reasoningEffort"] == nil && fields["thinking"] == nil && fields["extra_body"] == nil {
		return raw, nil
	}
	var model string
	_ = json.Unmarshal(fields["model"], &model)
	model = strings.ToLower(strings.TrimSpace(model[strings.LastIndexByte(model, '/')+1:]))
	named := model == "sn-deepseek-v4-1-flash-1017"
	toggle := strings.HasPrefix(model, "sn-deepseek-") || strings.HasPrefix(model, "deepseek-") || strings.HasPrefix(model, "sn-doubao-") || strings.HasPrefix(model, "doubao-")
	if !named && !toggle {
		return raw, nil
	}

	var extra map[string]json.RawMessage
	if present(fields["extra_body"]) && json.Unmarshal(fields["extra_body"], &extra) != nil {
		return nil, fmt.Errorf("invalid Raccoon extra_body: expected an object")
	}
	if extra == nil {
		extra = make(map[string]json.RawMessage)
	}
	thinking := extra["thinking"]
	if !present(thinking) {
		thinking = fields["thinking"]
	}

	var level string
	collect := func(v json.RawMessage) error {
		if !present(v) {
			return nil
		}
		var s string
		if json.Unmarshal(v, &s) != nil {
			return fmt.Errorf("invalid Raccoon reasoning effort: expected a string")
		}
		s = strings.ToLower(strings.TrimSpace(s))
		switch s {
		case "off", "none":
			s = "off"
		case "minimal", "low", "medium", "high", "xhigh", "max", "ultra":
		default:
			if named {
				return fmt.Errorf("unsupported Raccoon reasoning effort")
			}
		}
		if level != "" && level != s {
			return fmt.Errorf("conflicting Raccoon reasoning effort fields")
		}
		level = s
		return nil
	}
	for _, k := range []string{"reasoning_effort", "reasoningEffort"} {
		if err := collect(fields[k]); err != nil {
			return nil, err
		}
		if named {
			if err := collect(extra[k]); err != nil {
				return nil, err
			}
		}
	}
	var mode struct {
		Type string `json:"type"`
	}
	_ = json.Unmarshal(thinking, &mode)
	if (level == "off" && mode.Type == "enabled") || (level != "" && level != "off" && mode.Type == "disabled") {
		return nil, fmt.Errorf("conflicting Raccoon thinking switch and effort")
	}

	changed, extraChanged := false, false
	if fields["reasoningEffort"] != nil {
		delete(fields, "reasoningEffort")
		changed = true
	}
	if named {
		for _, k := range []string{"reasoning_effort", "reasoningEffort"} {
			if extra[k] != nil {
				delete(extra, k)
				extraChanged = true
			}
		}
	}
	if level == "off" {
		if !present(thinking) {
			thinking = json.RawMessage(`{"type":"disabled"}`)
		}
		delete(fields, "reasoning_effort")
		changed = true
	} else if level != "" {
		value, _ := json.Marshal(level)
		if !bytes.Equal(fields["reasoning_effort"], value) {
			fields["reasoning_effort"] = value
			changed = true
		}
	}
	if present(thinking) {
		if !bytes.Equal(extra["thinking"], thinking) {
			extra["thinking"] = thinking
			extraChanged = true
		}
		if fields["thinking"] != nil {
			delete(fields, "thinking")
			changed = true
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
