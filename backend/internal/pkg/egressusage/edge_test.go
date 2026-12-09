package egressusage

import (
	"bytes"
	"strings"
	"testing"

	"github.com/tidwall/gjson"
)

func TestMixedGeminiAndPartialAnthropic(t *testing.T) {
	p := Projector{Policy: fixed().Sample(true)}
	raw := []byte(`{"usage_metadata":{"promptTokenCount":10000,"candidates_token_count":850,"thoughtsTokenCount":150,"total_token_count":11000,"cached_content_token_count":700,"cacheTokensDetails":[{"token_count":700}],"model_revision":"leave me"}}`)
	got := p.Rewrite(Gemini, raw)
	for k, v := range map[string]int64{"promptTokenCount": 12300, "candidates_token_count": 1046, "thoughtsTokenCount": 184, "total_token_count": 13530, "cached_content_token_count": 11070, "cacheTokensDetails.0.token_count": 11070} {
		if x := gjson.GetBytes(got, "usage_metadata."+k); !x.Exists() || x.Int() != v {
			t.Errorf("%s: got %s, want %d", k, x.Raw, v)
		}
	}
	if gjson.GetBytes(got, "usage_metadata.cacheWriteTokenCount").Exists() {
		t.Fatal("invented a Gemini write counter")
	}
	p.Rewrite(Messages, []byte(`{"type":"message_start","message":{"usage":{"input_tokens":7000,"cache_read_input_tokens":1000,"cache_creation_input_tokens":2000}}}`))
	got = p.Rewrite(Messages, []byte(`{"type":"message_delta","usage":{"cache_read_input_tokens":2000}}`))
	for k, v := range map[string]int64{"input_tokens": 135, "cache_read_input_tokens": 12177, "cache_creation_input_tokens": 1218} {
		if x := gjson.GetBytes(got, "usage."+k); !x.Exists() || x.Int() != v {
			t.Errorf("partial %s: got %s, want %d", k, x.Raw, v)
		}
	}
	got = p.Rewrite(Messages, []byte(`{"type":"message_delta","usage":{"output_tokens":1000}}`))
	if gjson.GetBytes(got, "usage.input_tokens").Exists() {
		t.Fatal("invented input on an output-only event")
	}
	failed := []byte(`{"type":"response.failed","response":{"usage":{"input_tokens":10000}}}`)
	if !bytes.Equal(failed, p.Rewrite(Responses, failed)) {
		t.Fatal("rewrote failed response")
	}
}

// Within budget an output's content size never prevents final usage projection.
// Over budget no prefix containing unsimulated usage may escape during Finish.
func TestLargeFragmentedAndOversize(t *testing.T) {
	raw := `{"choices":[{"message":{"content":"` + strings.Repeat("x", 10000) + `"}}],"usage":{"prompt_tokens":10000}}`
	for _, sse := range []bool{false, true} {
		src := raw
		if sse {
			src = "data: " + raw + "\r\n\r\n"
		}
		for _, limit := range []int{128, len(src) + 1} {
			var w bytes.Buffer
			b := NewBody(&w, Chat, fixed().Sample(true), sse, limit)
			var err error
			for at := 0; at < len(src) && err == nil; at += 64 {
				_, err = b.Write([]byte(src[at:min(at+64, len(src))]))
			}
			if limit == 128 {
				if err == nil || b.Finish() == nil || w.Len() != 0 {
					t.Fatal("oversize frame was silently passed through")
				}
				continue
			}
			if err != nil || b.Finish() != nil || !strings.Contains(w.String(), `"prompt_tokens":12300`) || !strings.Contains(w.String(), strings.Repeat("x", 10000)) {
				t.Fatal("valid large frame changed content or skipped usage")
			}
		}
	}
}

func TestDuplicateCompatibilityEnvelopes(t *testing.T) {
	for _, tc := range []struct {
		proto     Protocol
		raw, a, b string
	}{
		{Gemini, `{"usage_metadata":{"prompt_token_count":10000},"usageMetadata":{"promptTokenCount":10000}}`, "usage_metadata.prompt_token_count", "usageMetadata.promptTokenCount"},
		{Responses, `{"type":"response.completed","usage":{"input_tokens":10000},"response":{"usage":{"input_tokens":10000}}}`, "usage.input_tokens", "response.usage.input_tokens"},
	} {
		p := Projector{Policy: fixed().Sample(true)}
		got := p.Rewrite(tc.proto, []byte(tc.raw))
		for _, k := range []string{tc.a, tc.b} {
			if v := gjson.GetBytes(got, k).Int(); v != 12300 {
				t.Errorf("%s got %d", k, v)
			}
		}
	}
}
