package raccoonoauth

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

func TestPrepareRequestRawChatLossless(t *testing.T) {
	raw := []byte(`{"model":"fixture","messages":[{"role":"user","content":"hello"}],"seed":9007199254740993,"vendor_extension":{"x":1},"logprobs":false}`)
	out, err := PrepareRequest("chat", raw)
	if err != nil || !bytes.Equal(raw, out.Body) {
		t.Fatal("raw Chat bytes changed", err)
	}
}
func TestPrepareRequestStatelessPolicy(t *testing.T) {
	for _, conversation := range []string{`"id"`, `{"id":"x"}`, `false`, `0`} {
		_, err := PrepareRequest("responses", []byte(`{"model":"fixture","input":"hello","conversation":`+conversation+`}`))
		if err == nil || !strings.Contains(err.Error(), "conversation") {
			t.Fatal("stateful conversation silently lost")
		}
	}
	out, err := PrepareRequest("responses", []byte(`{"model":"fixture","input":[{"role":"user","content":"turn1"},{"role":"assistant","content":"answer1"},{"role":"user","content":"turn2"}],"conversation":null,"previous_response_id":"old","store":true,"prompt_cache_key":"private-key","metadata":{"user":"private"}}`))
	if err != nil || len(out.Notices) != 4 {
		t.Fatal("stateless policy missing", err)
	}
	var parsed map[string]json.RawMessage
	_ = json.Unmarshal(out.Body, &parsed)
	var messages []any
	_ = json.Unmarshal(parsed["messages"], &messages)
	if len(messages) != 3 {
		t.Fatal("explicit history lost")
	}
	for _, field := range []string{"conversation", "previous_response_id", "store", "prompt_cache_key", "metadata"} {
		if _, ok := parsed[field]; ok {
			t.Fatal("stateful field leaked")
		}
	}
	if strings.Contains(strings.Join(out.Notices, " "), "private") {
		t.Fatal("notice leaked metadata")
	}
}
func TestPrepareRequestProtocolTextAttachments(t *testing.T) {
	cases := map[string]string{
		"chat":      `{"messages":[{"role":"user","content":[{"type":"file","file":{"filename":"f.txt","file_data":"data:text/plain;base64,UEFTUw=="}}]}]}`,
		"responses": `{"input":[{"role":"user","content":[{"type":"input_file","filename":"f.txt","file_data":"data:text/plain;base64,UEFTUw=="}]}]}`,
		"anthropic": `{"messages":[{"role":"user","content":[{"type":"document","source":{"type":"base64","media_type":"text/plain","data":"UEFTUw=="},"title":"f.txt"}]}],"stop_sequences":["STOP"]}`,
	}
	for protocol, raw := range cases {
		t.Run(protocol, func(t *testing.T) {
			out, err := PrepareRequest(protocol, []byte(raw))
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(out.Body), "PASS") || strings.Contains(string(out.Body), "file_data") {
				t.Fatal("inline text not converted")
			}
			if protocol == "anthropic" && !strings.Contains(string(out.Body), `"stop":["STOP"]`) {
				t.Fatal("stop lost")
			}
		})
	}
	for _, bad := range []string{`[]`, `null`, `{`} {
		if _, err := PrepareRequest("chat", []byte(bad)); err == nil {
			t.Fatal("invalid root accepted")
		}
	}
}
