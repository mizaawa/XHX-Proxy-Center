package egressusage

import (
	"bytes"
	"strings"
	"testing"

	"github.com/tidwall/gjson"
)

func TestRouteAllowlist(t *testing.T) {
	for _, x := range []struct {
		method, path string
		p            Protocol
	}{{"POST", "/chat/completions", Chat}, {"POST", "/v1/chat/completions", Chat}, {"POST", "/responses", Responses}, {"POST", "/responses/compact", Responses}, {"GET", "/responses", Responses}, {"POST", "/v1/responses", Responses}, {"POST", "/v1/responses/compact", Responses}, {"GET", "/v1/responses", Responses}, {"POST", "/backend-api/codex/responses", Responses}, {"POST", "/backend-api/codex/responses/compact", Responses}, {"GET", "/backend-api/codex/responses", Responses}, {"POST", "/v1/messages", Messages}, {"POST", "/antigravity/v1/messages", Messages}, {"POST", "/v1beta/models/fake:generateContent", Gemini}, {"POST", "/v1beta/models/fake:streamGenerateContent", Gemini}, {"POST", "/v1beta/models/fake/generateContent", Gemini}, {"POST", "/v1beta/models/fake/streamGenerateContent", Gemini}, {"POST", "/antigravity/v1beta/models/fake:generateContent", Gemini}, {"POST", "/antigravity/v1beta/models/fake:streamGenerateContent", Gemini}, {"POST", "/antigravity/v1beta/models/fake/generateContent", Gemini}, {"POST", "/antigravity/v1beta/models/fake/streamGenerateContent", Gemini}, {"POST", "/responses/input_tokens", None}, {"POST", "/v1/responses/input_tokens", None}, {"POST", "/backend-api/codex/responses/input_tokens", None}, {"POST", "/messages/count_tokens", None}, {"POST", "/v1/messages/count_tokens", None}, {"POST", "/antigravity/v1/messages/count_tokens", None}, {"POST", "/v1beta/models/fake:countTokens", None}, {"POST", "/v1beta/models/fake:embedContent", None}, {"POST", "/v1beta/models/fake:batchGenerateContent", None}, {"POST", "/v1beta/models/fake/countTokens", None}, {"POST", "/v1beta/models/fake/embedContent", None}, {"POST", "/v1beta/models/fake/batchGenerateContent", None}, {"POST", "/antigravity/v1beta/models/fake:countTokens", None}, {"POST", "/antigravity/v1beta/models/fake:embedContent", None}, {"POST", "/antigravity/v1beta/models/fake:batchGenerateContent", None}, {"POST", "/antigravity/v1beta/models/fake/countTokens", None}, {"POST", "/antigravity/v1beta/models/fake/embedContent", None}, {"POST", "/antigravity/v1beta/models/fake/batchGenerateContent", None}, {"GET", "/v1/realtime", None}, {"POST", "/v1/live", None}, {"POST", "/v1/embeddings", None}, {"POST", "/v1/images/generations", None}, {"POST", "/v1/tts", None}, {"GET", "/v1/usage", None}, {"GET", "/v1/sub2api/billing", None}, {"GET", "/api/v1/usage", None}, {"GET", "/v1/models", None}, {"POST", "/v1beta/cachedContents", None}} {
		got, _ := Classify(x.method, x.path)
		if got != x.p {
			t.Errorf("%s %s: got %v want %v", x.method, x.path, got, x.p)
		}
	}
}
func TestDocumentFragmentation(t *testing.T) {
	p := fixed().Sample(true)
	for _, n := range []int{1, 2, 5, 9999} {
		var w bytes.Buffer
		b := NewBody(&w, Gemini, p, false, 1<<20)
		src := `[ {"candidates":[{"parts":[{"text":"}[]"}]}]}, {"usageMetadata":{"promptTokenCount":10000,"candidatesTokenCount":1000}} ]`
		for i := 0; i < len(src); i += n {
			_, err := b.Write([]byte(src[i:min(i+n, len(src))]))
			if err != nil {
				t.Fatal(err)
			}
		}
		if err := b.Finish(); err != nil {
			t.Fatal(err)
		}
		if got := gjson.Get(w.String(), "1.usageMetadata.cachedContentTokenCount").Int(); got != 11070 {
			t.Fatal(w.String())
		}
	}
}
func TestSSEFragmentation(t *testing.T) {
	sample := fixed().Sample(true)
	src := ": ping\r\n\r\nevent: message_start\r\ndata: {\r\ndata: \"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":10000,\"output_tokens\":0}}}\r\n\r\nevent: message_delta\ndata: {\"type\":\"message_delta\",\"usage\":{\"output_tokens\":1000}}\n\ndata: [DONE]\n\n"
	for _, n := range []int{1, 7, 10000} {
		var buf bytes.Buffer
		body := NewBody(&buf, Messages, sample, true, 1<<20)
		for i := 0; i < len(src); i += n {
			if _, err := body.Write([]byte(src[i:min(i+n, len(src))])); err != nil {
				t.Fatal(err)
			}
		}
		if err := body.Finish(); err != nil {
			t.Fatal(err)
		}
		o := buf.String()
		for _, needle := range []string{": ping\r\n\r\n", "event: message_start\r\n", `"cache_read_input_tokens":11070`, `"cache_creation_input_tokens":1107`, `"output_tokens":1230`, "data: [DONE]\n\n"} {
			if !strings.Contains(o, needle) {
				t.Fatalf("missing %q: %s", needle, o)
			}
		}
	}
}
func TestWSPerTurnAndNativePointers(t *testing.T) {
	loads := 0
	turn := Turns{Load: func() Config { loads++; return fixed() }}
	created := []byte(`{"type":"response.created","response":{"usage":null}}`)
	terminal := []byte(`{"type":"response.completed","response":{"usage":{"input_tokens":10000,"output_tokens":1000}}}`)
	for range 2 {
		turn.Rewrite(created)
		turn.Rewrite([]byte(`{"type":"response.output_text.delta","delta":"text"}`))
		if gjson.GetBytes(turn.Rewrite(terminal), "response.usage.input_tokens_details.cached_tokens").Int() != 11070 {
			t.Fatal("missing WS usage")
		}
	}
	if loads != 2 || gjson.GetBytes(terminal, "response.usage.input_tokens").Int() != 10000 {
		t.Fatal("wrong sampling/changed ledger")
	}
}
