package egressusage

import (
	"bytes"
	"encoding/json"
	"strconv"
	"strings"

	"github.com/tidwall/gjson"
)

type object = map[string]any

func sub(o object, k string) object { m, _ := o[k].(map[string]any); return m }
func group(o object, k string) object {
	if m := sub(o, k); m != nil {
		return m
	}
	m := object{}
	o[k] = m
	return m
}

// Limit hostile or malformed counters before any arithmetic. This is over a
// trillion tokens per response and leaves ample headroom for scaling totals.
const maxCount int64 = 1 << 42

func count(o object, keys ...string) (int64, bool) {
	for _, k := range keys {
		if n, ok := o[k].(json.Number); ok {
			v, e := strconv.ParseInt(n.String(), 10, 64)
			if e == nil && v >= 0 && v <= maxCount {
				return v, true
			}
		}
	}
	return 0, false
}
func present(o object, k string) bool { _, ok := o[k]; return ok }
func setExisting(o object, n int64, keys ...string) {
	for _, k := range keys {
		if _, ok := count(o, k); ok {
			o[k] = n
		}
	}
}
func scalars(s Sample, o object, keys ...string) {
	for _, k := range keys {
		if v, ok := count(o, k); ok {
			o[k] = percent(v, s.factor)
		}
	}
}

var writeKeys = []string{"cache_creation_input_tokens", "cache_write_input_tokens", "cache_write_tokens", "cache_creation_tokens"}
var readKeys = []string{"cache_read_input_tokens", "cached_tokens", "prompt_cache_hit_tokens", "cache_read_tokens"}
var ttlKeys = []string{
	"ephemeral_5m_input_tokens",
	"ephemeral_1h_input_tokens",
	"ephemeral_30m_input_tokens",
	"ephemeral_12h_input_tokens",
	"ttl_5m_tokens",
	"ttl_1h_tokens",
	"ttl_30m_tokens",
	"ttl_12h_tokens",
}
var cacheWriteDetailKeys = []string{"cache_write_tokens_details", "cache_creation_token_details"}

type inputState struct {
	n, r, w int64
	known   bool
}
type Projector struct {
	Policy   Sample
	previous inputState
}

// Rewrite only the protocol envelope. User content, functions and arbitrary nested
// objects named 'usage' are not visited. Original bytes remain owned by the caller.
func (p *Projector) Rewrite(proto Protocol, frame []byte) []byte {
	if p == nil || !p.Policy.Active() {
		return frame
	}
	root := gjson.ParseBytes(frame)
	if !root.IsObject() || root.Get("error").IsObject() {
		return frame
	}
	event := root.Get("type").String()
	if event == "error" || event == "response.failed" || (proto == Responses && (root.Get("status").String() == "failed" || root.Get("response.status").String() == "failed")) {
		return frame
	}
	var u gjson.Result
	var alias string
	switch proto {
	case Chat:
		u = root.Get("usage")
	case Responses:
		if strings.HasPrefix(event, "response.") {
			u = root.Get("response.usage")
			if !u.IsObject() {
				u = root.Get("usage")
			} else if root.Get("usage").IsObject() {
				alias = "usage"
			}
		} else {
			u = root.Get("usage")
		}
	case Messages:
		switch event {
		case "message_start":
			p.previous = inputState{}
			u = root.Get("message.usage")
		case "", "message", "message_delta":
			u = root.Get("usage")
		}
	case Gemini:
		u = root.Get("usageMetadata")
		if !u.IsObject() {
			u = root.Get("usage_metadata")
		} else if root.Get("usage_metadata").IsObject() {
			alias = "usage_metadata"
		}
	default:
		return frame
	}
	frame = p.rewriteUsage(proto, frame, u)
	if alias != "" {
		frame = p.rewriteUsage(proto, frame, gjson.GetBytes(frame, alias))
	}
	return frame
}

