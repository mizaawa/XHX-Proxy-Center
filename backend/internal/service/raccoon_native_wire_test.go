//go:build unit

package service

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"testing/iotest"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/openai_compat"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// Only the transport destination is substituted; both HTTP bodies traverse the
// production gateway, including model mapping and native request preparation.
type raccoonLoopback struct {
	HTTPUpstream
	server  *httptest.Server
	keyPath string
}

func (u raccoonLoopback) Do(r *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
	if u.keyPath != "" {
		if r.URL.String() != u.server.URL+u.keyPath {
			return nil, fmt.Errorf("unexpected API-key test destination")
		}
		return u.server.Client().Do(r)
	}
	if r.URL.String() != RaccoonChatURL {
		return nil, fmt.Errorf("unexpected test destination")
	}
	out, err := http.NewRequestWithContext(r.Context(), r.Method, u.server.URL+r.URL.Path, r.Body)
	if err != nil {
		return nil, err
	}
	out.Header.Set("Content-Type", "application/json")
	return u.server.Client().Do(out)
}

// Use the normal forwarder on each hop, with an ephemeral bearer on the
// optional external Sub2API Key channel. No keys are persisted or logged.
func newWireGateway(in routingMatrixIngress, svc *OpenAIGatewayService, account *Account, bearer string) (*httptest.Server, <-chan error) {
	result := make(chan error, 1)
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if bearer != "" && r.Header.Get("Authorization") != "Bearer "+bearer {
			http.Error(w, "missing test bearer", http.StatusUnauthorized)
			result <- fmt.Errorf("missing test bearer")
			return
		}
		c, _ := gin.CreateTestContext(w)
		c.Request = r
		b, err := io.ReadAll(r.Body)
		if err == nil {
			err = in.forward(svc, c, account, b)
		}
		if err != nil && !c.Writer.Written() {
			http.Error(w, "test gateway failed to forward", http.StatusBadGateway)
		}
		result <- err
	}))
	return gw, result
}

