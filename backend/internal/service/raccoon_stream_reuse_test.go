package service

import (
	"bufio"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// After the protocol-terminal [DONE] line the stream stops reading; the body
// must still be drained in the background so the transport can reuse the
// HTTP/1.1 connection instead of paying a new TCP+TLS handshake. The test
// server holds the response open after [DONE] (as a provider that keeps the
// connection for keep-alive does) so the control case really loses the conn.
func TestRaccoonOfferStreamBodyForReuseKeepsConnectionAlive(t *testing.T) {
	run := func(useHelper bool) int32 {
		var newConns int32
		release := make(chan struct{})
		srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"x\":1}\n\ndata: [DONE]\n\n")
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			<-release // response stays open until the test lets the handler return
		}))
		srv.Config.ConnState = func(_ net.Conn, state http.ConnState) {
			if state == http.StateNew {
				atomic.AddInt32(&newConns, 1)
			}
		}
		srv.Start()
		defer srv.Close()

		client := &http.Client{Transport: &http.Transport{MaxIdleConns: 4}}
		do := func() *http.Response {
			resp, err := client.Get(srv.URL)
			if err != nil {
				t.Fatalf("request: %v", err)
			}
			sc := bufio.NewScanner(resp.Body)
			for sc.Scan() {
				if strings.Contains(sc.Text(), "[DONE]") {
					break
				}
			}
			return resp
		}

		resp := do()
		if useHelper {
			raccoonOfferStreamBodyForReuse(resp)
		}
		_ = resp.Body.Close()
		// Go's own post-close drain gives up after 50ms (maxPostCloseReadTime);
		// hold the response end longer than that so the control case really
		// loses the connection, as in production.
		time.Sleep(200 * time.Millisecond)
		close(release) // let the response end (chunked terminator)
		time.Sleep(200 * time.Millisecond)

		_ = do()
		time.Sleep(100 * time.Millisecond)
		return atomic.LoadInt32(&newConns)
	}

	if got := run(true); got != 1 {
		t.Fatalf("with reuse helper: new connections = %d, want 1", got)
	}
	if got := run(false); got != 2 {
		t.Fatalf("without helper (control): new connections = %d, want 2", got)
	}
}
