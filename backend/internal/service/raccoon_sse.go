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
	lines        *bufio.Scanner
	first, line  string
	rest         strings.Builder
	blank, eager bool
	err          error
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
				// its blank delimiter. Deliver the thinking marker now, but
				// keep the raw event open so idle pings cannot dispatch it.
				if strings.HasPrefix(data, "{") && strings.HasSuffix(data, "}") && json.Valid([]byte(data)) {
					r.eager = true
					r.line = line
					return true
				}
				r.first = line
			} else {
				_ = r.rest.WriteByte('\n')
				_, _ = r.rest.WriteString(strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " "))
			}
		case line == "" && r.eager:
			r.eager = false
			r.line = ""
			return true
		case line == "" && r.first != "":
			return r.finishEvent()
		default:
			r.line = line
			return true // Preserve error events, comments and bare-JSON rejection.
		}
	}
	// Accept an actually received final sentinel at clean EOF, as before. Do
	// not emit partial events on transport error, or invent a missing [DONE].
	return r.first != "" && r.lines.Err() == nil && r.finishEvent()
}
func (r *raccoonEventLines) finishEvent() bool {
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