func TestRaccoonNativeReasoningBeforeAnswer(t *testing.T) {
	fields := map[string]string{"chat": `"messages":[{"role":"user","content":"hi"}],"extra_body":{"reasoningEffort":"Max"}`, "responses": `"input":"hi","reasoning":{"effort":"max"}`, "messages": `"messages":[{"role":"user","content":"hi"}],"max_tokens":64,"thinking":{"type":"adaptive"},"output_config":{"effort":"max"}`}
	for _, in := range routingMatrixIngresses() {
		if _, ok := fields[in.name]; !ok {
			continue
		}
		for _, tc := range []struct {
			name, sep                               string
			oneLine, delayed, relay, responsesRelay bool
		}{
			{name: "LF", sep: "\n"}, {name: "CRLF", sep: "\r\n"}, {name: "CR", sep: "\r"},
			{name: "delayed-one", sep: "\n", oneLine: true, delayed: true},
			{name: "delayed-multi", sep: "\r\n", delayed: true},
			{name: "external-key-chat", sep: "\n", delayed: true, relay: true},
			{name: "external-key-responses", sep: "\n", delayed: true, relay: true, responsesRelay: true},
		} {
			if tc.relay && in.name != "chat" {
				continue
			}
			t.Run(in.name+"/"+tc.name, func(t *testing.T) {
				gate := make(chan struct{})
				release := sync.OnceFunc(func() { close(gate) })
				sent := make(chan []byte, 1)
				provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					b, e := io.ReadAll(r.Body)
					if e != nil {
						http.Error(w, "bad test request", 400)
						return
					}
					sent <- b
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = io.WriteString(w, strings.Join([]string{":ping", "", `data: {"choices":[{"delta":{"role":"assistant"}}]}`, "", ""}, tc.sep))
					frame := `data: {"id":"test","choices":[` + tc.sep + `data: {"index":0,"delta":{"reasoning_content":"sample"}}]}`
					if tc.oneLine {
						frame = strings.Replace(frame, tc.sep+"data: ", "", 1)
					}
					_, _ = io.WriteString(w, frame+tc.sep)
					if !tc.delayed {
						_, _ = io.WriteString(w, tc.sep)
					}
					_ = http.NewResponseController(w).Flush()
					<-gate
					if tc.delayed {
						_, _ = io.WriteString(w, tc.sep)
					}
					_, _ = io.WriteString(w, `data: {"choices":[{"index":0,"delta":{"reasoning":" second"}}]}`+"\n\n"+
						`data: {"choices":[{"index":0,"delta":{"content":"answer"}}]}`+"\n\n"+firstDeliveryTail)
				}))
				defer provider.Close()
				a := raccoonTestAccount()
				a.Credentials["model_mapping"] = map[string]any{"public": RaccoonDefaultModel}
				s := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), httpUpstream: raccoonLoopback{server: provider}}
				var key string
				if tc.relay {
					key = rand.Text()
				}
				nativeIn := in
				if tc.responsesRelay {
					for _, endpoint := range routingMatrixIngresses() {
						if endpoint.name == "responses" {
							nativeIn = endpoint
							break
						}
					}
				}
				gw, result := newWireGateway(nativeIn, s, a, key)
				defer gw.Close()
				target := gw
				var relayResult <-chan error
				if tc.relay {
					external := rawChatCompletionsTestAccount()
					external.Credentials["base_url"], external.Credentials["api_key"] = gw.URL, key
					// Ordinary OpenAI key accounts select their upstream protocol via
					// their Responses capability, not other providers' api_protocol field.
					if !tc.responsesRelay {
						external.Extra = map[string]any{openai_compat.ExtraKeyResponsesMode: string(openai_compat.ResponsesSupportModeForceChatCompletions)}
					}
					relay := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), httpUpstream: raccoonLoopback{server: gw, keyPath: nativeIn.path}}
					target, relayResult = newWireGateway(in, relay, external, "")
					defer target.Close()
				}
				defer release()
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				body := `{"model":"public","stream":true,` + fields[in.name] + `}`
				if tc.responsesRelay {
					body = strings.Replace(body, `"extra_body":{"reasoningEffort":"Max"}`, `"reasoning_effort":"max"`, 1)
				}
				prompt := "hi"
				if tc.delayed { // Large synthetic upload; bytes are not a token count.
					prompt = strings.Repeat("archived observation north east. ", 26000)
					body = strings.Replace(body, `"hi"`, `"`+prompt+`"`, 1)
				}
				req, e := http.NewRequestWithContext(ctx, http.MethodPost, target.URL+in.path, strings.NewReader(body))
				require.NoError(t, e)
				req.Header.Set("Content-Type", "application/json")
				res, e := target.Client().Do(req)
				require.NoError(t, e)
				defer func() { _ = res.Body.Close() }()
				if res.StatusCode != http.StatusOK && relayResult != nil {
					require.NoError(t, <-relayResult)
				}
				require.Equal(t, 200, res.StatusCode)
				var text, reason, frame string
				sc := bufio.NewScanner(res.Body)
				for sc.Scan() {
					line := sc.Text()
					if d, ok := extractOpenAISSEDataLine(line); ok {
						frame = d
					}
					if line != "" {
						continue
					}
					text += fixtureClientText(strings.TrimPrefix(in.path, "/v1/"), frame)
					switch in.name {
					case "chat":
						reason += gjson.Get(frame, "choices.0.delta.reasoning_content").Str
					case "responses":
						if gjson.Get(frame, "type").Str == "response.reasoning_summary_text.delta" {
							reason += gjson.Get(frame, "delta").Str
						}
					case "messages":
						if gjson.Get(frame, "delta.type").Str == "thinking_delta" {
							reason += gjson.Get(frame, "delta.thinking").Str
						}
					}
					frame = ""
					if reason == "sample" {
						release()
					}
				}
				require.NoError(t, sc.Err())
				if relayResult != nil {
					require.NoError(t, <-relayResult)
				}
				require.Equal(t, "sample second", reason)
				require.Equal(t, "answer", text)
				require.NoError(t, <-result)
				wire := gjson.ParseBytes(<-sent)
				require.Equal(t, RaccoonDefaultModel, wire.Get("model").Str)
				require.True(t, prompt == wire.Get("messages.0.content").Str, "gateway must forward the full prompt")
				require.Equal(t, "level_5", wire.Get("raccoon_thinking_level").Str)
				require.False(t, wire.Get("reasoning_effort").Exists())
				require.True(t, wire.Get("stream_options.include_usage").Bool())
				require.False(t, wire.Get("extra_body.reasoningEffort").Exists())
			})
		}
	}
}

