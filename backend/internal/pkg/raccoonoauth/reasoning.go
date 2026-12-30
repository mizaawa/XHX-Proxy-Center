package raccoonoauth

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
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

// nativeLevelForEffort maps the OpenAI/Anthropic effort vocabulary onto the
// five levels exposed by the official Raccoon client.
func nativeLevelForEffort(effort string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(effort)) {
	case "off", "none", "disabled", "fast", "level_0", "0":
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

func parseEnableThinking(v json.RawMessage) (bool, bool, error) {
	if !present(v) {
		return false, false, nil
	}
	var enabled bool
	if err := json.Unmarshal(v, &enabled); err != nil {
		return false, false, fmt.Errorf("invalid Raccoon enable_thinking: expected a boolean")
	}
	return enabled, true, nil
}

type thinkingInputs struct {
	level        string
	effort       string // canonical legacy effort: fast/low/medium/high/xhigh/max
	enabled      bool
	disabled     bool
	bareEnabled  bool
	hasExplicit  bool
	hasContainer bool
}

func extraBodyMap(fields map[string]json.RawMessage) map[string]json.RawMessage {
	if !present(fields["extra_body"]) {
		return nil
	}
	var extra map[string]json.RawMessage
	if json.Unmarshal(fields["extra_body"], &extra) != nil {
		return nil
	}
	return extra
}

func parseLegacyEffortString(effort string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(effort)) {
	case "fast", "off", "none", "disabled":
		return "fast", true
	case "minimal", "low", "level_1", "level_2", "1", "2":
		return "low", true
	case "medium", "level_3", "3":
		return "medium", true
	case "high", "level_4", "4":
		return "high", true
	case "xhigh", "level_5", "5":
		return "xhigh", true
	case "max", "ultra":
		return "max", true
	default:
		return "", false
	}
}

func legacyEffortForLevel(level string) string {
	switch level {
	case "off":
		return "fast"
	case "level_1", "level_2":
		return "low"
	case "level_3":
		return "medium"
	case "level_4":
		return "high"
	case "level_5":
		return "max"
	default:
		return ""
	}
}

