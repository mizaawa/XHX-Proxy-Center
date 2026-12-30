package service

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/pkg/egressusage"
)

// A chained Sub2API hop may project simulated cache counters onto its client
// response. The projection is presentation-only and carries X-Sub2API-Usage-Mode:
// simulated; an outer gateway must not record those synthetic counters as real
// provider usage. Neutralize them at the transport boundary so both accounting
// and client relays see honest provider totals.

var simulatedUsageScalarCacheKeys = map[string]struct{}{
	"cached_tokens":                    {},
	"cache_read_input_tokens":          {},
	"cache_read_tokens":                {},
	"cache_read_input_tokens_reported": {},
	"prompt_cache_hit_tokens":          {},
	"prompt_cache_miss_tokens":         {},
	"cache_write_tokens":               {},
	"cache_creation_input_tokens":      {},
	"cache_write_input_tokens":         {},
	"cache_creation_tokens":            {},
	"cacheReadInputTokens":             {},
	"cacheCreationInputTokens":         {},
	"cachedContentTokenCount":          {},
	"cached_content_token_count":       {},
	"cacheWriteTokenCount":             {},
	"cache_write_token_count":          {},
}

var simulatedUsageDetailCacheKeys = map[string]struct{}{
	"cache_write_tokens_details":          {},
	"cache_creation_token_details":        {},
	"cacheTokensDetails":                  {},
	"cache_tokens_details":                {},
	"cache_creation":                      {},
	"cache_creation_input_tokens_details": {},
}

func jsonIntValue(v any) int64 {
	switch n := v.(type) {
	case json.Number:
		if i, err := n.Int64(); err == nil {
			return i
		}
		if f, err := n.Float64(); err == nil {
			return int64(f)
		}
	case float64:
		return int64(n)
	case int64:
		return n
	case int:
		return int64(n)
	}
	return 0
}

func zeroJSONUsageNumbers(v any) bool {
	changed := false
	switch m := v.(type) {
	case map[string]any:
		for k, child := range m {
			if _, ok := child.(map[string]any); ok {
				if zeroJSONUsageNumbers(child) {
					changed = true
				}
				continue
			}
			if _, ok := child.([]any); ok {
				if zeroJSONUsageNumbers(child) {
					changed = true
				}
				continue
			}
			if jsonIntValue(child) != 0 {
				m[k] = json.Number("0")
				changed = true
			}
		}
	case []any:
		for i, child := range m {
			if n := jsonIntValue(child); n != 0 {
				m[i] = json.Number("0")
				changed = true
				continue
			}
			if _, ok := child.(map[string]any); ok {
				if zeroJSONUsageNumbers(child) {
					changed = true
				}
			}
		}
	}
	return changed
}

func sanitizeSimulatedUsageObject(obj map[string]any) bool {
	if len(obj) == 0 {
		return false
	}
	changed := false
	hasPrompt := false
	if _, ok := obj["prompt_tokens"]; ok {
		hasPrompt = true
	}
	if _, ok := obj["completion_tokens"]; ok {
		hasPrompt = true
	}
	hasInput := false
	if _, ok := obj["input_tokens"]; ok {
		hasInput = true
	}
	anthropicCache := false
	for _, key := range []string{"cache_creation_input_tokens", "cache_read_input_tokens", "cache_creation"} {
		if _, ok := obj[key]; ok {
			anthropicCache = true
			break
		}
	}
	// Reconstruct inclusive input for Anthropic-style projected usage where
	// input_tokens was rewritten to the tiny uncached residual.
	if anthropicCache && hasInput && !hasPrompt {
		cacheWrite := jsonIntValue(obj["cache_creation_input_tokens"])
		if creation, ok := obj["cache_creation"].(map[string]any); ok {
			var sum int64
			for _, child := range creation {
				if n := jsonIntValue(child); n > 0 {
					sum += n
				}
			}
			if sum > cacheWrite {
				cacheWrite = sum
			}
		}
		cacheRead := jsonIntValue(obj["cache_read_input_tokens"])
		if cacheRead == 0 {
			cacheRead = jsonIntValue(obj["cached_tokens"])
		}
		if cacheWrite > 0 || cacheRead > 0 {
			obj["input_tokens"] = json.Number(jsonNumberString(jsonIntValue(obj["input_tokens"]) + cacheWrite + cacheRead))
			changed = true
		}
	}
	// Gemini projected cache details live in camelCase token-count arrays.
	for _, key := range []string{"cacheTokensDetails", "cache_tokens_details"} {
		if details, ok := obj[key].([]any); ok {
			if zeroJSONUsageNumbers(details) {
				changed = true
			}
		}
	}
	// Walk one level into detail objects and recursively neutralize cache keys.
	var walk func(map[string]any) bool
	walk = func(m map[string]any) bool {
		local := false
		for key, value := range m {
			if _, scalar := simulatedUsageScalarCacheKeys[key]; scalar {
				if n := jsonIntValue(value); n != 0 {
					m[key] = json.Number("0")
					local = true
				}
				continue
			}
			if _, detail := simulatedUsageDetailCacheKeys[key]; detail {
				if zeroJSONUsageNumbers(value) {
					local = true
				}
				continue
			}
			if child, ok := value.(map[string]any); ok {
				if walk(child) {
					local = true
				}
			}
		}
		return local
	}
	if walk(obj) {
		changed = true
	}
	// DeepSeek miss tokens must stay consistent with inclusive prompt_tokens.
	if _, ok := obj["prompt_cache_miss_tokens"]; ok {
		total := jsonIntValue(obj["prompt_tokens"])
		if total == 0 {
			total = jsonIntValue(obj["input_tokens"])
		}
		if total > 0 {
			obj["prompt_cache_miss_tokens"] = json.Number(jsonNumberString(total))
			changed = true
		}
	}
	return changed
}