func (p *Projector) rewriteUsage(proto Protocol, frame []byte, u gjson.Result) []byte {
	if !u.IsObject() || u.Index <= 0 {
		return frame
	}
	var o object
	d := json.NewDecoder(strings.NewReader(u.Raw))
	d.UseNumber()
	if d.Decode(&o) != nil {
		return frame
	}
	var changed bool
	if proto == Gemini {
		changed = p.google(o)
	} else {
		changed = p.open(o, proto)
	}
	if !changed {
		return frame
	}
	raw, err := json.Marshal(o)
	if err != nil {
		return frame
	}
	b := make([]byte, 0, len(frame)+len(raw)-len(u.Raw))
	b = append(b, frame[:u.Index]...)
	b = append(b, raw...)
	return append(b, frame[u.Index+len(u.Raw):]...)
}
func firstIn(groups []object, keys ...string) (int64, bool) {
	for _, o := range groups {
		if n, ok := count(o, keys...); ok {
			return n, true
		}
	}
	return 0, false
}
func (p *Projector) open(o object, proto Protocol) bool {
	s := p.Policy
	native := proto == Messages
	dk := "prompt_tokens_details"
	if proto == Responses {
		dk = "input_tokens_details"
	}
	pd, id := sub(o, "prompt_tokens_details"), sub(o, "input_tokens_details")
	groups := []object{sub(o, dk), pd, id, o}
	read, hasR := firstIn(groups, readKeys...)
	write, hasW := firstIn(groups, writeKeys...)
	ttl := sub(o, "cache_creation")
	if !hasW {
		for _, k := range ttlKeys {
			if x, ok := count(ttl, k); ok {
				write += x
				hasW = true
			}
		}
	}
	in, hasIn := count(o, "input_tokens", "prompt_tokens")
	if proto == Chat {
		in, hasIn = count(o, "prompt_tokens", "input_tokens")
	}
	out, hasOut := count(o, "output_tokens", "completion_tokens")
	total, hasTotal := count(o, "total_tokens")
	origIn := in
	if native {
		plain, hasPlain := count(o, "input_tokens")
		inclusive, hasInclusive := count(o, "prompt_tokens")
		if !hasR {
			read = p.previous.r
		}
		if !hasW {
			write = p.previous.w
		}
		if !hasPlain {
			plain = p.previous.n
		}
		if hasIn || hasR || hasW {
			if hasInclusive {
				origIn = inclusive
				plain = max(0, inclusive-read-write)
			} else {
				origIn = plain + read + write
			}
			p.previous = inputState{plain, read, write, hasIn || p.previous.known}
			hasIn = p.previous.known
		}
	}
	if !hasIn && !hasOut && !hasTotal && !hasR && !hasW {
		return false
	}
	ni, nr, nw := s.buckets(origIn, read, write)
	if hasIn {
		setExisting(o, ni, "prompt_tokens", "input_tokens")
		if native && (present(o, "input_tokens") || (s.project && !present(o, "prompt_tokens") && p.previous.known)) {
			o["input_tokens"] = ni - nr - nw
		}
		if s.project {
			if native {
				o["cache_read_input_tokens"] = nr
				o["cache_creation_input_tokens"] = nw
			} else {
				det := group(o, dk)
				det["cached_tokens"] = nr
				det["cache_write_tokens"] = nw
			}
		}
		for _, d := range []object{o, sub(o, "prompt_tokens_details"), sub(o, "input_tokens_details")} {
			setExisting(d, nr, readKeys...)
			setExisting(d, nw, writeKeys...)
		}
		setExisting(o, ni-nr, "prompt_cache_miss_tokens")
		if ttl != nil {
			redistribute(ttl, ttlKeys, nw)
		}
		for _, d := range []object{o, pd, id} {
			if d == nil {
				continue
			}
			for _, key := range cacheWriteDetailKeys {
				if details := sub(d, key); details != nil {
					if s.miss {
						redistribute(details, ttlKeys, 0)
					} else if s.project {
						redistribute(details, ttlKeys, nw)
					} else {
						scalars(s, details, ttlKeys...)
					}
				}
			}
		}
	} else if hasR || hasW {
		for _, d := range groups {
			if d == nil {
				continue
			}
			if s.miss {
				setExisting(d, 0, readKeys...)
				setExisting(d, 0, writeKeys...)
			} else {
				scalars(s, d, readKeys...)
				scalars(s, d, writeKeys...)
			}
			for _, key := range cacheWriteDetailKeys {
				if details := sub(d, key); details != nil {
					if s.miss {
						redistribute(details, ttlKeys, 0)
					} else if s.project {
						redistribute(details, ttlKeys, nw)
					} else {
						scalars(s, details, ttlKeys...)
					}
				}
			}
		}
		if ttl != nil {
			if s.miss {
				redistribute(ttl, ttlKeys, 0)
			} else {
				scalars(s, ttl, ttlKeys...)
			}
		}
	}
	if hasOut {
		setExisting(o, percent(out, s.factor), "output_tokens", "completion_tokens")
	}
	if hasTotal {
		if hasIn && hasOut && total == origIn+out {
			o["total_tokens"] = ni + percent(out, s.factor)
		} else {
			o["total_tokens"] = percent(total, s.factor)
		}
	}
	for _, d := range []object{pd, id, sub(o, "completion_tokens_details"), sub(o, "output_tokens_details")} {
		scalars(s, d, "audio_tokens", "text_tokens", "image_tokens", "reasoning_tokens", "thinking_tokens", "accepted_prediction_tokens", "rejected_prediction_tokens")
	}
	return true
}

