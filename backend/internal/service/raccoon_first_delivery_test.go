//go:build unit

package service

import (
	"bufio"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

const firstDeliveryTail = "data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":7,\"completion_tokens\":2}}\n\ndata: [DONE]\n\n"

// A complete event, rather than a Write call or just its headers, must be
// readable by an HTTP client while the provider is still withholding finish/usage.
func TestRaccoonFirstEventBeforeUpstreamCompletion(t *testing.T) {
	for _, tc := range []struct {
		route, field string
		account      *Account
	}{
		{"/v1/chat/completions", "content", raccoonTestAccount()},
		{"/v1/chat/completions", "refusal", raccoonTestAccount()},
		{"/v1/chat/completions", "refusal", rawChatCompletionsTestAccount()},
		{"/v1/responses", "content", raccoonTestAccount()},
		{"/v1/messages", "content", raccoonTestAccount()},
	} {
		t.Run(tc.account.Platform+tc.route+"/"+tc.field, func(t *testing.T) {
			gate := make(chan struct{})
			release := sync.OnceFunc(func() { close(gate) })
			stream, out := io.Pipe()
			defer func() { _ = stream.Close() }()
			go func() {
				defer func() { _ = out.Close() }()
				_, _ = io.WriteString(out, "data: {\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\"}}]}\n\ndata: {\"choices\":[{\"index\":0,\"delta\":{\""+tc.field+"\":\"fixture-first\"}}]}\n\n")
				<-gate
				_, _ = io.WriteString(out, firstDeliveryTail)
			}()
			result := make(chan error, 1)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				c, _ := gin.CreateTestContext(w)
				c.Request = r
				svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig()}
				resp := racoonSSE("")
				resp.Body = stream
				var err error
				switch tc.route {
				case "/v1/chat/completions":
					_, err = svc.streamRawChatCompletions(c, resp, tc.account, "m", "m", "m", nil, nil, time.Now(), openAISilentRefusalMinRequestBodyBytes)
				case "/v1/responses":
					_, err = svc.streamChatCompletionsAsResponses(c, resp, tc.account, "m", nil, nil, false, nil, "m", "m", nil, nil, time.Now())
				case "/v1/messages":
					_, err = svc.streamChatCompletionsAsAnthropic(c, resp, tc.account, "m", "m", "m", nil, nil, time.Now())
				}
				result <- err
			}))
			defer srv.Close()
			defer release()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+tc.route, nil)
			require.NoError(t, err)
			res, err := srv.Client().Do(req)
			require.NoError(t, err, "first event must not depend on upstream finishing")
			defer func() { _ = res.Body.Close() }()
			reader := bufio.NewReader(res.Body)
			found := false
			for {
				line, err := reader.ReadString('\n')
				require.NoError(t, err)
				if strings.HasPrefix(line, "data:") && strings.Contains(line, "fixture-first") {
					found = true
				}
				if found && strings.TrimSpace(line) == "" {
					break
				}
			}
			release()
			_, err = io.Copy(io.Discard, reader)
			require.NoError(t, err)
			require.NoError(t, <-result)
		})
	}
}

type firstDeliveryRecorder struct {
	*httptest.ResponseRecorder
	firstOutputFlush string
}

func (w *firstDeliveryRecorder) Flush() {
	if w.firstOutputFlush == "" && strings.Contains(w.Body.String(), "fixture-first") {
		w.firstOutputFlush = w.Body.String()
	}
	w.ResponseRecorder.Flush()
}

// When the scanner already has an entire burst, flush at the SSE separator of
// the first semantic event, before parsing/writing the rest of that burst.
func TestRaccoonFirstEventFlushInsideBufferedBurst(t *testing.T) {
	for _, a := range []*Account{raccoonTestAccount(), rawChatCompletionsTestAccount()} {
		t.Run(a.Platform, func(t *testing.T) {
			w := &firstDeliveryRecorder{ResponseRecorder: httptest.NewRecorder()}
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
			preamble := "data: {\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\"}}]}\n\n"
			first := "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"fixture-first\"}}]}\n\n"
			second := strings.Replace(first, "fixture-first", "fixture-second", 1)
			wire := preamble + first + second + firstDeliveryTail
			svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig()}
			r, err := svc.streamRawChatCompletions(c, racoonSSE(wire), a, "m", "m", "m", nil, nil, time.Now(), openAISilentRefusalMinRequestBodyBytes)
			require.NoError(t, err)
			require.Equal(t, preamble+first, w.firstOutputFlush)
			require.Equal(t, wire, w.Body.String())
			require.Equal(t, 2, r.Usage.OutputTokens)
		})
	}
}
