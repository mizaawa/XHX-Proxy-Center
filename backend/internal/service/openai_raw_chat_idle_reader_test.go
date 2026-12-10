//go:build unit

package service

import (
	"errors"
	"io"
	"testing"
	"testing/synctest"
	"time"
)

func TestRawChatIdleReader(t *testing.T) {
	t.Run("active stream survives silence without timing out its whole response", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			p, w := io.Pipe()
			defer p.Close()
			defer w.Close()
			beats := 0
			r := newRawChatIdleReader(p, 10*time.Second, 40*time.Second, func() { beats++ })
			defer r.stop()
			go func() {
				for _, s := range []string{"a", "b"} {
					time.Sleep(32 * time.Second)
					_, _ = io.WriteString(w, s)
				}
			}()
			buf := make([]byte, 1)
			for _, want := range []byte("ab") {
				n, err := r.Read(buf)
				if n != 1 || err != nil || buf[0] != want {
					t.Fatalf("read=%d,%v,%q", n, err, buf)
				}
			}
			if beats != 6 {
				t.Fatalf("keepalives=%d, want 6", beats)
			}
		})
	})
	t.Run("outbound keepalives cannot extend upstream idle deadline", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			p, w := io.Pipe()
			defer w.Close()
			beats := 0
			r := newRawChatIdleReader(p, 5*time.Second, 17*time.Second, func() { beats++ })
			defer r.stop()
			at := time.Now()
			n, err := r.Read(make([]byte, 4))
			if n != 0 || !errors.Is(err, errRawChatReadIdle) || time.Since(at) != 17*time.Second || beats != 3 {
				t.Fatalf("idle result: n=%d err=%v elapsed=%v beats=%d", n, err, time.Since(at), beats)
			}
			if _, err := w.Write([]byte("late")); err == nil {
				t.Fatal("expired transport was not closed")
			}
		})
	})
	t.Run("keepalive can be disabled independently", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			p, w := io.Pipe()
			defer w.Close()
			r := newRawChatIdleReader(p, 0, 20*time.Second, func() { t.Fatal("unexpected heartbeat") })
			defer r.stop()
			_, err := r.Read(make([]byte, 1))
			if !errors.Is(err, errRawChatReadIdle) {
				t.Fatal(err)
			}
		})
	})
}
