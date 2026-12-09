package apicompat

import (
	"encoding/base64"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

const documentFixture = "data:application/pdf;base64,JVBERi0xLjQ="

func TestResponsesChatDocumentPreservation(t *testing.T) {
	for _, tc := range []struct {
		name, input string
		want        ChatFile
	}{
		{"array", `[{"role":"user","content":[{"type":"input_text","text":"read"},{"type":"input_file","filename":"sample.pdf","file_data":"` + documentFixture + `"}]}]`, ChatFile{Filename: "sample.pdf", FileData: documentFixture}},
		{"object", `[{"role":"user","content":{"type":"input_file","file_data":"` + documentFixture + `"}}]`, ChatFile{FileData: documentFixture}},
		{"top_level", `[{"type":"input_file","file_data":"` + documentFixture + `"}]`, ChatFile{FileData: documentFixture}},
		{"upstream_file_id", `[{"role":"user","content":[{"type":"input_file","file_id":"file_owned_by_upstream"}]}]`, ChatFile{FileID: "file_owned_by_upstream"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ResponsesToChatCompletionsRequest(&ResponsesRequest{Model: "test", Input: json.RawMessage(tc.input)})
			require.NoError(t, err)
			require.Len(t, got.Messages, 1)
			var parts []ChatContentPart
			require.NoError(t, json.Unmarshal(got.Messages[0].Content, &parts))
			last := parts[len(parts)-1]
			require.Equal(t, "file", last.Type)
			require.Equal(t, &tc.want, last.File)
			if tc.name == "array" {
				require.Equal(t, "read", parts[0].Text)
			}
		})
	}
}

func TestResponsesChatDocumentRejectsDroppedInputs(t *testing.T) {
	for _, input := range []string{
		`[{"role":"user","content":[{"type":"input_file"}]}]`,
		`[{"type":"input_file","file_url":"https://example.invalid/private.pdf"}]`,
		`[{"role":"system","content":[{"type":"input_file","file_data":"` + documentFixture + `"}]}]`,
		`[{"role":"system","content":{"type":"input_file","file_data":"` + documentFixture + `"}}]`,
	} {
		_, err := ResponsesToChatCompletionsRequest(&ResponsesRequest{Model: "test", Input: json.RawMessage(input)})
		require.Error(t, err, "must not silently discard document: %s", input)
	}
}

func TestAnthropicChatDocumentPreservation(t *testing.T) {
	for _, tc := range []struct{ name, source, want string }{
		{"pdf", `{"type":"base64","media_type":"application/pdf","data":"JVBERi0xLjQ="}`, documentFixture},
		{"text", `{"type":"text","media_type":"text/plain","data":"fixture 中文"}`, "data:text/plain;base64," + base64.StdEncoding.EncodeToString([]byte("fixture 中文"))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := `{"model":"test","max_tokens":64,"messages":[{"role":"user","content":[{"type":"text","text":"before"},{"type":"document","source":` + tc.source + `},{"type":"text","text":"after"}]}]}`
			var req AnthropicRequest
			require.NoError(t, json.Unmarshal([]byte(raw), &req))
			got, err := AnthropicToChatCompletionsRequest(&req)
			require.NoError(t, err)
			require.Len(t, got.Messages, 1)
			var parts []ChatContentPart
			require.NoError(t, json.Unmarshal(got.Messages[0].Content, &parts))
			require.Len(t, parts, 3)
			require.Equal(t, "before", parts[0].Text)
			require.Equal(t, "file", parts[1].Type)
			require.Equal(t, tc.want, parts[1].File.FileData)
			require.Equal(t, "after", parts[2].Text)
		})
	}
}

func TestAnthropicChatToolResultDocument(t *testing.T) {
	raw := `{"model":"test","messages":[{"role":"assistant","content":[{"type":"tool_use","id":"call_file","name":"read_file","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"call_file","content":[{"type":"text","text":"attached"},{"type":"document","source":{"type":"base64","media_type":"application/pdf","data":"JVBERi0xLjQ="}}]}]}]}`
	var req AnthropicRequest
	require.NoError(t, json.Unmarshal([]byte(raw), &req))
	got, err := AnthropicToChatCompletionsRequest(&req)
	require.NoError(t, err)
	require.Len(t, got.Messages, 3)
	require.Equal(t, "assistant", got.Messages[0].Role)
	require.Equal(t, "tool", got.Messages[1].Role)
	require.Equal(t, "call_file", got.Messages[1].ToolCallID)
	require.Equal(t, "user", got.Messages[2].Role)
	var parts []ChatContentPart
	require.NoError(t, json.Unmarshal(got.Messages[2].Content, &parts))
	require.Equal(t, documentFixture, parts[0].File.FileData)
}

func TestAnthropicChatDocumentRejectsUnsupportedSources(t *testing.T) {
	for _, source := range []string{
		`null`, `{"type":"base64","data":"AA=="}`, `{"type":"base64","media_type":"application/pdf","data":"not base64"}`,
		`{"type":"url","url":"file:///private.pdf"}`, `{"type":"url","url":"https://example.invalid/doc.pdf"}`,
		`{"type":"text","media_type":"application/pdf","data":"not pdf"}`,
	} {
		raw := `{"model":"test","messages":[{"role":"user","content":[{"type":"text","text":"still must error"},{"type":"document","source":` + source + `}]}]}`
		var req AnthropicRequest
		require.NoError(t, json.Unmarshal([]byte(raw), &req))
		_, err := AnthropicToChatCompletionsRequest(&req)
		require.Error(t, err)
	}
}
