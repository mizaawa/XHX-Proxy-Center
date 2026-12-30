package service

import (
	"encoding/json"
	"strings"
	"unicode/utf8"

	"github.com/Wei-Shaw/sub2api/internal/pkg/apicompat"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// Only the aggregate total minus a known, positive prompt count — or an
// explicit provider reasoning token counter — can supply a missing provider
// output count. Safe to call both at [DONE] and on partial error/disconnect.
func (m *raccoonStreamMeter) reconcileTotal() {
	if m.usage.OutputTokens > 0 || m.raw == "" {
		return
	}
	output := 0
	if m.usage.InputTokens > 0 {
		if diff := int(gjson.Get(m.raw, "total_tokens").Int()) - m.usage.InputTokens; diff > output {
			output = diff
		}
	}
	if reasoning := raccoonUsageReasoningTokens(gjson.Parse(m.raw)); reasoning > output {
		output = reasoning
	}
	if output <= 0 {
		return
	}
	m.usage.OutputTokens = output
	m.raw = raccoonSetOutput(m.raw, output)
	if total := m.usage.InputTokens + output; gjson.Get(m.raw, "total_tokens").Int() < int64(total) {
		m.raw, _ = sjson.Set(m.raw, "total_tokens", total)
	}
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
		if reasoning := chatMessageReasoningText(d); reasoning != "" {
			s.add(reasoning)
		}
		content := d.Get("content")
		if content.Type == gjson.String {
			s.add(content.Str)
		} else if content.IsArray() {
			content.ForEach(func(_, part gjson.Result) bool {
				if v := part.Get("text"); v.Type == gjson.String && v.Str != "" {
					s.add(v.Str)
				} else if v := part.Get("output_text"); v.Type == gjson.String && v.Str != "" {
					s.add(v.Str)
				}
				if v := part.Get("refusal"); v.Type == gjson.String && v.Str != "" {
					s.add(v.Str)
				}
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

func (m *raccoonStreamMeter) estimatedOutputTokens(model string) int64 {
	if n := int64(m.upstreamEstimate); n > 0 {
		return n
	}
	return m.sample.estimate(model)
}

// Provider usage can omit output tokens even when a bounded reply was received.
// Keep billing and client display from recording a healthy answer as zero output.
func (m *raccoonStreamMeter) ensureEstimatedOutput(model string, hasReply bool) {
	if m.usage.OutputTokens > 0 || m.estimatedOutput || !hasReply {
		return
	}
	n := m.estimatedOutputTokens(model)
	if n <= 0 {
		return
	}
	m.usage.OutputTokens = int(n)
	m.estimatedOutput = true
	if m.raw != "" {
		m.raw = raccoonSetOutput(m.raw, int(n))
		total := int64(m.usage.InputTokens) + n
		if providerTotal := gjson.Get(m.raw, "total_tokens").Int(); providerTotal > total {
			total = providerTotal
		}
		m.raw, _ = sjson.Set(m.raw, "total_tokens", total)
	}
}

// Client usage carries the estimation marker even when billing accepts the same
// bounded estimate; real provider output clears estimatedOutput on merge.
func (m *raccoonStreamMeter) clientUsage(model string, hasReply bool) string {
	if m.estimatedOutput {
		raw := m.raw
		if raw == "" {
			raw = "{}"
		}
		raw = raccoonSetOutput(raw, m.usage.OutputTokens)
		if !gjson.Get(raw, "prompt_tokens").Exists() {
			raw, _ = sjson.Set(raw, "prompt_tokens", m.usage.InputTokens)
		}
		total := int64(m.usage.InputTokens) + int64(m.usage.OutputTokens)
		if providerTotal := gjson.Get(raw, "total_tokens").Int(); providerTotal > total {
			total = providerTotal
		}
		raw, _ = sjson.Set(raw, "total_tokens", total)
		raw, _ = sjson.Set(raw, apicompat.OutputTokensEstimatedField, true)
		return raw
	}
	if m.usage.OutputTokens > 0 || !hasReply {
		return m.raw
	}
	n := m.estimatedOutputTokens(model)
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
	m.ensureEstimatedOutput(model, hasReply)
	if raw := m.clientUsage(model, hasReply); raw != "" && raw != gjson.GetBytes(body, "usage").Raw {
		body, _ = sjson.SetRawBytes(body, "usage", []byte(raw))
	}
	return body
}
