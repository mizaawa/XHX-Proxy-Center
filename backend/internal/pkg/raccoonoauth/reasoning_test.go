package raccoonoauth

import (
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
		{"low budget", "anthropic", `,"thinking":{"type":"enabled","budget_tokens":1024}`, "level_2", ""},
		{"larger budget", "anthropic", `,"thinking":{"type":"enabled","budget_tokens":8192}`, "level_4", ""},
		{"disabled messages", "anthropic", `,"thinking":{"type":"disabled"}`, "off", ""},
		{"disabled responses", "responses", `,"reasoning":{"effort":"none"}`, "off", ""},
		{"responses level", "responses", `,"reasoning":{"effort":"ultra"}`, "level_5", ""},
		{"native switch", "chat", `,"thinking":{"type":"enabled"},"extra_body":{"vendor":1}`, "level_3", ""},
		{"level aliases", "chat", `,"reasoningEffort":"MAX","extra_body":{"reasoning_effort":" max "}`, "level_5", ""},
		{"minimal", "chat", `,"reasoning_effort":"minimal"`, "level_1", ""},
		{"low", "chat", `,"reasoning_effort":"low"`, "level_2", ""},
		{"medium", "chat", `,"reasoning_effort":"medium"`, "level_3", ""},
		{"high", "chat", `,"reasoning_effort":"high"`, "level_4", ""},
		{"xhigh", "chat", `,"reasoning_effort":"xhigh"`, "level_5", ""},
		{"native level string", "chat", `,"raccoon_thinking_level":"level_4"`, "level_4", ""},
		{"native level number", "chat", `,"raccoon_thinking_level":2`, "level_2", ""},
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

	// Managed models outside the DeepSeek family share the same native switch.
	const glm = `"model":"sn-glm-5-3"`
	req, err = PrepareRequest("chat", []byte(`{`+glm+`,"reasoning_effort":"high","messages":[{"role":"user","content":"hello"}]}`))
	require.NoError(t, err)
	require.Equal(t, "level_4", gjson.GetBytes(req.Body, "raccoon_thinking_level").Str)

	// Unknown models keep their original bytes, including vendor fields we do
	// not recognize, so a new upstream model cannot be broken by this mapping.
	const unknownLevel = `{"model":"custom-model","raccoon_thinking_level":"level_5","reasoning_effort":"low"}`
	req, err = PrepareRequest("chat", []byte(unknownLevel))
	require.NoError(t, err)
	require.Equal(t, unknownLevel, string(req.Body))
}
