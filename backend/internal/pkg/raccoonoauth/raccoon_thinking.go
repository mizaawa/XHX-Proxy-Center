package raccoonoauth

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// RaccoonThinkingLevels is the native gateway vocabulary, ordered from off to
// the highest reasoning level. Display capabilities may expose a subset.
var raccoonThinkingLevels = map[string]int{
	"off":     0,
	"level_1": 1,
	"level_2": 2,
	"level_3": 3,
	"level_4": 4,
	"level_5": 5,
}

// RaccoonThinkingDisplayLevel is one picker choice advertised by the catalog.
type RaccoonThinkingDisplayLevel struct {
	Value string `json:"value"`
	Label string `json:"label"`
}

// RaccoonThinkingCapability mirrors params.raccoon_thinking from the desktop
// model catalog after the same validation rules the official client applies.
type RaccoonThinkingCapability struct {
	Managed       bool                          `json:"managed"`
	Supported     bool                          `json:"supported"`
	CanDisable    bool                          `json:"can_disable"`
	DisplayLevels []RaccoonThinkingDisplayLevel `json:"display_levels"`
	DefaultLevel  string                        `json:"default_level,omitempty"`
}

// RaccoonModelOptions carries per-model catalog capabilities used when preparing
// a native Raccoon Chat request.
type RaccoonModelOptions struct {
	Thinking  *RaccoonThinkingCapability `json:"thinking,omitempty"`
	MaxTokens int64                      `json:"max_tokens,omitempty"`
}

// PrepareOptions optionally overrides capabilities from an account's synced
// catalog snapshot. Nil entries fall back to the built-in 1.3.9 catalog table.
type PrepareOptions struct {
	Models           map[string]RaccoonModelOptions
	DefaultMaxTokens int64
}

const (
	// RaccoonHostedDefaultMaxTokens is box-agent's hosted fallback when the
	// selected model has no catalog max_tokens.
	RaccoonHostedDefaultMaxTokens int64 = 80000
	// RaccoonLightweightMaxTokens caps the hosted lightweight model.
	RaccoonLightweightMaxTokens int64 = 65536
)

// ParseRaccoonThinking validates and normalizes a params.raccoon_thinking value.
// Malformed metadata is rejected just like the desktop normalizer so it can
// never enable unified controls accidentally.
func ParseRaccoonThinking(raw json.RawMessage) (*RaccoonThinkingCapability, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, errors.New("missing raccoon_thinking capability")
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &obj); err != nil || obj == nil {
		return nil, fmt.Errorf("invalid raccoon_thinking capability: expected an object")
	}
	capability := &RaccoonThinkingCapability{Managed: true}
	if v, ok := obj["managed"]; ok {
		if err := json.Unmarshal(v, &capability.Managed); err != nil {
			return nil, fmt.Errorf("invalid raccoon_thinking.managed")
		}
	}
	if v, ok := obj["supported"]; !ok || json.Unmarshal(v, &capability.Supported) != nil {
		return nil, fmt.Errorf("invalid raccoon_thinking.supported")
	}
	if v, ok := obj["can_disable"]; !ok || json.Unmarshal(v, &capability.CanDisable) != nil {
		return nil, fmt.Errorf("invalid raccoon_thinking.can_disable")
	}
	levelsRaw, ok := obj["display_levels"]
	if !ok {
		return nil, fmt.Errorf("invalid raccoon_thinking.display_levels")
	}
	var rawLevels []json.RawMessage
	if err := json.Unmarshal(levelsRaw, &rawLevels); err != nil || rawLevels == nil {
		return nil, fmt.Errorf("invalid raccoon_thinking.display_levels")
	}
	capability.DisplayLevels = make([]RaccoonThinkingDisplayLevel, 0, len(rawLevels))
	for _, item := range rawLevels {
		var level struct {
			Value *string `json:"value"`
			Label *string `json:"label"`
		}
		if err := json.Unmarshal(item, &level); err != nil || level.Value == nil || level.Label == nil {
			return nil, fmt.Errorf("invalid raccoon_thinking.display_levels entry")
		}
		capability.DisplayLevels = append(capability.DisplayLevels, RaccoonThinkingDisplayLevel{
			Value: *level.Value,
			Label: strings.TrimSpace(*level.Label),
		})
	}
	defaultRaw, hasDefault := obj["default_level"]
	var defaultLevel string
	if hasDefault {
		if err := json.Unmarshal(defaultRaw, &defaultLevel); err != nil {
			return nil, fmt.Errorf("invalid raccoon_thinking.default_level")
		}
		capability.DefaultLevel = defaultLevel
	}
	if !capability.Managed {
		if capability.Supported || capability.CanDisable || len(capability.DisplayLevels) > 0 || hasDefault {
			return nil, fmt.Errorf("invalid unmanaged raccoon_thinking capability")
		}
		return capability, nil
	}
	if !capability.Supported {
		if !capability.CanDisable || len(capability.DisplayLevels) > 0 || capability.DefaultLevel != "off" {
			return nil, fmt.Errorf("invalid unsupported raccoon_thinking capability")
		}
		return capability, nil
	}
	previous := 0
	for _, level := range capability.DisplayLevels {
		rank, valid := raccoonThinkingLevels[level.Value]
		if !valid || level.Value == "off" || level.Label == "" {
			return nil, fmt.Errorf("invalid raccoon_thinking display level")
		}
		if rank <= previous {
			return nil, fmt.Errorf("raccoon_thinking display levels must be strictly increasing")
		}
		previous = rank
	}
	if len(capability.DisplayLevels) == 0 ||
		capability.DisplayLevels[0].Value != "level_1" ||
		(len(capability.DisplayLevels) > 1 && capability.DisplayLevels[len(capability.DisplayLevels)-1].Value != "level_5") {
		return nil, fmt.Errorf("invalid raccoon_thinking display level range")
	}
	expectedDefault := "level_1"
	if capability.CanDisable {
		expectedDefault = "off"
	}
	if capability.DefaultLevel != expectedDefault {
		return nil, fmt.Errorf("invalid raccoon_thinking default_level")
	}
	return capability, nil
}

