package service

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"unicode/utf8"
)

type chatLineScanner interface {
	Scan() bool
	Text() string
	Err() error
}

func (s *OpenAIGatewayService) chatEventLines(r io.Reader, native bool) chatLineScanner {
	if !native {
		return s.newUpstreamSSEScanner(r)
	}
	return &raccoonEventLines{lines: s.newCCLineScanner(r, raccoonSSESplit())}
}

// In particular, dispatch a CR-terminated event without waiting for the next
// upstream byte. A delayed LF belongs to the CRLF, not to a second event.
func raccoonSSESplit() bufio.SplitFunc {
	var skipLF bool
	return func(data []byte, atEOF bool) (int, []byte, error) {
		start := 0
		if skipLF && len(data) > 0 {
			skipLF = false
			if data[0] == '\n' {
				start = 1
			}
		}
		if i := bytes.IndexAny(data[start:], "\r\n"); i >= 0 {
			end := start + i
			advance := end + 1
			if data[end] == '\r' {
				if advance == len(data) {
					skipLF = true
				} else if data[advance] == '\n' {
					advance++
				}
			}
			return advance, data[start:end], nil
		}
		if atEOF && start < len(data) {
			return len(data), data[start:], nil
		}
		return start, nil, nil
	}
}

// Existing protocol bridges consume one JSON data line and one blank line.
// Only the native provider needs event reassembly. Keep a normal one-line event
// byte-for-byte; the shared bounded scanner caps multiline data before joining.
type raccoonEventLines struct {
	lines                       *bufio.Scanner
	first, line                 string
	rest                        strings.Builder
	depth                       int // unfinished multiline JSON object; only used to decide when to validate
	blank, eager, skipDelimiter bool
	err                         error
}

func (r *raccoonEventLines) Scan() bool {
	if r.err != nil {
		return false
	}
	if r.blank {
		r.line = ""
		r.blank = false
		return true
	}
	for r.lines.Scan() {
		line := r.lines.Text()
		switch {
		case strings.HasPrefix(line, "data:"):
			if !utf8.ValidString(line) {
				r.err = errors.New("invalid UTF-8 in Raccoon SSE data")
				return false
			}
			data := strings.TrimSpace(line[len("data:"):])
			if r.eager {
				// Appending another non-whitespace value to a complete JSON
				// object cannot yield a valid single SSE payload.
				if data != "" {
					r.err = errors.New("unexpected data after complete Raccoon SSE object")
					return false
				}
				continue
			}
			if r.first == "" {
				// Some upstreams pause *after* a complete JSON line, before
				// its blank delimiter. Dispatch complete model output without waiting
				// for another upstream read; pure metadata/stop frames still wait.
				if strings.HasPrefix(data, "{") && strings.HasSuffix(data, "}") && json.Valid([]byte(data)) {
					return r.yieldObject(line, raccoonPayloadHasDelta(data))
				}
				r.first = line
			} else {
				_ = r.rest.WriteByte('\n')
				_, _ = r.rest.WriteString(strings.TrimPrefix(line[len("data:"):], " "))
			}
			// JSON strings cannot span data lines (SSE joins them with a literal
			// newline). Scan each part once, including after leading empty data.
			if data == "" || r.depth < 0 {
				continue
			}
			if r.depth == 0 && data[0] != '{' {
				r.depth = -1 // e.g. [DONE]: wait for its physical boundary
				continue
			}
			r.depth += raccoonObjectBraceDelta(data)
			if r.depth == 0 && r.rest.Len() > 0 && strings.HasSuffix(data, "}") {
				if !r.finishEvent() { // validates and compacts the joined object
					return false
				}
				if raccoonPayloadHasDelta(strings.TrimPrefix(r.line, "data: ")) {
					return r.yieldObject(r.line, true)
				}
				// Do not move a multiline role, stop or accounting frame earlier.
				r.first, r.blank, r.depth = r.line, false, -1
			}
		case line == "" && r.eager:
			r.eager = false
			if r.skipDelimiter {
				r.skipDelimiter = false
				continue
			}
			r.line = ""
			return true
		case line == "" && r.first != "":
			return r.finishEvent()
		default:
			// A trailing id, event name or comment must keep its physical delimiter
			// so that those fields cannot label the next model event.
			r.skipDelimiter = false
			r.line = line
			return true // Preserve error events, comments and bare-JSON rejection.
		}
	}
	// Accept an actually received final sentinel at clean EOF, as before. Do
	// not emit partial events on transport error, or invent a missing [DONE].
	return r.first != "" && r.lines.Err() == nil && r.finishEvent()
}

// Complete the downstream SSE envelope only for real model deltas. A flushed
// data line alone will sit in an SSE client's parser until the next blank line.
// Continue checking the original envelope for malformed continuations.
func raccoonPayloadHasDelta(data string) bool {
	_, reply := chatPayloadReply(data)
	return reply || raccoonPayloadHasReasoning(data)
}

func (r *raccoonEventLines) yieldObject(line string, output bool) bool {
	r.line, r.eager = line, true
	r.blank, r.skipDelimiter = output, output
	return true
}

// This is a linear-time hint, not validation: finishEvent still requires the
// assembled value to pass encoding/json before anything is returned.
func raccoonObjectBraceDelta(line string) int {
	n := 0
	quoted := false
	for i := 0; i < len(line); i++ {
		switch c := line[i]; {
		case quoted && c == '\\':
			i++
		case c == '"':
			quoted = !quoted
		case !quoted && c == '{':
			n++
		case !quoted && c == '}':
			n--
		}
	}
	return n
}

func (r *raccoonEventLines) finishEvent() bool {
	r.depth = 0
	r.line = r.first
	r.first = ""
	if r.rest.Len() > 0 {
		data := strings.TrimPrefix(strings.TrimPrefix(r.line, "data:"), " ") + r.rest.String()
		r.rest.Reset()
		data = strings.TrimSpace(data)
		if data != "" && data != "[DONE]" {
			var compact bytes.Buffer
			if json.Compact(&compact, []byte(data)) != nil {
				r.err = errors.New("invalid multiline Raccoon SSE data")
				return false
			}
			data = compact.String()
		}
		r.line = "data: " + data
	}
	r.blank = true
	return true
}
func (r *raccoonEventLines) Text() string { return r.line }
func (r *raccoonEventLines) Err() error {
	if r.err != nil {
		return r.err
	}
	return r.lines.Err()
}