func TestRaccoonSSEEventBounds(t *testing.T) {
	s := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig()}
	s.cfg.Gateway.SSEEventMaxLines = 2
	for _, tc := range []struct {
		wire string
		good bool
	}{
		{"data: {\r\ndata: }\r\n\r\ndata: [DONE]\r\r", true},
		{"data: {\ndata: middle\ndata: }\n\n", false},
		{"data: {\ndata: bad}\n\n", false},
		{"data: \xff\n\n", false},
	} {
		lines := s.chatEventLines(iotest.OneByteReader(bytes.NewBufferString(tc.wire)), true)
		var got []string
		for lines.Scan() {
			got = append(got, lines.Text())
		}
		if tc.good {
			require.NoError(t, lines.Err())
			require.Equal(t, []string{"data: {}", "", "data: [DONE]", ""}, got)
		} else {
			require.Error(t, lines.Err())
			require.Empty(t, got)
		}
	}
}

// Once a complete JSON line has been delivered eagerly, whitespace-only data
// is harmless, but a second object must not become a second model event.
func TestRaccoonCompleteLineWithContinuation(t *testing.T) {
	s := new(OpenAIGatewayService)
	const first = `data: {"choices":[]}`
	for _, tc := range []struct {
		tail string
		good bool
	}{{"data: \n\n", true}, {"data: {}\n\n", false}} {
		r := s.chatEventLines(strings.NewReader(first+"\n"+tc.tail), true)
		require.True(t, r.Scan())
		require.Equal(t, first, r.Text())
		if tc.good {
			require.True(t, r.Scan())
			require.Empty(t, r.Text())
			require.False(t, r.Scan())
			require.NoError(t, r.Err())
		} else {
			require.False(t, r.Scan())
			require.Error(t, r.Err())
		}
	}
}

// Stop the transport before the physical separator: only a complete, genuine
// reasoning event may be dispatched early. Do not turn truncation into success.
func TestRaccoonEarlyReasoningBoundary(t *testing.T) {
	s := new(OpenAIGatewayService)
	const thought = `data: {"choices":[{"delta":{"thinking":"stage } \"{"}}]}`
	const role = `data: {"choices":[{"delta":{"role":"assistant"}}]}`
	const start = `data: {"choices":[{"delta":{"thinking":true}}]}`
	const empty = `data: {"choices":[{"delta":{"reasoning_content":"  "}}]}`
	const stop = `data: {"choices":[{"delta":{},"finish_reason":"stop"}],"usage":{"reasoning_tokens":5}}`
	for _, tc := range []struct {
		name, frame string
		want        []string
	}{
		{"reason", thought, []string{thought, ""}},
		{"leading-empty-data", "data: \n" + thought, []string{thought, ""}},
		{"unfinished", `data: {"choices":[{"delta":{"reasoning_content":"sample"}}`, nil},
		{"role", role, []string{role}}, {"start", start, []string{start}},
		{"placeholder", empty, []string{empty}}, {"stop", stop, []string{stop}},
		{"multiline-stop", strings.Replace(stop, `,"usage"`, ",\ndata: \"usage\"", 1), nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := s.chatEventLines(io.MultiReader(strings.NewReader(tc.frame+"\n"), iotest.ErrReader(io.ErrUnexpectedEOF)), true)
			var got []string
			for r.Scan() {
				got = append(got, r.Text())
			}
			require.ErrorIs(t, r.Err(), io.ErrUnexpectedEOF)
			require.Equal(t, tc.want, got)
		})
	}
	r := s.chatEventLines(strings.NewReader(thought+"\ndata: \nid: previous\nevent: previous\n: tail\n\n"+role+"\n\n"), true)
	var got []string
	for r.Scan() {
		got = append(got, r.Text())
	}
	require.NoError(t, r.Err())
	require.Equal(t, []string{thought, "", "id: previous", "event: previous", ": tail", "", role, ""}, got)
	r = s.chatEventLines(strings.NewReader(thought+"\ndata: {}\n\n"), true)
	require.True(t, r.Scan())
	require.Equal(t, thought, r.Text())
	require.True(t, r.Scan())
	require.Empty(t, r.Text())
	require.False(t, r.Scan())
	require.Error(t, r.Err())
}