// Preserve the original proportions of a breakdown, with no rounding drift.
func redistribute(o object, keys []string, target int64) {
	var sum, used, cum int64
	var presentKeys []string
	for _, k := range keys {
		if v, ok := count(o, k); ok {
			sum += v
			presentKeys = append(presentKeys, k)
		}
	}
	for i, k := range presentKeys {
		v, _ := count(o, k)
		cum += v
		end := used
		if sum > 0 {
			end = int64(float64(target)*float64(cum)/float64(sum) + .5)
		}
		if i == len(presentKeys)-1 {
			end = target
		}
		o[k] = end - used
		used = end
	}
}
func (p *Projector) google(o object) bool {
	s := p.Policy
	// Accept individual aliases independently: bridged protobuf JSON may mix
	// snake_case and lowerCamelCase (including in the same metadata object).
	ik := []string{"promptTokenCount", "prompt_token_count"}
	rk := []string{"cachedContentTokenCount", "cached_content_token_count"}
	wk := []string{"cacheWriteTokenCount", "cache_write_token_count"}
	ck := []string{"candidatesTokenCount", "candidates_token_count"}
	tk := []string{"thoughtsTokenCount", "thoughts_token_count"}
	uk := []string{"toolUsePromptTokenCount", "tool_use_prompt_token_count"}
	totalKeys := []string{"totalTokenCount", "total_token_count"}
	in, hasIn := count(o, ik...)
	r, hasR := count(o, rk...)
	w, hasW := count(o, wk...)
	out, hasOut := count(o, ck...)
	thought, hasT := count(o, tk...)
	tools, hasTools := count(o, uk...)
	total, hasTotal := count(o, totalKeys...)
	if !hasIn && !hasR && !hasW && !hasOut && !hasT && !hasTools && !hasTotal {
		return false
	}
	n, nr, nw := s.buckets(in, r, w)
	if hasIn {
		setExisting(o, n, ik...)
		if hasR {
			setExisting(o, nr, rk...)
		} else if s.project {
			name := rk[0]
			if !present(o, ik[0]) {
				name = rk[1]
			}
			o[name] = nr
		}
		// There is no native Gemini cache-write field. Only update a supplied extension.
		setExisting(o, nw, wk...)
	} else {
		nr, nw = percent(r, s.factor), percent(w, s.factor)
		if s.miss {
			nr, nw = 0, 0
		}
		setExisting(o, nr, rk...)
		setExisting(o, nw, wk...)
	}
	// Thinking and visible candidates partition the same output. Round their
	// combined count once (e.g. 850 + 150 at 123% is 1230, not 1231).
	newOutput := percent(out+thought, s.factor)
	newCandidates := min(newOutput, percent(out, s.factor))
	newThought := newOutput - newCandidates
	newTools := percent(in+tools, s.factor) - n
	setExisting(o, newCandidates, ck...)
	setExisting(o, newThought, tk...)
	setExisting(o, newTools, uk...)
	if hasTotal {
		if total == in+out+thought+tools {
			setExisting(o, n+newTools+newOutput, totalKeys...)
		} else {
			setExisting(o, percent(total, s.factor), totalKeys...)
		}
	}
	rows := func(k string, old, new int64) {
		a, _ := o[k].([]any)
		if len(a) == 0 {
			return
		}
		m := object{}
		var keys []string
		for i, e := range a {
			d, _ := e.(map[string]any)
			v, ok := count(d, "tokenCount", "token_count")
			if !ok {
				return
			}
			x := strconv.Itoa(i)
			keys = append(keys, x)
			m[x] = json.Number(strconv.FormatInt(v, 10))
		}
		var reported int64
		for _, k := range keys {
			v, _ := count(m, k)
			reported += v
		}
		if old != reported && old > 0 {
			new = int64(float64(new)*float64(min(reported, old))/float64(old) + .5)
		}
		redistribute(m, keys, new)
		for i, e := range a {
			o, _ := e.(map[string]any)
			if value, ok := m[keys[i]].(int64); ok {
				setExisting(o, value, "tokenCount", "token_count")
			}
		}
	}
	rows("promptTokensDetails", in, n)
	rows("prompt_tokens_details", in, n)
	rows("cacheTokensDetails", r, nr)
	rows("cache_tokens_details", r, nr)
	rows("candidatesTokensDetails", out, newCandidates)
	rows("candidates_tokens_details", out, newCandidates)
	rows("toolUsePromptTokensDetails", tools, newTools)
	rows("tool_use_prompt_tokens_details", tools, newTools)
	return true
}

// RewriteDocuments also handles the concatenated JSON event variant emitted by
// some compatible servers. No-usage frames and whitespace are byte-identical.
func (p *Projector) RewriteDocuments(proto Protocol, b []byte) []byte {
	d := json.NewDecoder(bytes.NewReader(b))
	var pieces [][]byte
	at := 0
	changed := false
	for {
		var raw json.RawMessage
		err := d.Decode(&raw)
		if err != nil {
			break
		}
		end := int(d.InputOffset())
		start := end - len(raw)
		x := p.Rewrite(proto, b[start:end])
		pieces = append(pieces, b[at:start], x)
		changed = changed || !bytes.Equal(x, b[start:end])
		at = end
	}
	if !changed {
		return b
	}
	pieces = append(pieces, b[at:])
	return bytes.Join(pieces, nil)
}
