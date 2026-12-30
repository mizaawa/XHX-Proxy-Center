package raccoonoauth

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestRaccoonNativeReasoningWire(t *testing.T) {
	const flash = `"model":"sn-deepseek-v4-1-flash-1017"`
	for _, tc := range []struct {
		name, protocol, fields, level, mode string
	}{
		{"absent", "anthropic", ``, "", ""},
		{"explicit max", "anthropic", `,"thinking":{"type":"adaptive"},"output_config":{"effort":"max"}`, "level_5", ""},
		// A 3-level catalog supports level_1/level_3/level_5; out-of-range levels
		// move to the next advertised choice, matching deriveRaccoonThinking.
		{"low budget", "anthropic", `,"thinking":{"type":"enabled","budget_tokens":1024}`, "level_3", ""},
		{"larger budget", "anthropic", `,"thinking":{"type":"enabled","budget_tokens":8192}`, "level_5", ""},
		{"disabled messages", "anthropic", `,"thinking":{"type":"disabled"}`, "off", ""},
		{"disabled responses", "responses", `,"reasoning":{"effort":"none"}`, "off", ""},
		{"responses level", "responses", `,"reasoning":{"effort":"ultra"}`, "level_5", ""},
		// A bare switch without a selected level sends no native override.
		{"native switch", "chat", `,"thinking":{"type":"enabled"},"extra_body":{"vendor":1}`, "", ""},
		{"level aliases", "chat", `,"reasoningEffort":"MAX","extra_body":{"reasoning_effort":" max "}`, "level_5", ""},
		{"minimal", "chat", `,"reasoning_effort":"minimal"`, "level_1", ""},
		{"low", "chat", `,"reasoning_effort":"low"`, "level_3", ""},
		{"medium", "chat", `,"reasoning_effort":"medium"`, "level_3", ""},
		{"high", "chat", `,"reasoning_effort":"high"`, "level_5", ""},
		{"xhigh", "chat", `,"reasoning_effort":"xhigh"`, "level_5", ""},
		{"native level string", "chat", `,"raccoon_thinking_level":"level_4"`, "level_5", ""},
		{"native level number", "chat", `,"raccoon_thinking_level":2`, "level_3", ""},
		{"native level alias", "chat", `,"raccoon_thinking_level":"MAX"`, "level_5", ""},
		{"native level off", "chat", `,"raccoon_thinking_level":"none"`, "off", ""},
		{"matching native and effort", "chat", `,"raccoon_thinking_level":"level_5","reasoning_effort":"max"`, "level_5", ""},
		{"thinking budget in chat", "chat", `,"thinking":{"type":"enabled","budget_tokens":2048}`, "level_3", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := `,"messages":[{"role":"user","content":"hello"}]`
			if tc.protocol == "responses" {
				input = `,"input":"hello"`
			}
			req, err := PrepareRequest(tc.protocol, []byte(`{`+flash+input+tc.fields+`}`))
			require.NoError(t, err)
			root := gjson.ParseBytes(req.Body)
			require.Equal(t, tc.level, root.Get("raccoon_thinking_level").Str)
			require.Equal(t, tc.mode, root.Get("extra_body.thinking.type").Str)
			require.False(t, root.Get("reasoning_effort").Exists() || root.Get("reasoningEffort").Exists() || root.Get("thinking").Exists() || root.Get("extra_body.reasoning_effort").Exists() || root.Get("extra_body.reasoningEffort").Exists() || root.Get("extra_body.thinking").Exists())
			if tc.name == "native switch" {
				require.EqualValues(t, 1, root.Get("extra_body.vendor").Int())
			}
			if tc.protocol != "responses" {
				require.EqualValues(t, 100000, root.Get("max_tokens").Int())
			}
		})
	}
	for _, invalid := range []string{
		`"reasoning_effort":"unknown"`,
		`"extra_body":false`,
		`"extra_body":{"reasoning_effort":2}`,
		`"reasoning_effort":"high","extra_body":{"reasoningEffort":"low"}`,
		`"reasoning_effort":"none","thinking":{"type":"enabled"}`,
		`"raccoon_thinking_level":"level_9"`,
		`"raccoon_thinking_level":true`,
		`"raccoon_thinking_level":"level_5","reasoning_effort":"low"`,
		`"raccoon_thinking_level":"off","thinking":{"type":"enabled"}`,
	} {
		_, err := PrepareRequest("chat", []byte(`{`+flash+`,`+invalid+`}`))
		require.Error(t, err)
	}

	const unrelated = `{"model":"other","thinking":false,"reasoningEffort":"custom","seed":9007199254740993}`
	req, err := PrepareRequest("chat", []byte(unrelated))
	require.NoError(t, err)
	require.Equal(t, unrelated, string(req.Body))

	// Unknown sn-/raccoon- IDs are hosted aliases and use the generic native switch.
	const glm = `"model":"sn-glm-5-3"`
	req, err = PrepareRequest("chat", []byte(`{`+glm+`,"reasoning_effort":"high","messages":[{"role":"user","content":"hello"}]}`))
	require.NoError(t, err)
	require.Equal(t, "level_4", gjson.GetBytes(req.Body, "raccoon_thinking_level").Str)

	// Unknown non-hosted models keep their original bytes, including vendor fields
	// we do not recognize.
	const unknownLevel = `{"model":"custom-model","raccoon_thinking_level":"level_5","reasoning_effort":"low"}`
	req, err = PrepareRequest("chat", []byte(unknownLevel))
	require.NoError(t, err)
	require.Equal(t, unknownLevel, string(req.Body))
}

