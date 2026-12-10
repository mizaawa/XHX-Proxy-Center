//go:build unit

package middleware

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/egressusage"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// Keep the gateway's official Raccoon origin checks and route the test wire to
// a local server. The standard HTTP transport still negotiates and decodes gzip.
type raccoonStreamTestUpstream struct {
	client *http.Client
	target *url.URL
}

func (u *raccoonStreamTestUpstream) Do(req *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
	clone := req.Clone(req.Context())
	clone.URL.Scheme = u.target.Scheme
	clone.URL.Host = u.target.Host
	return u.client.Do(clone)
}

func (u *raccoonStreamTestUpstream) DoWithTLS(req *http.Request, proxy string, accountID int64, concurrency int, _ *tlsfingerprint.Profile) (*http.Response, error) {
	return u.Do(req, proxy, accountID, concurrency)
}

func TestRaccoonStreamTTFT(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, ingress := range []struct {
		name, path, input, usagePath string
		forward                      func(*service.OpenAIGatewayService, *gin.Context, *service.Account, []byte) (*service.OpenAIForwardResult, error)
	}{
		{
			name: "chat", path: "/v1/chat/completions",
			input: `"messages":[{"role":"user","content":"hello"}]`, usagePath: "usage.prompt_tokens",
			forward: func(s *service.OpenAIGatewayService, c *gin.Context, a *service.Account, body []byte) (*service.OpenAIForwardResult, error) {
				return s.ForwardAsChatCompletions(c.Request.Context(), c, a, body, "", "")
			},
		},
		{
			name: "responses", path: "/v1/responses",
			input: `"input":"hello"`, usagePath: "response.usage.input_tokens",
			forward: func(s *service.OpenAIGatewayService, c *gin.Context, a *service.Account, body []byte) (*service.OpenAIForwardResult, error) {
				return s.Forward(c.Request.Context(), c, a, body)
			},
		},
		{
			name: "chat_responses_shape", path: "/v1/chat/completions",
			input: `"input":"hello"`, usagePath: "usage.prompt_tokens",
			forward: func(s *service.OpenAIGatewayService, c *gin.Context, a *service.Account, body []byte) (*service.OpenAIForwardResult, error) {
				return s.ForwardAsChatCompletions(c.Request.Context(), c, a, body, "", "")
			},
		},
		{
			name: "messages", path: "/v1/messages",
			input: `"messages":[{"role":"user","content":"hello"}],"max_tokens":32`, usagePath: "usage.input_tokens",
			forward: func(s *service.OpenAIGatewayService, c *gin.Context, a *service.Account, body []byte) (*service.OpenAIForwardResult, error) {
				return s.ForwardAsAnthropic(c.Request.Context(), c, a, body, "", "")
			},
		},
	} {
		for _, egressOn := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/egress_%t", ingress.name, egressOn), func(t *testing.T) {
				finish := make(chan struct{})
				var finishOnce sync.Once
				release := func() { finishOnce.Do(func() { close(finish) }) }
				encodingSeen := make(chan string, 1)
				upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					encoding := r.Header.Get("Accept-Encoding")
					encodingSeen <- encoding
					w.Header().Set("Content-Type", "text/event-stream")
					var dst io.Writer = w
					var compressed *gzip.Writer
					if strings.Contains(encoding, "gzip") {
						w.Header().Set("Content-Encoding", "gzip")
						compressed = gzip.NewWriter(w)
						dst = compressed
					}
					first := fmt.Sprintf("data: {\"id\":\"fixture\",\"model\":%q,\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"first token\"}}]}\n\n", service.RaccoonDefaultModel)
					_, _ = io.WriteString(dst, first)
					// Flush HTTP, while a compression layer may still hold the text.
					w.(http.Flusher).Flush()
					select {
					case <-finish:
					case <-r.Context().Done():
						return
					}
					_, _ = io.WriteString(dst, "data: {\"id\":\"fixture\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n"+
						"data: {\"choices\":[],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":2,\"total_tokens\":12}}\n\n"+
						"data: [DONE]\n\n")
					if compressed != nil {
						_ = compressed.Close()
					}
				}))
				defer upstream.Close()
				target, err := url.Parse(upstream.URL)
				require.NoError(t, err)
				cfg := &config.Config{}
				cfg.Gateway.MaxLineSize = 1 << 20
				gateway := service.NewOpenAIGatewayService(
					nil, nil, nil, nil, nil, nil, nil, cfg, nil, nil, nil, nil, nil,
					&raccoonStreamTestUpstream{client: upstream.Client(), target: target},
					nil, nil, nil, nil, nil, nil, nil, nil,
				)
				claims := base64.RawURLEncoding.EncodeToString([]byte(fmt.Sprintf(`{"iss":"xiaohuanxiong.com/iam","sub":"fixture","exp":%d}`, time.Now().Add(time.Hour).Unix())))
				account := &service.Account{
					ID: 772, Name: "raccoon-ttft-fixture", Platform: service.PlatformRaccoon,
					Type: service.AccountTypeOAuth, Status: service.StatusActive, Schedulable: true, Concurrency: 1,
					Credentials: map[string]any{"access_token": "fixture." + claims + ".unsigned", "office_identity": "personal"},
				}
				policy := egressusage.Default()
				policy.Enabled = egressOn
				policy.ScaleEnabled = egressOn
				policy.ScalePercent = 200
				engine := gin.New()
				engine.Use(EgressUsage(&fixedEgressConfig{v: policy}, cfg))
				type forwardOutcome struct {
					result *service.OpenAIForwardResult
					err    error
				}
				forwarded := make(chan forwardOutcome, 1)
				started := make(chan time.Time, 1)
				engine.POST(ingress.path, func(c *gin.Context) {
					body, readErr := io.ReadAll(c.Request.Body)
					if readErr != nil {
						forwarded <- forwardOutcome{err: readErr}
						return
					}
					started <- time.Now()
					result, forwardErr := ingress.forward(gateway, c, account, body)
					forwarded <- forwardOutcome{result, forwardErr}
				})
				server := httptest.NewServer(engine)
				defer server.Close()
				defer release()

				firstRead := make(chan time.Time, 1)
				type clientOutcome struct {
					body string
					err  error
				}
				clientDone := make(chan clientOutcome, 1)
				body := fmt.Sprintf(`{"model":%q,"stream":true,%s}`, service.RaccoonDefaultModel, ingress.input)
				go func() {
					client := &http.Client{Timeout: 5 * time.Second}
					resp, clientErr := client.Post(server.URL+ingress.path, "application/json", strings.NewReader(body))
					if clientErr != nil {
						clientDone <- clientOutcome{err: clientErr}
						return
					}
					defer resp.Body.Close()
					var output bytes.Buffer
					scanner := bufio.NewScanner(resp.Body)
					sawText := false
					for scanner.Scan() {
						line := scanner.Text()
						output.WriteString(line + "\n")
						if !sawText && strings.Contains(line, "first token") {
							sawText = true
							firstRead <- time.Now()
						}
					}
					clientDone <- clientOutcome{output.String(), scanner.Err()}
				}()

				var began time.Time
				select {
				case began = <-started:
				case <-time.After(5 * time.Second):
					t.Fatal("gateway did not start forwarding")
				}
				var observed time.Time
				select {
				case observed = <-firstRead:
				case <-time.After(time.Second):
					t.Error("first text was held until the upstream stream completed")
				}
				// The usage and terminal chunks have not been sent yet.
				time.Sleep(100 * time.Millisecond)
				released := time.Now()
				release()

				var outcome forwardOutcome
				select {
				case outcome = <-forwarded:
				case <-time.After(5 * time.Second):
					t.Fatal("gateway did not finish")
				}
				require.NoError(t, outcome.err)
				require.NotNil(t, outcome.result)
				require.NotNil(t, outcome.result.FirstTokenMs)
				t.Logf("reported first_token_ms=%d, duration_ms=%d", *outcome.result.FirstTokenMs, outcome.result.Duration.Milliseconds())
				if !observed.IsZero() {
					require.LessOrEqual(t, *outcome.result.FirstTokenMs, int(observed.Sub(began).Milliseconds()))
					require.Less(t, *outcome.result.FirstTokenMs, int(released.Sub(began).Milliseconds()))
				}
				require.EqualValues(t, 10, outcome.result.Usage.InputTokens)
				require.EqualValues(t, 2, outcome.result.Usage.OutputTokens)
				require.Equal(t, "identity", <-encodingSeen)
				var received clientOutcome
				select {
				case received = <-clientDone:
				case <-time.After(5 * time.Second):
					t.Fatal("client did not finish reading")
				}
				require.NoError(t, received.err)
				require.Contains(t, received.body, "first token")
				var wireInput int64
				for _, line := range strings.Split(received.body, "\n") {
					if payload, ok := strings.CutPrefix(line, "data: "); ok {
						inputTokens := gjson.Get(payload, ingress.usagePath).Int()
						if ingress.name == "messages" {
							inputTokens += gjson.Get(payload, "usage.cache_read_input_tokens").Int()
							inputTokens += gjson.Get(payload, "usage.cache_creation_input_tokens").Int()
						}
						wireInput = max(wireInput, inputTokens)
					}
				}
				wantInput := int64(10)
				if egressOn {
					wantInput = 20
				}
				require.Equal(t, wantInput, wireInput)
			})
		}
	}
}
