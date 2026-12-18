package service

import (
	"io"
	"net/http"
	"time"
)

const (
	// raccoonStreamReuseDrainGrace bounds how long the background drain may
	// wait for the upstream body to reach EOF after the protocol's terminal
	// frame. When it expires the body is closed as before.
	raccoonStreamReuseDrainGrace = 2 * time.Second
	// raccoonStreamReuseDrainLimit bounds the bytes discarded by the drain.
	raccoonStreamReuseDrainLimit = 64 << 10
)

// raccoonOfferStreamBodyForReuse hands a not-yet-fully-read upstream response
// body to a bounded background drain after a protocol-terminal frame ([DONE] or
// the converted-stream terminal event).
//
// Go's http.Transport only returns an HTTP/1.1 connection to its idle pool when
// the response body has been read to EOF before Close. Breaking at [DONE] and
// closing immediately therefore discarded the connection, and the next request
// paid a fresh TCP+TLS handshake (production logs: dispatch_to_conn_ms median
// 0.49s, p90 1.6s). The drain runs off the request path so no account slot is
// held; resp.Body is replaced with http.NoBody so the caller's deferred Close
// is a no-op.
func raccoonOfferStreamBodyForReuse(resp *http.Response) {
	if resp == nil || resp.Body == nil || resp.Body == http.NoBody {
		return
	}
	body := resp.Body
	resp.Body = http.NoBody
	go func() {
		timer := time.AfterFunc(raccoonStreamReuseDrainGrace, func() { _ = body.Close() })
		_, _ = io.Copy(io.Discard, io.LimitReader(body, raccoonStreamReuseDrainLimit))
		timer.Stop()
		_ = body.Close()
	}()
}