func TestRaccoonManagedThinkingUsesCatalogCapabilities(t *testing.T) {
	capability, err := ParseRaccoonThinking(json.RawMessage(`{"managed":true,"supported":true,"can_disable":false,"display_levels":[{"value":"level_1","label":"Minimal"},{"value":"level_2","label":"Low"},{"value":"level_3","label":"Medium"},{"value":"level_4","label":"High"},{"value":"level_5","label":"Max"}],"default_level":"level_1"}`))
	require.NoError(t, err)
	opts := &PrepareOptions{Models: map[string]RaccoonModelOptions{
		"raccoon-090dd3": {Thinking: capability, MaxTokens: 100000},
		"sn-unsupported": {Thinking: &RaccoonThinkingCapability{Managed: true, Supported: false, CanDisable: true, DefaultLevel: "off"}, MaxTokens: 5000},
	}}

	req, err := PrepareRequestWithOptions("chat", []byte(`{"model":"raccoon-090dd3","messages":[{"role":"user","content":"hi"}],"thinking":{"type":"disabled"}}`), opts)
	require.NoError(t, err)
	require.Equal(t, "level_1", gjson.GetBytes(req.Body, "raccoon_thinking_level").Str, "cannot disable models clamp off to level_1")
	require.EqualValues(t, 100000, gjson.GetBytes(req.Body, "max_tokens").Int())

	req, err = PrepareRequestWithOptions("chat", []byte(`{"model":"raccoon-090dd3","messages":[{"role":"user","content":"hi"}],"raccoon_thinking_level":"off"}`), opts)
	require.NoError(t, err)
	require.Equal(t, "level_1", gjson.GetBytes(req.Body, "raccoon_thinking_level").Str)

	req, err = PrepareRequestWithOptions("chat", []byte(`{"model":"raccoon-090dd3","messages":[{"role":"user","content":"hi"}],"reasoning_effort":"high"}`), opts)
	require.NoError(t, err)
	require.Equal(t, "level_4", gjson.GetBytes(req.Body, "raccoon_thinking_level").Str)

	// Unsupported managed models send no level when thinking is enabled and
	// always send off when disabled.
	req, err = PrepareRequestWithOptions("chat", []byte(`{"model":"sn-unsupported","messages":[{"role":"user","content":"hi"}],"reasoning_effort":"high"}`), opts)
	require.NoError(t, err)
	require.False(t, gjson.GetBytes(req.Body, "raccoon_thinking_level").Exists())
	require.False(t, gjson.GetBytes(req.Body, "reasoning_effort").Exists())
	require.EqualValues(t, 5000, gjson.GetBytes(req.Body, "max_tokens").Int())

	req, err = PrepareRequestWithOptions("chat", []byte(`{"model":"sn-unsupported","messages":[{"role":"user","content":"hi"}],"thinking":{"type":"disabled"}}`), opts)
	require.NoError(t, err)
	require.Equal(t, "off", gjson.GetBytes(req.Body, "raccoon_thinking_level").Str)
}

func rawString(t *testing.T, raw json.RawMessage) string {
	t.Helper()
	var value string
	require.NoError(t, json.Unmarshal(raw, &value))
	return value
}