func collectThinkingInputs(fields map[string]json.RawMessage) (thinkingInputs, error) {
	var in thinkingInputs
	extra := extraBodyMap(fields)
	if present(fields["extra_body"]) && extra == nil {
		return in, fmt.Errorf("invalid Raccoon extra_body: expected an object")
	}
	containers := []map[string]json.RawMessage{fields}
	if extra != nil {
		containers = append(containers, extra)
		in.hasContainer = true
	}
	setLevel := func(level string) error {
		if level == "" {
			return nil
		}
		if in.level != "" && in.level != level {
			return fmt.Errorf("conflicting Raccoon reasoning fields")
		}
		in.level = level
		in.hasExplicit = true
		return nil
	}
	setEffort := func(effort string) error {
		if effort == "" {
			return nil
		}
		if in.effort != "" && in.effort != effort {
			return fmt.Errorf("conflicting Raccoon reasoning fields")
		}
		in.effort = effort
		in.hasExplicit = true
		return nil
	}
	for _, container := range containers {
		level, ok, err := parseNativeThinkingLevel(container["raccoon_thinking_level"])
		if err != nil {
			return in, err
		}
		if ok {
			if err := setLevel(level); err != nil {
				return in, err
			}
		}
		for _, key := range []string{"reasoning_effort", "reasoningEffort"} {
			if !present(container[key]) {
				continue
			}
			var effort string
			if json.Unmarshal(container[key], &effort) != nil {
				return in, fmt.Errorf("invalid Raccoon reasoning effort: expected a string")
			}
			mapped, ok := nativeLevelForEffort(effort)
			if !ok {
				return in, fmt.Errorf("unsupported Raccoon reasoning effort")
			}
			if err := setLevel(mapped); err != nil {
				return in, err
			}
			legacy, ok := parseLegacyEffortString(effort)
			if !ok {
				return in, fmt.Errorf("unsupported Raccoon reasoning effort")
			}
			if err := setEffort(legacy); err != nil {
				return in, err
			}
		}
		spec, err := parseThinkingSpec(container["thinking"])
		if err != nil {
			return in, err
		}
		if spec.enabled {
			in.enabled = true
			in.hasExplicit = true
			if spec.level == "" {
				in.bareEnabled = true
			}
		}
		if spec.disabled {
			in.disabled = true
			in.hasExplicit = true
		}
		if err := setLevel(spec.level); err != nil {
			return in, err
		}
		enabled, ok, err := parseEnableThinking(container["enable_thinking"])
		if err != nil {
			return in, err
		}
		if ok {
			in.hasExplicit = true
			if enabled {
				in.enabled = true
				in.bareEnabled = true
			} else {
				in.disabled = true
			}
			if err := setLevel(map[bool]string{true: "", false: "off"}[enabled]); err != nil {
				return in, err
			}
		}
	}
	if in.level != "" && in.effort == "" {
		in.effort = legacyEffortForLevel(in.level)
	}
	if in.enabled && in.disabled {
		return in, fmt.Errorf("conflicting Raccoon thinking switches")
	}
	active := in.enabled || in.disabled
	if in.disabled && in.level != "" && in.level != "off" {
		return in, fmt.Errorf("conflicting Raccoon thinking switch and effort")
	}
	if in.enabled && in.level == "off" {
		return in, fmt.Errorf("conflicting Raccoon thinking switch and effort")
	}
	if active && in.effort != "" {
		if in.disabled && in.effort != "fast" {
			return in, fmt.Errorf("conflicting Raccoon thinking switch and effort")
		}
		if in.enabled && in.effort == "fast" && !in.bareEnabled {
			return in, fmt.Errorf("conflicting Raccoon thinking switch and effort")
		}
	}
	return in, nil
}

func resolveModelOptions(model string, opts *PrepareOptions) (RaccoonModelOptions, bool) {
	key := normalizeModelKey(model)
	if opts != nil && len(opts.Models) > 0 {
		if entry, ok := opts.Models[key]; ok {
			return RaccoonModelOptions{Thinking: entry.Thinking.Clone(), MaxTokens: entry.MaxTokens}, true
		}
		if entry, ok := opts.Models[strings.ToLower(strings.TrimSpace(model))]; ok {
			return RaccoonModelOptions{Thinking: entry.Thinking.Clone(), MaxTokens: entry.MaxTokens}, true
		}
	}
	return BuiltinRaccoonModelOptions(key)
}

func shouldApplyRaccoonModelContract(model string, opts *PrepareOptions, hasCapability bool) bool {
	if hasCapability {
		return true
	}
	key := normalizeModelKey(model)
	if opts != nil && len(opts.Models) > 0 {
		if _, ok := opts.Models[key]; ok {
			return true
		}
	}
	if _, ok := builtinRaccoonModelOptions[key]; ok {
		return true
	}
	return knownRaccoonModelFamily(key)
}

func isRaccoonPrefixedModel(model string) bool {
	key := normalizeModelKey(model)
	return strings.HasPrefix(key, "sn-") || strings.HasPrefix(key, "raccoon-")
}

var raccoonGenericFallbackCapability = allLevels(true)

func genericLegacyManagedCapability() *RaccoonThinkingCapability {
	return raccoonGenericFallbackCapability.Clone()
}

func knownRaccoonModelFamily(key string) bool {
	for _, prefix := range []string{
		"sn-", "raccoon-",
		"deepseek-", "doubao-", "glm-", "kimi-", "minimax-", "qwen", "sensenova-",
		"gemini-", "gpt-",
	} {
		if strings.HasPrefix(key, prefix) {
			return true
		}
	}
	return false
}

