package egressusage

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/tidwall/gjson"
)

// Classify is an allowlist, not a substring match. Standalone media, count,
// Realtime, administration and unknown future APIs do not inherit the policy.
func Classify(method, path string) (Protocol, bool) {
	path = strings.TrimSuffix(path, "/")
	if method == http.MethodGet {
		switch path {
		case "/responses", "/v1/responses", "/backend-api/codex/responses":
			return Responses, true
		}
		return None, false
	}
	if method != http.MethodPost {
		return None, false
	}
	switch path {
	case "/v1/chat/completions", "/chat/completions":
		return Chat, false
	case "/v1/responses", "/responses", "/backend-api/codex/responses", "/v1/responses/compact", "/responses/compact", "/backend-api/codex/responses/compact":
		return Responses, false
	case "/v1/messages", "/antigravity/v1/messages":
		return Messages, false
	}
	for _, prefix := range []string{"/v1beta/models/", "/antigravity/v1beta/models/"} {
		if rest, ok := strings.CutPrefix(path, prefix); ok {
			model, action, ok := strings.Cut(rest, ":")
			if !ok {
				model, action, ok = strings.Cut(rest, "/")
			}
			if ok && model != "" {
				switch action {
				case "generateContent":
					return Gemini, false
				case "streamGenerateContent":
					return Gemini, true
				}
			}
		}
	}
	return None, false
}

// Turns is called only at the final WebSocket socket write. The relay sees
// unmodified frames. A terminal frame is projected before resetting the turn.
type Turns struct {
	Load func() Config
	p    *Projector
}

// EnableAtHandshake prevents an unmarked socket from starting to project usage
// after a settings update. Marked connections still honor disable on each turn.
func (t *Turns) EnableAtHandshake() bool {
	if t == nil || t.Load == nil {
		return false
	}
	if !t.Load().Active() {
		t.Load = nil
		return false
	}
	return true
}

func (t *Turns) Rewrite(b []byte) []byte {
	if t == nil || t.Load == nil {
		return b
	}
	typ := gjson.GetBytes(b, "type").String()
	if !strings.HasPrefix(typ, "response.") {
		return b
	}
	if t.p == nil || typ == "response.created" {
		t.p = &Projector{Policy: t.Load().Sample(true)}
	}
	b = t.p.Rewrite(Responses, b)
	switch typ {
	case "response.completed", "response.done", "response.failed", "response.incomplete", "response.cancelled", "response.canceled":
		t.p = nil
	}
	return b
}

// The gateway supplies its configured non-streaming body or SSE frame budget.
// Do not pass unprojected usage to the client if a fragmented frame exceeds it.
var errFrameTooLarge = errors.New("egress usage: incomplete frame exceeds the gateway response limit")

// Documents frames fragmented JSON bodies (including incremental Gemini arrays)
// one object at a time; whitespace, brackets, commas and keepalives pass through.
type Documents struct {
	p               *Projector
	proto           Protocol
	buf             []byte
	depth           int
	quoted, escaped bool
	limit           int
}

func (d *Documents) send(w io.Writer, b []byte) error {
	if len(b) == 0 {
		return nil
	}
	_, err := w.Write(b)
	return err
}
func (d *Documents) write(w io.Writer, b []byte) error {
	start := 0
	for i, c := range b {
		if d.depth == 0 {
			if c != '{' {
				continue
			}
			if err := d.send(w, b[start:i]); err != nil {
				return err
			}
			start = i
			d.depth = 1
			continue
		}
		if d.quoted {
			if d.escaped {
				d.escaped = false
			} else if c == '\\' {
				d.escaped = true
			} else if c == '"' {
				d.quoted = false
			}
			continue
		}
		switch c {
		case '"':
			d.quoted = true
		case '{', '[':
			d.depth++
		case '}', ']':
			d.depth--
		}
		if d.depth != 0 {
			continue
		}
		part := b[start : i+1]
		if len(d.buf) > 0 && len(part) > d.limit-len(d.buf) {
			return errFrameTooLarge
		}
		if len(d.buf) > 0 {
			part = append(d.buf, part...)
			d.buf = nil
		}
		if err := d.send(w, d.p.Rewrite(d.proto, part)); err != nil {
			return err
		}
		start = i + 1
	}
	if d.depth > 0 {
		if len(b)-start > d.limit-len(d.buf) {
			return errFrameTooLarge
		}
		d.buf = append(d.buf, b[start:]...)
		return nil
	}
	return d.send(w, b[start:])
}

// Body owns one sampling decision per response. It never buffers an entire SSE
// stream or Gemini array; a complete event is forwarded immediately. Write
// boundaries and Flush calls need not coincide with SSE lines or JSON objects.
type Body struct {
	dst     io.Writer
	proto   Protocol
	p       *Projector
	sse     bool
	docs    Documents
	line    []byte
	pending bytes.Buffer
	err     error
	limit   int
}