func jsonNumberString(n int64) string {
	if n == 0 {
		return "0"
	}
	b, _ := json.Marshal(n)
	return string(b)
}

func sanitizeSimulatedUsageRoot(root map[string]any) bool {
	changed := false
	for _, key := range []string{"usage", "usageMetadata", "usage_metadata"} {
		if u, ok := root[key].(map[string]any); ok {
			if sanitizeSimulatedUsageObject(u) {
				changed = true
			}
		}
	}
	for _, container := range []string{"response", "message"} {
		if c, ok := root[container].(map[string]any); ok {
			if u, ok := c["usage"].(map[string]any); ok {
				if sanitizeSimulatedUsageObject(u) {
					changed = true
				}
			}
		}
	}
	return changed
}

func sanitizeSimulatedUsageJSON(data []byte) ([]byte, bool) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return data, false
	}
	decoder := json.NewDecoder(bytes.NewReader(trimmed))
	decoder.UseNumber()
	var root map[string]any
	if err := decoder.Decode(&root); err != nil || root == nil {
		return data, false
	}
	if !sanitizeSimulatedUsageRoot(root) {
		return data, false
	}
	out, err := json.Marshal(root)
	if err != nil {
		return data, false
	}
	return out, true
}

type simulatedUsageReadCloser struct {
	body     io.ReadCloser
	lineMode bool
	jsonMode bool
	reader   *bufio.Reader
	pending  []byte
	loaded   bool
	eof      bool
}

func newSimulatedUsageReadCloser(body io.ReadCloser, contentType string) io.ReadCloser {
	ct := strings.ToLower(strings.TrimSpace(strings.SplitN(contentType, ";", 2)[0]))
	switch {
	case ct == "text/event-stream":
		return &simulatedUsageReadCloser{body: body, lineMode: true, reader: bufio.NewReader(body)}
	case ct == "application/x-ndjson":
		return &simulatedUsageReadCloser{body: body, lineMode: true, reader: bufio.NewReader(body)}
	case ct == "application/json" || strings.HasSuffix(ct, "+json") || ct == "":
		return &simulatedUsageReadCloser{body: body, jsonMode: true}
	default:
		return body
	}
}

func (r *simulatedUsageReadCloser) Close() error { return r.body.Close() }

func (r *simulatedUsageReadCloser) fillLine() error {
	for len(r.pending) == 0 && !r.eof {
		line, err := r.reader.ReadBytes('\n')
		if len(line) > 0 {
			r.pending = sanitizeSimulatedUsageLine(line)
		}
		if err != nil {
			if err == io.EOF {
				r.eof = true
			} else {
				return err
			}
		}
	}
	return nil
}

func sanitizeSimulatedUsageLine(line []byte) []byte {
	trimmed := bytes.TrimLeft(line, " \t")
	if bytes.HasPrefix(trimmed, []byte("data:")) {
		colon := bytes.IndexByte(line, ':')
		if colon < 0 {
			return line
		}
		rest := line[colon+1:]
		payload := bytes.TrimSpace(rest)
		if len(payload) == 0 || bytes.Equal(payload, []byte("[DONE]")) {
			return line
		}
		if sanitized, changed := sanitizeSimulatedUsageJSON(payload); changed {
			ending := []byte("\n")
			if bytes.HasSuffix(rest, []byte("\r\n")) {
				ending = []byte("\r\n")
			} else if !bytes.HasSuffix(rest, []byte("\n")) {
				ending = nil
			}
			out := make([]byte, 0, colon+2+len(sanitized)+len(ending))
			out = append(out, line[:colon+1]...)
			out = append(out, ' ')
			out = append(out, sanitized...)
			out = append(out, ending...)
			return out
		}
		return line
	}
	payload := bytes.TrimSpace(line)
	if len(payload) == 0 || payload[0] != '{' {
		return line
	}
	if sanitized, changed := sanitizeSimulatedUsageJSON(payload); changed {
		ending := []byte("\n")
		if bytes.HasSuffix(line, []byte("\r\n")) {
			ending = []byte("\r\n")
		}
		return append(sanitized, ending...)
	}
	return line
}

func (r *simulatedUsageReadCloser) Read(p []byte) (int, error) {
	if r.lineMode {
		if err := r.fillLine(); err != nil {
			return 0, err
		}
	}
	if r.jsonMode && !r.loaded {
		data, err := io.ReadAll(r.body)
		if err != nil {
			return 0, err
		}
		if sanitized, changed := sanitizeSimulatedUsageJSON(data); changed {
			r.pending = sanitized
		} else {
			r.pending = data
		}
		r.loaded = true
	}
	if len(r.pending) == 0 {
		if r.lineMode || r.jsonMode {
			return 0, io.EOF
		}
		return r.body.Read(p)
	}
	n := copy(p, r.pending)
	r.pending = r.pending[n:]
	return n, nil
}

func wrapSimulatedUsageResponse(resp *http.Response) *http.Response {
	if resp == nil || resp.Body == nil || resp.Header == nil {
		return resp
	}
	mode := strings.TrimSpace(resp.Header.Get(egressusage.Header))
	if !strings.EqualFold(mode, "simulated") {
		return resp
	}
	resp.Body = newSimulatedUsageReadCloser(resp.Body, resp.Header.Get("Content-Type"))
	return resp
}