func TestRaccoonUnmanagedLegacyThinkingFields(t *testing.T) {
	capability, err := ParseRaccoonThinking(json.RawMessage(`{"managed":false,"supported":false,"can_disable":false,"display_levels":[]}`))
	require.NoError(t, err)
	opts := &PrepareOptions{Models: map[string]RaccoonModelOptions{
		"deepseek-v4-1-flash-custom":         {Thinking: capability, MaxTokens: 4096},
		"custom-qwen3-max":                   {Thinking: capability, MaxTokens: 4096},
		"custom-sn-kimi-k3-test":             {Thinking: capability, MaxTokens: 4096},
		"custom-glm-5.3-test":                {Thinking: capability, MaxTokens: 4096},
		"custom-sn-sensenova-6-8-flash-lite": {Thinking: capability, MaxTokens: 4096},
		"custom-gemini-2.5-pro":              {Thinking: capability, MaxTokens: 4096},
	}}
	cases := []struct {
		name, model, fields string
		check               func(t *testing.T, fields map[string]json.RawMessage)
	}{
		{
			name: "deepseek enabled max", model: "deepseek-v4-1-flash-custom",
			fields: `,"reasoning_effort":"max"`,
			check: func(t *testing.T, fields map[string]json.RawMessage) {
				require.Equal(t, "enabled", gjson.GetBytes(fields["extra_body"], "thinking.type").Str)
				require.Equal(t, "max", rawString(t, fields["reasoning_effort"]))
				require.Nil(t, fields["thinking"])
				require.Nil(t, fields["raccoon_thinking_level"])
			},
		},
		{
			name: "deepseek disabled", model: "deepseek-v4-1-flash-custom",
			fields: `,"thinking":{"type":"disabled"}`,
			check: func(t *testing.T, fields map[string]json.RawMessage) {
				require.Equal(t, "disabled", gjson.GetBytes(fields["extra_body"], "thinking.type").Str)
			},
		},
		{
			name: "qwen enable", model: "custom-qwen3-max",
			fields: `,"reasoning_effort":"medium"`,
			check: func(t *testing.T, fields map[string]json.RawMessage) {
				require.Equal(t, "true", string(fields["enable_thinking"]))
				require.False(t, gjson.GetBytes(fields["extra_body"], "enable_thinking").Exists())
				require.Nil(t, fields["raccoon_thinking_level"])
			},
		},
		{
			name: "kimi max", model: "custom-sn-kimi-k3-test",
			fields: `,"reasoning_effort":"max"`,
			check: func(t *testing.T, fields map[string]json.RawMessage) {
				require.Equal(t, "max", rawString(t, fields["reasoning_effort"]))
			},
		},
		{
			name: "glm high", model: "custom-glm-5.3-test",
			fields: `,"reasoning_effort":"high"`,
			check: func(t *testing.T, fields map[string]json.RawMessage) {
				require.Equal(t, "high", rawString(t, fields["reasoning_effort"]))
			},
		},
		{
			name: "sensenova lite", model: "custom-sn-sensenova-6-8-flash-lite",
			fields: `,"reasoning_effort":"medium"`,
			check: func(t *testing.T, fields map[string]json.RawMessage) {
				require.Equal(t, "medium", rawString(t, fields["reasoning_effort"]))
			},
		},
		{
			name: "gemini high", model: "custom-gemini-2.5-pro",
			fields: `,"reasoning_effort":"medium"`,
			check: func(t *testing.T, fields map[string]json.RawMessage) {
				require.Equal(t, "medium", rawString(t, fields["reasoning_effort"]))
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			input := `{"model":"` + tc.model + `","messages":[{"role":"user","content":"hi"}]` + tc.fields + `}`
			req, err := PrepareRequestWithOptions("chat", []byte(input), opts)
			require.NoError(t, err)
			var fields map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(req.Body, &fields))
			tc.check(t, fields)
		})
	}
}

func TestRaccoonMaxTokensNormalization(t *testing.T) {
	cases := []struct {
		name, model, fields string
		opts                *PrepareOptions
		want                int64
	}{
		{"catalog default", "sn-deepseek-v4-1-flash-1017", ``, nil, 100000},
		{"lightweight cap", "sn-sensenova-6-8-flash-lite", `,"max_tokens":90000`, nil, 65536},
		{"hosted fallback for legacy alias", "sn-deepseek-v4.1-flash-1014", ``, nil, 80000},
		{"explicit positive preserved", "sn-deepseek-v4-1-flash-1017", `,"max_tokens":17`, nil, 17},
		{"zero becomes default", "sn-deepseek-v4-1-flash-1017", `,"max_tokens":0`, nil, 100000},
		{"negative becomes default", "sn-deepseek-v4-1-flash-1017", `,"max_tokens":-5`, nil, 100000},
		{"completion token moved to max_tokens", "sn-deepseek-v4-1-flash-1017", `,"max_completion_tokens":321`, nil, 321},
		{"responses zero output becomes default", "sn-deepseek-v4-1-flash-1017", `,"max_output_tokens":0`, nil, 100000},
		{"snapshot max tokens override", "raccoon-custom", ``, &PrepareOptions{Models: map[string]RaccoonModelOptions{"raccoon-custom": {MaxTokens: 12345}}}, 12345},
		{"snapshot default max tokens", "sn-unknown", ``, &PrepareOptions{DefaultMaxTokens: 63999, Models: map[string]RaccoonModelOptions{"sn-unknown": {}}}, 63999},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			protocol := "chat"
			input := `{"model":"` + tc.model + `","messages":[{"role":"user","content":"hi"}]` + tc.fields + `}`
			if tc.name == "responses zero output becomes default" {
				protocol = "responses"
				input = `{"model":"` + tc.model + `","input":"hi","max_output_tokens":0}`
			}
			req, err := PrepareRequestWithOptions(protocol, []byte(input), tc.opts)
			require.NoError(t, err)
			root := gjson.ParseBytes(req.Body)
			require.Equal(t, tc.want, root.Get("max_tokens").Int())
			require.False(t, root.Get("max_completion_tokens").Exists())
			require.False(t, root.Get("max_output_tokens").Exists())
		})
	}
}
