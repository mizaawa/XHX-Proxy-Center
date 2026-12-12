package service

import (
	"encoding/json"
	"strings"
	"unicode/utf8"

	"github.com/Wei-Shaw/sub2api/internal/pkg/apicompat"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// Only the aggregate total minus a known, positive prompt count can supply a
// missing provider output count. Wait for the final snapshot: a later frame
// can still change either operand. A total alone does not identify output.
func (m *raccoonStreamMeter) reconcileTotal() {
	if m.usage.OutputTokens > 0 || m.usage.InputTokens <= 0 {
		return
	}
	output := int(gjson.Get(m.raw, "total_tokens").Int()) - m.usage.InputTokens
	if output <= 0 {
		return
	}
	m.usage.OutputTokens = output
	m.raw = raccoonSetOutput(m.raw, output)
}

func raccoonSetOutput(raw string, output int) string {
	raw, _ = sjson.Set(raw, "completion_tokens", output)
	if gjson.Get(raw, "output_tokens").Exists() {
		raw, _ = sjson.Set(raw, "output_tokens", output)
	}
	return raw
}

// Retain no prompt, binary payload, tool ID or unbounded answer. Tokenization
// is deferred until success and only runs if provider output is unavailable.
const raccoonSampleBytes = 4096

type raccoonOutputSample struct {
	prefix []byte
	size   int64
}

func (s *raccoonOutputSample) add(text string) {
	s.size += int64(len(text))
	n := min(len(text), raccoonSampleBytes-len(s.prefix))
	s.prefix = append(s.prefix, text[:n]...)
}

func (s *raccoonOutputSample) observe(choices gjson.Result, field string) {
	choices.ForEach(func(_, ch gjson.Result) bool {
		d := ch.Get(field)
		if !d.IsObject() {
			return true
		}
		for _, key := range []string{"reasoning_content", "reasoning", "thinking", "reasoning_summary"} {
			if v := d.Get(key); v.Type == gjson.String && v.Str != "" {
				s.add(v.Str)
				break
			}
		}
		content := d.Get("content")
		if content.Type == gjson.String {
			s.add(content.Str)
		} else if content.IsArray() {
			content.ForEach(func(_, part gjson.Result) bool {
				s.add(part.Get("text").Str)
				s.add(part.Get("refusal").Str)
				return true
			})
		}
		s.add(d.Get("refusal").Str)
		s.add(d.Get("audio.transcript").Str)
		function := func(v gjson.Result) { s.add(v.Get("name").Str); s.add(v.Get("arguments").Str) }
		function(d.Get("function_call"))
		d.Get("tool_calls").ForEach(func(_, tool gjson.Result) bool { function(tool.Get("function")); return true })
		return true
	})
}

// Bounded fallback only: the local codec is not the provider tokenizer.
func (s *raccoonOutputSample) estimate(model string) int64 {
	prefix := s.prefix
	for len(prefix) > 0 && !utf8.Valid(prefix) {
		prefix = prefix[:len(prefix)-1]
	}
	n := (s.size + 3) / 4
	if len(prefix) > 0 {
		if codec, err := openAIInputTokensCodecForModel(model); err == nil {
			if tokens, err := codec.Count(string(prefix)); err == nil && tokens > 0 {
				n = (int64(tokens)*s.size + int64(len(prefix)) - 1) / int64(len(prefix))
			}
		}
	}
	return n
}

// Never write the display-only projection back to the billing snapshot.
func (m *raccoonStreamMeter) clientUsage(model string, hasReply bool) string {
	if m.usage.OutputTokens > 0 || !hasReply {
		return m.raw
	}
	n := int64(m.upstreamEstimate)
	if n == 0 {
		n = m.sample.estimate(model)
	}
	if n == 0 {
		return m.raw
	}
	raw := raccoonSetOutput(m.raw, int(n))
	if !gjson.Get(raw, "prompt_tokens").Exists() {
		raw, _ = sjson.Set(raw, "prompt_tokens", m.usage.InputTokens)
	}
	total := int64(m.usage.InputTokens) + n
	if providerTotal := gjson.Get(raw, "total_tokens").Int(); providerTotal > total {
		total = providerTotal
	}
	raw, _ = sjson.Set(raw, "total_tokens", total)
	raw, _ = sjson.Set(raw, apicompat.OutputTokensEstimatedField, true)
	return raw
}

// Observe per-attempt state only. Reconcile provider totals before the validator
// classifies a reasoning-only completion; never validate an estimate as output.
func (m *raccoonStreamMeter) observe(payload string, v *raccoonStreamValidator) (string, error) {
	trimmed := strings.TrimSpace(payload)
	if trimmed == "[DONE]" {
		m.reconcileTotal()
		v.meteredOutput = v.meteredOutput || m.usage.OutputTokens > 0
	}
	if err := v.observe(trimmed); err != nil {
		return payload, err
	}
	if trimmed == "[DONE]" || trimmed == "" {
		return payload, nil
	}
	payload = m.merge(normalizeRaccoonThinking(payload))
	if m.usage.OutputTokens == 0 {
		m.sample.observe(gjson.Get(payload, "choices"), "delta")
	}
	return payload, nil
}

// A downstream SDK may ignore usage on nonempty choices. Mirror the final
// provider envelope without retaining its last content delta or tool arguments.
func raccoonTrailerEnvelope(stop string) string {
	raw, _ := json.Marshal(apicompat.ChatCompletionsChunk{ID: gjson.Get(stop, "id").Str, Created: gjson.Get(stop, "created").Int(), Object: "chat.completion.chunk", Model: gjson.Get(stop, "model").Str, Choices: []apicompat.ChatChunkChoice{}})
	return string(raw)
}

// Both buffered bridges use the same provider snapshot as native streaming.
func raccoonBufferedMeter(body []byte) raccoonStreamMeter {
	var m raccoonStreamMeter
	if u := gjson.GetBytes(body, "usage"); u.IsObject() {
		m.mergeUsage(u)
		m.reconcileTotal()
	}
	return m
}

func prepareRaccoonClientJSON(body []byte, model string) ([]byte, OpenAIUsage, error) {
	m := raccoonBufferedMeter(body)
	if err := validateRaccoonMeteredJSON(body, m.usage.OutputTokens); err != nil {
		return nil, OpenAIUsage{}, err
	}
	return m.projectBody(body, model), m.usage, nil
}

func (m *raccoonStreamMeter) projectBody(body []byte, model string) []byte {
	choices := gjson.GetBytes(body, "choices")
	hasReply := false
	if m.usage.OutputTokens == 0 {
		choices.ForEach(func(_, ch gjson.Result) bool { _, hasReply = chatMessageReply(ch.Get("message")); return !hasReply })
		if hasReply {
			m.sample.observe(choices, "message")
		}
	}
	if raw := m.clientUsage(model, hasReply); raw != "" && raw != gjson.GetBytes(body, "usage").Raw {
		body, _ = sjson.SetRawBytes(body, "usage", []byte(raw))
	}
	return body
}
