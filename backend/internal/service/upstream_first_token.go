package service

import (
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

const (
	forwardStartTimeContextKey        = "ops_forward_start_time"
	upstreamFirstByteReaderContextKey = "ops_upstream_first_byte_reader"
	computedFirstTokenMsContextKey    = "ops_computed_first_token_ms"
)

// firstByteReader timestamps the first upstream body read without retaining it.
type firstByteReader struct {
	r     io.Reader
	start time.Time
	first time.Time
}

func newFirstByteReader(r io.Reader, start time.Time) *firstByteReader {
	return &firstByteReader{r: r, start: start}
}

func (b *firstByteReader) Read(p []byte) (int, error) {
	n, err := b.r.Read(p)
	if n > 0 && b.first.IsZero() {
		b.first = time.Now()
	}
	return n, err
}

type firstByteReadCloser struct {
	io.ReadCloser
	timed *firstByteReader
}

func (b *firstByteReadCloser) Read(p []byte) (int, error) {
	return b.timed.Read(p)
}

func wrapResponseBodyFirstByte(resp *http.Response, start time.Time) *firstByteReader {
	if resp == nil || resp.Body == nil {
		return newFirstByteReader(strings.NewReader(""), start)
	}
	timed := newFirstByteReader(resp.Body, start)
	resp.Body = &firstByteReadCloser{ReadCloser: resp.Body, timed: timed}
	return timed
}

func (b *firstByteReader) firstTokenMs() *int {
	if b.first.IsZero() || b.start.IsZero() {
		return nil
	}
	ms := max(int(b.first.Sub(b.start).Milliseconds()), 0)
	return &ms
}

func setForwardStartTime(c *gin.Context, start time.Time) {
	if c != nil && !start.IsZero() {
		c.Set(forwardStartTimeContextKey, start)
	}
}

func forwardStartTime(c *gin.Context) time.Time {
	if c == nil {
		return time.Time{}
	}
	if v, ok := c.Get(forwardStartTimeContextKey); ok {
		if start, ok := v.(time.Time); ok {
			return start
		}
	}
	return time.Time{}
}

func bindUpstreamFirstByteReader(c *gin.Context, reader *firstByteReader) {
	if c != nil && reader != nil {
		c.Set(upstreamFirstByteReaderContextKey, reader)
	}
}

func firstTokenFromUpstreamTiming(c *gin.Context, hasOutput bool) *int {
	if !hasOutput || c == nil {
		return nil
	}
	v, ok := c.Get(upstreamFirstByteReaderContextKey)
	if !ok {
		return nil
	}
	reader, ok := v.(*firstByteReader)
	if !ok {
		return nil
	}
	return reader.firstTokenMs()
}

func storeComputedFirstTokenMs(c *gin.Context, ms *int) {
	if c != nil && ms != nil {
		c.Set(computedFirstTokenMsContextKey, *ms)
	}
}

func computedFirstTokenMs(c *gin.Context) *int {
	if c == nil {
		return nil
	}
	v, ok := c.Get(computedFirstTokenMsContextKey)
	if !ok {
		return nil
	}
	ms, ok := v.(int)
	if !ok {
		return nil
	}
	return &ms
}

func claudeUsageHasOutput(usage *ClaudeUsage) bool {
	if usage == nil {
		return false
	}
	out, _ := usage.clientOutputTokens()
	return out > 0
}

func chatCompletionResponseHasOutput(body []byte, usage OpenAIUsage) bool {
	if usage.OutputTokens > 0 {
		return true
	}
	for _, choice := range gjson.GetBytes(body, "choices").Array() {
		if _, reply := chatMessageReply(choice.Get("message")); reply {
			return true
		}
	}
	return false
}

func anthropicResponseHasOutput(body []byte, usage ClaudeUsage) bool {
	if usage.OutputTokens > 0 {
		return true
	}
	for _, block := range gjson.GetBytes(body, "content").Array() {
		switch block.Get("type").String() {
		case "text":
			if strings.TrimSpace(block.Get("text").String()) != "" {
				return true
			}
		case "thinking":
			if block.Get("thinking").String() != "" || block.Get("signature").String() != "" {
				return true
			}
		case "redacted_thinking":
			if block.Get("data").String() != "" {
				return true
			}
		case "tool_use", "server_tool_use":
			if block.Get("name").String() != "" || block.Get("input").Exists() {
				return true
			}
		}
	}
	return false
}

func responsesBodyHasOutput(body []byte, usage OpenAIUsage) bool {
	if usage.OutputTokens > 0 {
		return true
	}
	output := gjson.GetBytes(body, "output")
	if !output.IsArray() {
		output = gjson.GetBytes(body, "response.output")
	}
	return output.IsArray() && len(output.Array()) > 0
}