// Clone returns a deep copy safe to store in shared cache metadata.
func (c *RaccoonThinkingCapability) Clone() *RaccoonThinkingCapability {
	if c == nil {
		return nil
	}
	out := *c
	out.DisplayLevels = append([]RaccoonThinkingDisplayLevel(nil), c.DisplayLevels...)
	return &out
}

func levelRank(level string) int {
	rank, ok := raccoonThinkingLevels[level]
	if !ok {
		return -1
	}
	return rank
}

// NextSupportedLevel moves an explicit level up to the nearest advertised choice,
// matching deriveRaccoonThinking. off is preserved only when disabling is allowed.
func (c *RaccoonThinkingCapability) ResolveLevel(level string) string {
	if c == nil || !c.Managed || !c.Supported {
		return ""
	}
	level = strings.ToLower(strings.TrimSpace(level))
	if level == "off" {
		if c.CanDisable {
			return "off"
		}
		return "level_1"
	}
	rank := levelRank(level)
	if rank < 0 {
		return ""
	}
	for _, display := range c.DisplayLevels {
		if displayRank := levelRank(display.Value); displayRank >= rank {
			return display.Value
		}
	}
	return c.DisplayLevels[len(c.DisplayLevels)-1].Value
}

func buildBuiltinCapability(canDisable bool, levels ...string) *RaccoonThinkingCapability {
	labels := map[string]string{
		"level_1": "Minimal",
		"level_2": "Low",
		"level_3": "Medium",
		"level_4": "High",
		"level_5": "Max",
	}
	display := make([]RaccoonThinkingDisplayLevel, 0, len(levels))
	for _, level := range levels {
		display = append(display, RaccoonThinkingDisplayLevel{Value: level, Label: labels[level]})
	}
	defaultLevel := "level_1"
	if canDisable {
		defaultLevel = "off"
	}
	return &RaccoonThinkingCapability{
		Managed:       true,
		Supported:     true,
		CanDisable:    canDisable,
		DisplayLevels: display,
		DefaultLevel:  defaultLevel,
	}
}

func allLevels(canDisable bool) *RaccoonThinkingCapability {
	return buildBuiltinCapability(canDisable, "level_1", "level_2", "level_3", "level_4", "level_5")
}

func threeLevels(canDisable bool) *RaccoonThinkingCapability {
	return buildBuiltinCapability(canDisable, "level_1", "level_3", "level_5")
}

// builtinRaccoonModelOptions mirrors the 1.3.9 live chat catalog so deployments
// that have not run a model sync still get the desktop thinking + max_tokens
// contract for the public model IDs.
var builtinRaccoonModelOptions = map[string]RaccoonModelOptions{
	"sn-sensenova-6-9-flash":      {Thinking: threeLevels(true), MaxTokens: 100000},
	"sn-sensenova-6-8-flash-lite": {Thinking: buildBuiltinCapability(true, "level_1", "level_2", "level_4", "level_5"), MaxTokens: 65536},
	"raccoon-090dd3":              {Thinking: allLevels(false), MaxTokens: 100000},
	"sn-deepseek-v4-1-flash-1214": {Thinking: threeLevels(true), MaxTokens: 100000},
	"sn-deepseek-v4-1-flash-1017": {Thinking: threeLevels(true), MaxTokens: 100000},
	"sn-minimax-m4":               {Thinking: allLevels(false), MaxTokens: 100000},
	"sn-glm-5-3-flash":            {Thinking: threeLevels(false), MaxTokens: 100000},
	"sn-glm-5-4":                  {Thinking: threeLevels(false), MaxTokens: 100000},
	"sn-qwen4-max":                {Thinking: threeLevels(true), MaxTokens: 100000},
	"sn-kimi-k3-2-flash":          {Thinking: threeLevels(false), MaxTokens: 100000},
	"sn-kimi-k3-1-pro":            {Thinking: threeLevels(false), MaxTokens: 100000},
	"raccoon-19b265":              {Thinking: allLevels(false), MaxTokens: 100000},
	"raccoon-405a1c":              {Thinking: allLevels(false), MaxTokens: 100000},
}

// BuiltinRaccoonModelOptions returns a copy of the built-in catalog options for
// a model ID, or false when the model is not part of the 1.3.9 default catalog.
func BuiltinRaccoonModelOptions(model string) (RaccoonModelOptions, bool) {
	entry, ok := builtinRaccoonModelOptions[normalizeModelKey(model)]
	if !ok {
		return RaccoonModelOptions{}, false
	}
	return RaccoonModelOptions{Thinking: entry.Thinking.Clone(), MaxTokens: entry.MaxTokens}, true
}

func normalizeModelKey(model string) string {
	model = strings.ToLower(strings.TrimSpace(model))
	if i := strings.LastIndexByte(model, '/'); i >= 0 {
		model = model[i+1:]
	}
	return model
}