var (
	maxReasoningEffortModelRE = regexp.MustCompile(`(?i)(?:^|/)(?:sn-)?(?:gpt-5\.6(?:-(?:sol|terra|luna))?|gpt-6-(?:astra|sol|luna)|gpt-6\.1-(?:sol|terra)|kimi-k3\.1-pro|glm-5[.-][23]|sensenova-6[.-]8-flash-lite|deepseek-(?:v4-(?:pro|flash)|v4[.-]1-flash|flash))(?:$|[-/:])`)
	gptSolLunaRE              = regexp.MustCompile(`(?i)(?:^|/)gpt-6-(?:sol|luna)(?:$|[-/:])`)
	gpt4RE                    = regexp.MustCompile(`(?i)(?:^|/)gpt-(?:4(?:\.1|o)?|3\.5)(?:$|[-/:])`)
	kimiK3LegacyRE            = regexp.MustCompile(`(?i)(?:^|/)(?:sn-)?kimi-k3(?:$|[-:])`)
	gptAstraFamilyRE          = regexp.MustCompile(`(?i)(?:^|/)gpt-(?:6-astra|6\.1-(?:sol|terra))(?:$|[-/:])`)
)

func isBuiltinSenseNovaPrefix(model string) bool {
	lower := strings.ToLower(strings.TrimSpace(model))
	return strings.HasPrefix(lower, "sensenova-") || strings.HasPrefix(lower, "sn-sensenova-")
}

func isSenseNovaLowDefaultModel(normalized string) bool {
	return normalized == "sensenova-flash-lite-20260727-v39-fp8-step4k-dpov2-mtp"
}

func hasFunctionTool(fields map[string]json.RawMessage) bool {
	raw := fields["tools"]
	if !present(raw) {
		return false
	}
	var tools []struct {
		Type string `json:"type"`
	}
	if json.Unmarshal(raw, &tools) != nil {
		return false
	}
	for _, tool := range tools {
		if tool.Type == "function" {
			return true
		}
	}
	return false
}

func setStringField(fields map[string]json.RawMessage, key, value string) {
	encoded, _ := json.Marshal(value)
	fields[key] = encoded
}

func setReasoningEffort(fields map[string]json.RawMessage, value string) {
	setStringField(fields, "reasoning_effort", value)
}

func deleteKeys(m map[string]json.RawMessage, keys ...string) {
	for _, key := range keys {
		delete(m, key)
	}
}

