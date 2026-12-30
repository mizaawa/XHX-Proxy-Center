package service

import (
	"encoding/json"
	"errors"
	"io"
	"strconv"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/pkg/apicompat"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// The marker is client content, not model output or metering. Only the client
// envelope survives a scheduler switch; validation and usage are per attempt.
type raccoonClientStream struct {
	id        string
	responses *apicompat.ChatCompletionsToResponsesStreamState
	messages  *apicompat.ChatCompletionsToAnthropicStreamState
}

func raccoonClientState(c *gin.Context) *raccoonClientStream {
	const key = "raccoon.client_stream"
	if v, ok := c.Get(key); ok {
		if state, valid := v.(*raccoonClientStream); valid && state != nil {
			return state
		}
	}
	v := new(raccoonClientStream)
	c.Set(key, v)
	return v
}

// Called only before the first real model output, and only after validation.
func (p *raccoonClientStream) lead(payload, model string) *apicompat.ChatCompletionsChunk {
	if p.id != "" {
		return nil
	}
	if _, reply := chatPayloadReply(payload); reply {
		return nil
	}
	for _, ch := range gjson.Get(payload, "choices").Array() {
		d := ch.Get("delta")
		t := d.Get("type").Str
		if ch.Get("finish_reason").Str != "" || (strings.TrimSpace(d.Get("reasoning_content").Str) == "" && t != "thinking_start" && t != "reasoning_start" && d.Get("thinking").Type != gjson.True) {
			continue
		}
		p.id = gjson.Get(payload, "id").Str
		if p.id == "" {
			p.id = "chatcmpl-" + uuid.NewString()
		}
		// A standard role-only opener. It is a real protocol frame, not a
		// synthetic text token, so reasoning clients still see thinking first
		// and plain text clients do not receive a leading space.
		return &apicompat.ChatCompletionsChunk{ID: p.id, Object: "chat.completion.chunk", Created: gjson.Get(payload, "created").Int(), Model: model, Choices: []apicompat.ChatChunkChoice{{Index: int(ch.Get("index").Int()), Delta: apicompat.ChatDelta{Role: "assistant"}}}}
	}
	return nil
}

const RaccoonEmptyOutputReason GatewayFailureReason = "raccoon_empty_output"

// The normal handler owns all retry budgets, exclusion, cancellation and slot
// release. Never replay actual thinking, an answer, a tool, a provider error,
// or an uncertain protocol prefix into a second generation.
func raccoonEmptyFailover(c *gin.Context, account *Account, requestID string, cause error, realOutput, disconnected bool) *UpstreamFailoverError {
	if c == nil || !account.IsRaccoon() || realOutput || disconnected || (c.Request != nil && c.Request.Context().Err() != nil) {
		return nil
	}
	if !errors.Is(cause, errRawChatEmptyStream) &&
		!errors.Is(cause, io.ErrUnexpectedEOF) &&
		!errors.Is(cause, ErrOpenAIUpstreamStreamTruncated) &&
		!errors.Is(cause, errRawChatReadIdle) {
		return nil
	}
	prefix := raccoonClientState(c).id != ""
	// After opening a client envelope only another native bridge can resume it.
	// A mixed-platform group may still retry freely before any marker is sent.
	if prefix && c.Request != nil {
		for _, p := range CompositeCandidatePlatformsFromContext(c.Request.Context()) {
			if p != PlatformRaccoon {
				return nil
			}
		}
	}
	e := newOpenAIRawStreamTruncatedFailoverError(c, account, requestID, cause)
	e.Reason = RaccoonEmptyOutputReason
	e.SafeToFailoverAfterWrite = prefix
	return e
}

// Cumulative snapshots occasionally arrive split across chunks, in Chat or
// Responses spelling. Only carry forward provider counters, never sum deltas
// or estimate from response bytes. Leave a complete canonical snapshot intact.
type raccoonStreamMeter struct {
	raw              string
	usage            OpenAIUsage
	sample           raccoonOutputSample
	upstreamEstimate int // never merge a marked projection into the provider snapshot
	estimatedOutput  bool
}

func raccoonUsageReasoningTokens(u gjson.Result) int {
	return firstPositiveGJSONInt(
		u.Get("completion_tokens_details.reasoning_tokens"),
		u.Get("output_tokens_details.reasoning_tokens"),
		u.Get("reasoning_tokens"),
	)
}

func (m *raccoonStreamMeter) merge(payload string) string {
	u := gjson.Get(payload, "usage")
	if !u.IsObject() {
		return payload
	}
	m.mergeUsage(u)
	if m.raw == u.Raw {
		return payload
	}
	out, _ := sjson.SetRaw(payload, "usage", m.raw)
	return out
}

func (m *raccoonStreamMeter) mergeUsage(u gjson.Result) {
	// A marked total includes estimated output. Retaining it across a later
	// prompt-only update would turn that estimate into billable total - input.
	if u.Get(apicompat.OutputTokensEstimatedField).Type == gjson.True {
		m.upstreamEstimate = max(m.upstreamEstimate, int(firstPositiveGJSONInt(u.Get("completion_tokens"), u.Get("output_tokens"))))
		raw := u.Raw
		for _, key := range []string{apicompat.OutputTokensEstimatedField, "completion_tokens", "output_tokens", "total_tokens"} {
			raw, _ = sjson.Delete(raw, key)
		}
		u = gjson.Parse(raw)
	}
	n, _ := openAIUsageFromGJSON(u)
	if n.OutputTokens > 0 {
		m.estimatedOutput = false
	}
	uReasoning := raccoonUsageReasoningTokens(u)
	mReasoning := raccoonUsageReasoningTokens(gjson.Parse(m.raw))
	raw := u.Raw
	if n == (OpenAIUsage{}) && u.Get("total_tokens").Int() == 0 && uReasoning == 0 && m.raw != "" {
		raw = m.raw
	} else {
		set := func(k string, v int) {
			if v > 0 && gjson.Get(raw, k).Int() != int64(v) {
				raw, _ = sjson.Set(raw, k, v)
			}
		}
		input, output := max(n.InputTokens, m.usage.InputTokens), max(n.OutputTokens, m.usage.OutputTokens)
		set("prompt_tokens", input)
		set("completion_tokens", output)
		if u.Get("input_tokens").Exists() {
			set("input_tokens", input)
		}
		if u.Get("output_tokens").Exists() {
			set("output_tokens", output)
		}
		if t := max(int(u.Get("total_tokens").Int()), int(gjson.Get(m.raw, "total_tokens").Int())); t > 0 {
			set("total_tokens", max(t, input+output))
		}
		for _, field := range []string{"prompt_tokens_details", "input_tokens_details", "completion_tokens_details", "output_tokens_details", "cache_creation"} {
			if !u.Get(field).Exists() {
				if v := gjson.Get(m.raw, field); v.IsObject() {
					raw, _ = sjson.SetRaw(raw, field, v.Raw)
				}
			}
		}
		cacheRead := max(n.CacheReadInputTokens, m.usage.CacheReadInputTokens)
		cacheCreation := max(n.CacheCreationInputTokens, m.usage.CacheCreationInputTokens)
		set("prompt_tokens_details.cached_tokens", cacheRead)
		set("prompt_tokens_details.cache_creation_tokens", cacheCreation)
		if gjson.Get(raw, "prompt_tokens_details.cache_write_tokens").Exists() {
			set("prompt_tokens_details.cache_write_tokens", cacheCreation)
		}
		// openAICacheReadTokensFromUsage / openAICacheCreationTokensFromUsage
		// check input_tokens_details before prompt_tokens_details. Keep it in
		// sync whenever present so a zeroed input_tokens_details never wipes
		// out previously received cache counters.
		if gjson.Get(raw, "input_tokens_details").IsObject() {
			set("input_tokens_details.cached_tokens", cacheRead)
			set("input_tokens_details.cache_creation_tokens", cacheCreation)
			if gjson.Get(raw, "input_tokens_details.cache_write_tokens").Exists() {
				set("input_tokens_details.cache_write_tokens", cacheCreation)
			}
		}
		if reasoning := max(uReasoning, mReasoning); reasoning > 0 {
			if gjson.Get(raw, "completion_tokens_details").IsObject() || (!gjson.Get(raw, "output_tokens_details").IsObject() && !gjson.Get(raw, "reasoning_tokens").Exists()) {
				set("completion_tokens_details.reasoning_tokens", reasoning)
			}
			if gjson.Get(raw, "output_tokens_details").IsObject() {
				set("output_tokens_details.reasoning_tokens", reasoning)
			}
			if gjson.Get(raw, "reasoning_tokens").Exists() {
				set("reasoning_tokens", reasoning)
			}
		}
	}
	m.raw = strings.Clone(raw)
	m.usage, _ = openAIUsageFromGJSON(gjson.Parse(raw))
}

// If a finish arrives without output metering, detach only its terminal reason.
// A content/tool delta in that same frame must still reach the client live.
// Bound the withheld terminal metadata independently of the stream length.
type raccoonPendingStops struct {
	frames []string
	bytes  int
}

func (s *raccoonPendingStops) hold(payload string) (string, error) {
	choices := gjson.Get(payload, "choices").Array()
	var stops []apicompat.ChatChunkChoice
	live := payload
	for i, ch := range choices {
		r := ch.Get("finish_reason").Str
		if r == "" {
			continue
		}
		stops = append(stops, apicompat.ChatChunkChoice{Index: int(ch.Get("index").Int()), FinishReason: &r})
		live, _ = sjson.Set(live, "choices."+strconv.Itoa(i)+".finish_reason", nil)
	}
	if len(stops) == 0 {
		return payload, nil
	}
	parked := payload
	if chatPayloadHasOutput(live) {
		data, err := json.Marshal(stops)
		if err != nil {
			return "", err
		}
		parked, _ = sjson.SetRaw(payload, "choices", string(data))
	} else {
		live = ""
	}
	s.bytes += len(parked)
	if len(s.frames) >= 128 || s.bytes > 64<<10 {
		return "", errors.New("too many pending Raccoon finish frames")
	}
	s.frames = append(s.frames, parked)
	return live, nil
}