func NewBody(w io.Writer, proto Protocol, s Sample, sse bool, maxPendingFrame int) *Body {
	p := &Projector{Policy: s}
	return &Body{dst: w, proto: proto, p: p, sse: sse, limit: maxPendingFrame, docs: Documents{p: p, proto: proto, limit: maxPendingFrame}}
}
func (b *Body) Write(data []byte) (int, error) {
	if b.err != nil {
		return 0, b.err
	}
	n, err := b.write(data)
	if err != nil {
		b.err = err
		b.line = nil
		b.docs.buf = nil
		b.pending = bytes.Buffer{}
	}
	return n, err
}
func (b *Body) write(data []byte) (int, error) {
	if !b.sse {
		if err := b.docs.write(b.dst, data); err != nil {
			return 0, err
		}
		return len(data), nil
	}
	n := len(data)
	for len(data) > 0 {
		at := bytes.IndexByte(data, '\n')
		end := at + 1
		if at < 0 {
			end = len(data)
		}
		piece := data[:end]
		if (at < 0 || len(b.line) > 0 || b.pending.Len() > 0) && len(piece) > b.limit-b.pending.Len()-len(b.line) {
			return 0, errFrameTooLarge
		}
		if at < 0 {
			b.line = append(b.line, data...)
			break
		}
		line := data[:at+1]
		if len(b.line) > 0 {
			line = append(b.line, line...)
			b.line = nil
		}
		if err := b.sseLine(line); err != nil {
			return 0, err
		}
		data = data[at+1:]
	}
	return n, nil
}
func (b *Body) sseLine(line []byte) error {
	content := bytes.TrimRight(line, "\r\n")
	if len(content) == 0 {
		if err := b.flushEvent(); err != nil {
			return err
		}
		_, err := b.dst.Write(line)
		return err
	}
	payload, ok := bytes.CutPrefix(content, []byte("data:"))
	if !ok {
		if b.pending.Len() == 0 {
			_, err := b.dst.Write(line)
			return err
		}
		_, err := b.pending.Write(line)
		return err
	}
	payload = bytes.TrimPrefix(payload, []byte(" "))
	if b.pending.Len() == 0 && (json.Valid(payload) || bytes.Equal(payload, []byte("[DONE]"))) {
		repl := b.p.Rewrite(b.proto, payload)
		if bytes.Equal(repl, payload) {
			_, err := b.dst.Write(line)
			return err
		}
		pos := len(content) - len(payload)
		return b.writeParts(line[:pos], repl, line[len(content):])
	}
	if len(line) > b.limit-b.pending.Len() {
		return errFrameTooLarge
	}
	_, err := b.pending.Write(line)
	return err
}
func (b *Body) writeParts(parts ...[]byte) error {
	for _, part := range parts {
		if len(part) > 0 {
			if _, err := b.dst.Write(part); err != nil {
				return err
			}
		}
	}
	return nil
}
func (b *Body) flushEvent() error {
	if b.pending.Len() == 0 {
		return nil
	}
	original := b.pending.Bytes()
	var joined bytes.Buffer
	firstData := true
	for l := range bytes.SplitSeq(original, []byte("\n")) {
		if v, ok := bytes.CutPrefix(bytes.TrimSuffix(l, []byte("\r")), []byte("data:")); ok {
			if !firstData {
				_ = joined.WriteByte('\n')
			}
			firstData = false
			_, _ = joined.Write(bytes.TrimPrefix(v, []byte(" ")))
		}
	}
	payload := joined.Bytes()
	changed := b.p.RewriteDocuments(b.proto, payload)
	var err error
	if bytes.Equal(payload, changed) {
		_, err = b.dst.Write(original)
	} else {
		first := true
		for l := range bytes.SplitAfterSeq(original, []byte("\n")) {
			if len(l) == 0 {
				continue
			}
			if !bytes.HasPrefix(l, []byte("data:")) {
				err = b.writeParts(l)
			} else if first {
				first = false
				end := l[len(bytes.TrimRight(l, "\r\n")):] // Multi-line JSON is one SSE data item. Compact it to keep the event valid.
				var compact bytes.Buffer
				if json.Compact(&compact, changed) == nil {
					changed = compact.Bytes()
				} else {
					changed = bytes.ReplaceAll(changed, []byte("\n"), []byte(" "))
				}
				err = b.writeParts([]byte("data: "), changed, end)
			}
			if err != nil {
				break
			}
		}
	}
	b.pending.Reset()
	return err
}
func (b *Body) Finish() error {
	if b.err != nil {
		return b.err
	}
	if !b.sse {
		buf := b.docs.buf
		b.docs.buf = nil
		return b.writeParts(buf)
	}
	if len(b.line) > 0 {
		if err := b.sseLine(b.line); err != nil {
			return err
		}
		b.line = nil
	}
	return b.flushEvent()
}