func applyLegacyThinkingParams(fields map[string]json.RawMessage, model string, thinkingEnabled bool, effortWhenDisabled, residualExtra map[string]json.RawMessage) (map[string]json.RawMessage, bool) {
	normalized := strings.ToLower(strings.TrimSpace(model))
	deepThinkEffort := "high"
	if maxReasoningEffortModelRE.MatchString(normalized) {
		deepThinkEffort = "max"
	}
	extraChanged := false
	// Helper to put leftover vendor keys back in the literal extra_body wrapper.
	restoreExtra := func() {
		if len(residualExtra) > 0 {
			fields["extra_body"], _ = json.Marshal(residualExtra)
		}
	}
	if gptSolLunaRE.MatchString(normalized) && hasFunctionTool(fields) {
		setReasoningEffort(fields, "none")
		restoreExtra()
		return residualExtra, extraChanged
	}
	if kimiK3LegacyRE.MatchString(normalized) {
		if thinkingEnabled {
			setReasoningEffort(fields, "max")
		} else {
			setReasoningEffort(fields, "low")
		}
		restoreExtra()
		return residualExtra, extraChanged
	}
	for _, marker := range []string{"glm-5.3", "glm-5-3"} {
		if strings.Contains(normalized, marker) {
			if thinkingEnabled {
				setReasoningEffort(fields, deepThinkEffort)
			} else {
				setReasoningEffort(fields, "low")
			}
			restoreExtra()
			return residualExtra, extraChanged
		}
	}
	if isBuiltinSenseNovaPrefix(model) {
		if thinkingEnabled {
			setReasoningEffort(fields, deepThinkEffort)
		} else {
			defaultEffort := "none"
			if isSenseNovaLowDefaultModel(normalized) {
				defaultEffort = "low"
			}
			if effortWhenDisabled != nil {
				if v, ok := effortWhenDisabled["reasoning_effort"]; ok {
					var override string
					_ = json.Unmarshal(v, &override)
					if override != "" {
						defaultEffort = override
					}
				}
			}
			setReasoningEffort(fields, defaultEffort)
		}
		restoreExtra()
		return residualExtra, extraChanged
	}
	if strings.Contains(normalized, "deepseek") || strings.Contains(normalized, "doubao") {
		thinkingType := "disabled"
		if thinkingEnabled {
			thinkingType = "enabled"
		}
		body := make(map[string]any, len(residualExtra)+1)
		for key, value := range residualExtra {
			var decoded any
			if json.Unmarshal(value, &decoded) == nil {
				body[key] = decoded
			}
		}
		body["thinking"] = map[string]string{"type": thinkingType}
		fields["extra_body"], _ = json.Marshal(body)
		extraChanged = true
		if thinkingEnabled && deepThinkEffort == "max" {
			setReasoningEffort(fields, "max")
		}
		return nil, extraChanged
	}
	if strings.Contains(normalized, "qwen") {
		fields["enable_thinking"] = json.RawMessage(strconv.FormatBool(thinkingEnabled))
		restoreExtra()
		return residualExtra, extraChanged
	}
	if strings.Contains(normalized, "gemini") {
		if thinkingEnabled {
			setReasoningEffort(fields, "high")
			restoreExtra()
			return residualExtra, extraChanged
		}
		noDisable := false
		for _, marker := range []string{"gemini-2.5-pro", "gemini-3.1-pro"} {
			if strings.Contains(normalized, marker) {
				noDisable = true
				break
			}
		}
		if !noDisable {
			defaultEffort := "none"
			if effortWhenDisabled != nil {
				if v, ok := effortWhenDisabled["reasoning_effort"]; ok {
					var override string
					_ = json.Unmarshal(v, &override)
					if override != "" {
						defaultEffort = override
					}
				}
			}
			setReasoningEffort(fields, defaultEffort)
		}
		restoreExtra()
		return residualExtra, extraChanged
	}
	if thinkingEnabled {
		setReasoningEffort(fields, deepThinkEffort)
	}
	restoreExtra()
	return residualExtra, extraChanged
}

