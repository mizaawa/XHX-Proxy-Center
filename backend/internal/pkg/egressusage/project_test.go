package egressusage

import (
	"bytes"
	"testing"

	"github.com/tidwall/gjson"
)

func fixed() Config {
	c := Default()
	c.Enabled = true
	c.ReadMin = 90
	c.ReadMax = 90
	c.WriteMin = 90
	c.WriteMax = 90
	c.ScaleEnabled = true
	c.ScalePercent = 123
	return c
}
func TestWireEnvelopes(t *testing.T) {
	cases := []struct {
		p      Protocol
		body   string
		fields map[string]int64
	}{
		{Chat, `{"choices":[{"message":{"content":"text","usage":{"prompt_tokens":77}}}],"usage":{"prompt_tokens":10000,"completion_tokens":1000,"total_tokens":11000,"prompt_cache_hit_tokens":10,"prompt_cache_miss_tokens":9990}}`, map[string]int64{"usage.prompt_tokens_details.cached_tokens": 11070, "usage.prompt_tokens_details.cache_write_tokens": 1107, "usage.prompt_tokens": 12300, "usage.completion_tokens": 1230, "usage.total_tokens": 13530, "usage.prompt_cache_hit_tokens": 11070, "usage.prompt_cache_miss_tokens": 1230, "choices.0.message.usage.prompt_tokens": 77}},
		{Responses, `{"type":"response.completed","response":{"usage":{"input_tokens":10000,"output_tokens":1000,"total_tokens":11000}}}`, map[string]int64{"response.usage.input_tokens": 12300, "response.usage.input_tokens_details.cached_tokens": 11070, "response.usage.input_tokens_details.cache_write_tokens": 1107, "response.usage.total_tokens": 13530}},
		{Messages, `{"type":"message_start","message":{"usage":{"input_tokens":7000,"cache_creation_input_tokens":2000,"cache_read_input_tokens":1000,"output_tokens":1000,"cache_creation":{"ephemeral_5m_input_tokens":2000,"ephemeral_1h_input_tokens":0}}}}`, map[string]int64{"message.usage.input_tokens": 123, "message.usage.cache_creation_input_tokens": 1107, "message.usage.cache_read_input_tokens": 11070, "message.usage.cache_creation.ephemeral_5m_input_tokens": 1107, "message.usage.output_tokens": 1230}},
		{Gemini, `{"usageMetadata":{"promptTokenCount":10000,"candidatesTokenCount":850,"thoughtsTokenCount":150,"totalTokenCount":11000,"cachedContentTokenCount":2000,"cacheTokensDetails":[{"modality":"TEXT","tokenCount":2000}]}}`, map[string]int64{"usageMetadata.promptTokenCount": 12300, "usageMetadata.cachedContentTokenCount": 11070, "usageMetadata.cacheTokensDetails.0.tokenCount": 11070, "usageMetadata.candidatesTokenCount": 1046, "usageMetadata.thoughtsTokenCount": 184, "usageMetadata.totalTokenCount": 13530}},
	}
	for _, c := range cases {
		a := []byte(c.body)
		p := Projector{Policy: fixed().Sample(true)}
		b := p.Rewrite(c.p, a)
		if string(a) != c.body {
			t.Fatal("source was modified")
		}
		for k, v := range c.fields {
			x := gjson.GetBytes(b, k)
			if !x.Exists() || x.Int() != v {
				t.Errorf("%s: got %s, want %d (%s)", k, x.Raw, v, b)
			}
		}
	}
}
func TestOffNoUsageNestedContentAndErrors(t *testing.T) {
	for _, c := range []Config{Default(), fixed()} {
		for _, proto := range []Protocol{Chat, Responses, Messages, Gemini} {
			p := Projector{Policy: c.Sample(false)}
			for _, body := range []string{`{"choices":[{"usage":{"prompt_tokens":80}}]}`, `{"usage":null}`, `{"type":"error","error":{"usage":{"input_tokens":80}}}`, `[DONE]`, `: ping`} {
				if b := p.Rewrite(proto, []byte(body)); string(b) != body {
					t.Errorf("changed %s to %s", body, b)
				}
			}
		}
	}
}
func TestIndependentMissAndScale(t *testing.T) {
	c := Default()
	c.MissEnabled = true
	c.MissPercent = 100
	c.ScaleEnabled = true
	c.ScalePercent = 200
	p := Projector{Policy: c.Sample(true)}
	raw := []byte(`{"usage":{"input_tokens":3,"cache_read_input_tokens":5,"cache_creation_input_tokens":2,"output_tokens":1}}`)
	out := p.Rewrite(Messages, raw)
	if gjson.GetBytes(out, "usage.input_tokens").Int() != 20 || gjson.GetBytes(out, "usage.cache_read_input_tokens").Int() != 0 {
		t.Fatal(string(out))
	}
	c = fixed()
	c.SyncMiss = true
	if !c.Sample(false).miss || c.Sample(true).miss {
		t.Fatal("incorrect sync vs stream rule")
	}
	if !bytes.Equal((&Projector{Policy: Default().Sample(true)}).Rewrite(Messages, raw), raw) {
		t.Fatal("disabled modified output")
	}
}

func TestScaleNeverZeroesPositiveSmallOutput(t *testing.T) {
	c := Default()
	c.ScaleEnabled = true
	c.ScalePercent = 1
	p := Projector{Policy: c.Sample(false)}
	out := p.Rewrite(Chat, []byte(`{"usage":{"prompt_tokens":10,"completion_tokens":4,"total_tokens":14}}`))
	if gjson.GetBytes(out, "usage.completion_tokens").Int() != 1 {
		t.Fatalf("positive output must not scale to zero: %s", out)
	}
	if gjson.GetBytes(out, "usage.prompt_tokens").Int() != 1 {
		t.Fatalf("positive prompt must not scale to zero: %s", out)
	}
}

func TestResponsesCacheWriteTTLDetailsFollowProjection(t *testing.T) {
	c := Default()
	c.Enabled = true
	c.ReadMin, c.ReadMax = 90, 90
	c.WriteMin, c.WriteMax = 90, 90
	p := Projector{Policy: c.Sample(true)}
	raw := []byte(`{"type":"response.completed","response":{"usage":{"input_tokens":10000,"output_tokens":20,"total_tokens":10020,"input_tokens_details":{"cache_write_tokens":500,"cache_write_tokens_details":{"ttl_30m_tokens":400,"ttl_12h_tokens":100}}}}}`)
	out := p.Rewrite(Responses, raw)
	write := gjson.GetBytes(out, "response.usage.input_tokens_details.cache_write_tokens").Int()
	short := gjson.GetBytes(out, "response.usage.input_tokens_details.cache_write_tokens_details.ttl_30m_tokens").Int()
	long := gjson.GetBytes(out, "response.usage.input_tokens_details.cache_write_tokens_details.ttl_12h_tokens").Int()
	if write <= 0 || short+long != write {
		t.Fatalf("ttl details must match projected write total: write=%d short=%d long=%d body=%s", write, short, long, out)
	}
}
