package service

import (
	"errors"
	"io"
	"time"
)

var errRawChatReadIdle = errors.New("upstream chat stream exceeded its read idle limit")

type rawChatReadResult struct {
	n   int
	err error
}

// Only the upstream Read runs on a worker. The scanner and all downstream
// writes (including the heartbeat) stay on the request goroutine. There is no
// read-ahead queue: a new read is never issued after the protocol's [DONE].
type rawChatIdleReader struct {
	body                    io.ReadCloser
	requests                chan []byte
	results                 chan rawChatReadResult
	stopped                 chan struct{}
	pingTimer, idleTimer    *time.Timer
	pingInterval, idleLimit time.Duration
	onPing                  func()
}

func newRawChatIdleReader(body io.ReadCloser, interval, limit time.Duration, onPing func()) *rawChatIdleReader {
	r := &rawChatIdleReader{body: body, requests: make(chan []byte), results: make(chan rawChatReadResult), stopped: make(chan struct{}), pingInterval: interval, idleLimit: limit, onPing: onPing}
	if interval > 0 && onPing != nil {
		r.pingTimer = time.NewTimer(interval)
		r.pingTimer.Stop()
	}
	if limit > 0 {
		r.idleTimer = time.NewTimer(limit)
		r.idleTimer.Stop()
	}
	go func() {
		defer close(r.stopped)
		for p := range r.requests {
			n, err := body.Read(p)
			r.results <- rawChatReadResult{n, err}
		}
	}()
	return r
}

func (r *rawChatIdleReader) Read(p []byte) (int, error) {
	r.requests <- p
	var beat, deadline <-chan time.Time
	if r.pingTimer != nil {
		r.pingTimer.Reset(r.pingInterval)
		beat = r.pingTimer.C
	}
	if r.idleTimer != nil {
		r.idleTimer.Reset(r.idleLimit)
		deadline = r.idleTimer.C
	}
	for {
		select {
		case got := <-r.results:
			return got.n, got.err
		case <-beat:
			// Prefer ready provider data to another transport comment.
			select {
			case got := <-r.results:
				return got.n, got.err
			default:
			}
			r.onPing()
			r.pingTimer.Reset(r.pingInterval)
		case <-deadline:
			select {
			case got := <-r.results:
				return got.n, got.err
			default:
			}
			// Closing the HTTP response body unblocks the outstanding read. Do
			// not give the scanner its buffer back while the worker owns it.
			_ = r.body.Close()
			<-r.results
			return 0, errRawChatReadIdle
		}
	}
}

func (r *rawChatIdleReader) stop() {
	if r.pingTimer != nil {
		r.pingTimer.Stop()
	}
	if r.idleTimer != nil {
		r.idleTimer.Stop()
	}
	close(r.requests)
	<-r.stopped
}