// applyLegacyThinkingParamsForChat mirrors _apply_thinking_params after
// _apply_legacy_thinking_params has populated provider-native fields.
func applyLegacyThinkingParamsForChat(fields map[string]json.RawMessage, model, effort string, thinkingEnabled bool) (map[string]json.RawMessage, error) {
	var extra map[string]json.RawMessage
	if present(fields["extra_body"]) {
		if err := json.Unmarshal(fields["extra_body"], &extra); err != nil {
			return nil, fmt.Errorf("invalid Raccoon extra_body: expected an object")
		}
	}
	// Collect residual vendor keys and strip fields managed below.
	deleteKeys(fields, "reasoning_effort", "reasoningEffort", "thinking", "enable_thinking", "raccoon_thinking_level")
	if extra != nil {
		deleteKeys(extra, "reasoning_effort", "reasoningEffort", "thinking", "enable_thinking", "raccoon_thinking_level")
		delete(fields, "extra_body")
	}
	_ = extra
	residual := map[string]json.RawMessage{}
	if len(extra) > 0 {
		residual = extra
	}
	legacyEnabled := thinkingEnabled && effort != "fast"
	_, _ = applyLegacyThinkingParams(fields, model, legacyEnabled, nil, residual)
	name := strings.ToLower(strings.TrimSpace(model))
	if effort == "low" && thinkingEnabled {
		setReasoningEffort(fields, "low")
		return nil, nil
	}
	if gpt4RE.MatchString(name) {
		delete(fields, "reasoning_effort")
		return nil, nil
	}
	if effort == "" || !thinkingEnabled {
		return nil, nil
	}
	if gptSolLunaRE.MatchString(name) && hasFunctionTool(fields) {
		return nil, nil
	}
	if !thinkingEnabled || effort == "fast" {
		if strings.Contains(name, "kimi-k3") || gptAstraFamilyRE.MatchString(name) {
			setReasoningEffort(fields, "low")
		}
		return nil, nil
	}
	if isBuiltinSenseNovaPrefix(model) {
		setReasoningEffort(fields, effort)
		return nil, nil
	}
	if strings.Contains(name, "qwen") || strings.Contains(name, "doubao") {
		return nil, nil
	}
	if strings.Contains(name, "kimi-k3") {
		if effort == "xhigh" || effort == "max" {
			setReasoningEffort(fields, "max")
		} else {
			setReasoningEffort(fields, "high")
		}
		return nil, nil
	}
	if strings.Contains(name, "deepseek") && maxReasoningEffortModelRE.MatchString(name) {
		if effort == "max" {
			setReasoningEffort(fields, "max")
		} else {
			setReasoningEffort(fields, "high")
		}
		return nil, nil
	}
	for _, marker := range []string{"glm-5.2", "glm-5-2", "glm-5.3", "glm-5-3"} {
		if strings.Contains(name, marker) {
			if effort == "xhigh" || effort == "max" {
				setReasoningEffort(fields, "max")
			} else {
				setReasoningEffort(fields, "high")
			}
			return nil, nil
		}
	}
	if strings.Contains(name, "deepseek") {
		return nil, nil
	}
	if strings.Contains(name, "gemini") {
		if effort == "medium" {
			setReasoningEffort(fields, "medium")
		} else {
			setReasoningEffort(fields, "high")
		}
		return nil, nil
	}
	setReasoningEffort(fields, effort)
	return nil, nil
}

// normalizeThinkingRequest rewrites only explicit thinking controls. Absence
// leaves the upstream default intact, matching desktop behavior when the client
// never chose a preference.
func normalizeThinkingRequest(fields map[string]json.RawMessage, model string, opts *PrepareOptions) error {
	in, err := collectThinkingInputs(fields)
	if err != nil {
		return err
	}
	if !in.hasExplicit {
		return nil
	}
	modelOpts, found := resolveModelOptions(model, opts)
	capability := modelOpts.Thinking
	if capability == nil && !found && isRaccoonPrefixedModel(model) {
		capability = genericLegacyManagedCapability()
	}
	hasCapability := capability != nil && capability.Managed
	if !hasCapability {
		key := normalizeModelKey(model)
		if !found && !knownRaccoonModelFamily(key) {
			return nil
		}
		thinkingEnabled := in.enabled
		if !thinkingEnabled && !in.disabled {
			thinkingEnabled = in.effort != "" && in.effort != "fast"
		}
		_, err := applyLegacyThinkingParamsForChat(fields, model, in.effort, thinkingEnabled)
		return err
	}
	desired := in.level
	if desired == "" && in.disabled {
		desired = "off"
	}
	target := ""
	if desired != "" {
		if !capability.Supported {
			if desired == "off" {
				target = "off"
			}
		} else {
			target = capability.ResolveLevel(desired)
			if target == "" {
				return fmt.Errorf("unsupported Raccoon reasoning effort")
			}
		}
	}
	extra := extraBodyMap(fields)
	if present(fields["extra_body"]) && extra == nil {
		return fmt.Errorf("invalid Raccoon extra_body: expected an object")
	}
	deleteKeys(fields, "reasoning_effort", "reasoningEffort", "thinking", "enable_thinking", "raccoon_thinking_level")
	if extra != nil {
		deleteKeys(extra, "reasoning_effort", "reasoningEffort", "thinking", "enable_thinking", "raccoon_thinking_level")
		if len(extra) == 0 {
			delete(fields, "extra_body")
		} else {
			fields["extra_body"], _ = json.Marshal(extra)
		}
	}
	if target != "" {
		setStringField(fields, "raccoon_thinking_level", target)
	}
	return nil
}

