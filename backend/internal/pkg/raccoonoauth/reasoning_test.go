package raccoonoauth

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestRaccoonNativeReasoningWire(t *testing.T) {
	const flash = `"model":"sn-deepseek-v4-1-flash-1017"`
	for _, tc := range []struct{ name, protocol, fields, level, mode string }{
		{"absent", "anthropic", ``, "", ""},
		{"explicit max", "anthropic", `,"thinking":{"type":"adaptive"},"output_config":{"effort":"max"}`, "max", ""},
		{"low budget", "anthropic", `,"thinking":{"type":"enabled","budget_tokens":1024}`, "low", ""},
		{"larger budget", "anthropic", `,"thinking":{"type":"enabled","budget_tokens":8192}`, "high", ""},
		{"disabled messages", "anthropic", `,"thinking":{"type":"disabled"}`, "", "disabled"},
		{"disabled responses", "responses", `,"reasoning":{"effort":"none"}`, "", "disabled"},
		{"responses level", "responses", `,"reasoning":{"effort":"ultra"}`, "ultra", ""},
		{"native switch", "chat", `,"thinking":{"type":"enabled"},"extra_body":{"vendor":1}`, "", "enabled"},
		{"level aliases", "chat", `,"reasoningEffort":"MAX","extra_body":{"reasoning_effort":" max "}`, "max", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := `,"messages":[{"role":"user","content":"hello"}]`
			if tc.protocol == "responses" {
				input = `,"input":"hello"`
			}
			req, err := PrepareRequest(tc.protocol, []byte(`{`+flash+input+tc.fields+`}`))
			require.NoError(t, err)
			root := gjson.ParseBytes(req.Body)
			require.Equal(t, tc.level, root.Get("reasoning_effort").Str)
			require.Equal(t, tc.mode, root.Get("extra_body.thinking.type").Str)
			require.False(t, root.Get("reasoningEffort").Exists() || root.Get("thinking").Exists() || root.Get("extra_body.reasoning_effort").Exists())
			if tc.name == "native switch" {
				require.EqualValues(t, 1, root.Get("extra_body.vendor").Int())
			}
		})
	}
	for _, invalid := range []string{`"reasoning_effort":"unknown"`, `"extra_body":false`, `"extra_body":{"reasoning_effort":2}`, `"reasoning_effort":"high","extra_body":{"reasoningEffort":"low"}`, `"reasoning_effort":"none","thinking":{"type":"enabled"}`} {
		_, err := PrepareRequest("chat", []byte(`{`+flash+`,`+invalid+`}`))
		require.Error(t, err)
	}
	const unrelated = `{"model":"other","thinking":false,"reasoningEffort":"custom","seed":9007199254740993}`
	req, err := PrepareRequest("chat", []byte(unrelated))
	require.NoError(t, err)
	require.Equal(t, unrelated, string(req.Body))
}