func parsePositiveTokenLimit(raw json.RawMessage) (int64, bool, error) {
	if !present(raw) {
		return 0, false, nil
	}
	trimmed := bytes.TrimSpace(raw)
	if bytes.Equal(trimmed, []byte("null")) {
		return 0, false, nil
	}
	var n int64
	if err := json.Unmarshal(trimmed, &n); err != nil {
		var f float64
		if err2 := json.Unmarshal(trimmed, &f); err2 != nil {
			return 0, true, fmt.Errorf("invalid max_tokens: expected an integer")
		}
		n = int64(f)
	}
	if n <= 0 {
		return 0, true, nil
	}
	return n, true, nil
}

func normalizeMaxTokens(fields map[string]json.RawMessage, model string, opts *PrepareOptions, modelOpts RaccoonModelOptions) error {
	modelKey := normalizeModelKey(model)
	maxTokens, _, err := parsePositiveTokenLimit(fields["max_tokens"])
	if err != nil {
		return err
	}
	maxCompletion, _, err := parsePositiveTokenLimit(fields["max_completion_tokens"])
	if err != nil {
		return err
	}
	chosen := maxTokens
	if chosen == 0 && maxCompletion > 0 {
		chosen = maxCompletion
	}
	if chosen == 0 {
		chosen = modelOpts.MaxTokens
		if chosen <= 0 && opts != nil {
			chosen = opts.DefaultMaxTokens
		}
		if chosen <= 0 {
			chosen = RaccoonHostedDefaultMaxTokens
		}
	}
	if modelKey == "sn-sensenova-6-8-flash-lite" && chosen > RaccoonLightweightMaxTokens {
		chosen = RaccoonLightweightMaxTokens
	}
	encoded := json.RawMessage(strconv.FormatInt(chosen, 10))
	delete(fields, "max_completion_tokens")
	if !present(fields["max_tokens"]) || !bytes.Equal(bytes.TrimSpace(fields["max_tokens"]), encoded) {
		fields["max_tokens"] = encoded
	}
	return nil
}

// normalizeChatRequest applies catalog-driven thinking controls and token limits.
// RawMessage keeps unrelated tools, vendor extensions and large integer values lossless.
func normalizeChatRequest(raw []byte, fields map[string]json.RawMessage, opts *PrepareOptions) ([]byte, error) {
	var model string
	_ = json.Unmarshal(fields["model"], &model)
	if strings.TrimSpace(model) == "" {
		return raw, nil
	}
	modelOpts, found := resolveModelOptions(model, opts)
	hasCapability := found && modelOpts.Thinking != nil && modelOpts.Thinking.Managed
	applyContract := shouldApplyRaccoonModelContract(model, opts, hasCapability)
	changed := false
	if applyContract {
		before := cloneRawMap(fields)
		if err := normalizeThinkingRequest(fields, model, opts); err != nil {
			return nil, err
		}
		if !equalRawMaps(before, fields) {
			changed = true
		}
		beforeMax := cloneRawMap(fields)
		if err := normalizeMaxTokens(fields, model, opts, modelOpts); err != nil {
			return nil, err
		}
		if !equalRawMaps(beforeMax, fields) {
			changed = true
		}
	}
	if !changed {
		return raw, nil
	}
	return json.Marshal(fields)
}

func cloneRawMap(in map[string]json.RawMessage) map[string]json.RawMessage {
	out := make(map[string]json.RawMessage, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func equalRawMaps(a, b map[string]json.RawMessage) bool {
	if len(a) != len(b) {
		return false
	}
	for k, av := range a {
		bv, ok := b[k]
		if !ok || !bytes.Equal(bytes.TrimSpace(av), bytes.TrimSpace(bv)) {
			return false
		}
	}
	return true
}
