//go:build unit

package service

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// The requested ID, the ID sent upstream and the ID declared in the response
// are independent. Only the protocol's model field belongs to the gateway.
func TestRaccoonRawChatResponseModel(t *testing.T) {
	const public, selected, echo = "public-alias", "selected-model", "internal-model"
	const usage = `{"prompt_tokens":7,"completion_tokens":2,"total_tokens":9}`
	const tool = `{"index":0,"id":"call_1","type":"function","function":{"name":"lookup","arguments":"{\"model\":\"internal-model\"}"}}`
	const message = `{"role":"assistant","content":"fixture-first internal-model","tool_calls":[` + tool + `]}`
	const buffered = `{"id":"fixture","model":"MODEL_FIELD","choices":[{"index":0,"message":` + message + `,"finish_reason":"tool_calls"}],"usage":` + usage + `}`
	const first = ": keepalive\n\n" + `data: {"model":"MODEL_FIELD","choices":[{"index":0,"delta":{"role":"assistant"}}]}` + "\n\n" + `data: {"model":"MODEL_FIELD","choices":[{"index":0,"delta":` + message + `}]}` + "\n\n"
	const stream = first + `data: {"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}` + "\n\n" + `data: {"model":"MODEL_FIELD","choices":[],"usage":` + usage + `}` + "\n\ndata: [DONE]\n\n"
	for _, tc := range []struct {
		name                  string
		account               func() *Account
		bodyModel, sent, want string
	}{
		{"raccoon/direct", raccoonTestAccount, public, public, public},
		{"raccoon/mapped", raccoonTestAccount, public, selected, public},
		{"raccoon/channel-mapped", raccoonTestAccount, selected, selected, public},
		{"other/direct", rawChatCompletionsTestAccount, public, public, echo},
		{"other/mapped", rawChatCompletionsTestAccount, public, selected, public},
	} {
		for _, streaming := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%t", tc.name, streaming), func(t *testing.T) {
				template, ct := buffered, "application/json"
				if streaming {
					template, ct = stream, "text/event-stream"
				}
				upstream := &httpUpstreamRecorder{resp: &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {ct}}, Body: io.NopCloser(strings.NewReader(strings.ReplaceAll(template, "MODEL_FIELD", echo)))}}
				svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), httpUpstream: upstream}
				a := tc.account()
				if tc.sent != tc.bodyModel {
					a.Credentials["model_mapping"] = map[string]any{tc.bodyModel: tc.sent}
				}
				req := []byte(fmt.Sprintf(`{"model":%q,"stream":%t,"messages":[{"role":"user","content":"hello"}]}`, tc.bodyModel, streaming))
				w := &firstDeliveryRecorder{ResponseRecorder: httptest.NewRecorder()}
				c, _ := gin.CreateTestContext(w)
				c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(req))
				c.Request = c.Request.WithContext(context.WithValue(c.Request.Context(), ctxkey.Model, public))
				res, err := svc.forwardAsRawChatCompletions(context.Background(), c, a, req, "")
				require.NoError(t, err)
				require.Equal(t, tc.sent, gjson.GetBytes(upstream.lastBody, "model").String())
				require.Equal(t, tc.sent, res.UpstreamModel)
				require.Equal(t, tc.sent, res.BillingModel)
				require.Equal(t, tc.bodyModel, res.Model)
				require.Equal(t, echo, res.UpstreamResponseModel)
				require.False(t, res.UpstreamResponseModelConflict)
				require.Equal(t, 7, res.Usage.InputTokens)
				require.Equal(t, 2, res.Usage.OutputTokens)
				if streaming {
					require.NotNil(t, res.FirstTokenMs)
					require.Equal(t, strings.ReplaceAll(first, "MODEL_FIELD", tc.want), w.firstOutputFlush)
				}
				if streaming && a.IsRaccoon() {
					template = strings.Replace(template, `"finish_reason":"tool_calls"}]}`, `"finish_reason":"tool_calls"}],"usage":`+usage+`}`, 1)
				}
				require.Equal(t, strings.ReplaceAll(template, "MODEL_FIELD", tc.want), w.Body.String())
			})
		}
	}
}

// The Responses and Messages bridges already construct their own envelope.
// They must report the same public ID as raw Chat without losing the echo.
func TestRaccoonConvertedChatResponseModel(t *testing.T) {
	const public, selected, echo = "public-alias", "channel-model", "internal-model"
	for _, ingress := range routingMatrixIngresses() {
		if ingress.name != "responses" && ingress.name != "messages" {
			continue
		}
		for _, streaming := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%t", ingress.name, streaming), func(t *testing.T) {
				wire := `{"id":"fixture","model":"internal-model","choices":[{"index":0,"message":{"role":"assistant","content":"OK"},"finish_reason":"stop"}],"usage":{"prompt_tokens":7,"completion_tokens":2}}`
				ct := "application/json"
				if streaming {
					wire = `data: {"id":"fixture","model":"internal-model","choices":[{"index":0,"delta":{"content":"OK"}}]}` + "\n\n" + firstDeliveryTail
					ct = "text/event-stream"
				}
				upstream := &httpUpstreamRecorder{resp: &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {ct}}, Body: io.NopCloser(strings.NewReader(wire))}}
				svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), httpUpstream: upstream}
				req := routingMatrixCase{ingress: ingress, model: selected}.body()
				if streaming {
					var err error
					req, err = sjson.SetBytes(req, "stream", true)
					require.NoError(t, err)
				}
				w := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(w)
				c.Request = httptest.NewRequest(http.MethodPost, ingress.path, bytes.NewReader(req))
				c.Request = c.Request.WithContext(context.WithValue(c.Request.Context(), ctxkey.Model, public))
				require.NoError(t, ingress.forward(svc, c, raccoonTestAccount(), req))
				require.Equal(t, selected, gjson.GetBytes(upstream.lastBody, "model").String())
				require.Equal(t, echo, observedUpstreamResponseModel(c))
				if !streaming {
					require.Equal(t, public, gjson.GetBytes(w.Body.Bytes(), "model").String())
					return
				}
				path := "response.model"
				if ingress.name == "messages" {
					path = "message.model"
				}
				var declarations []string
				for line := range strings.SplitSeq(w.Body.String(), "\n") {
					if payload, ok := extractOpenAISSEDataLine(line); ok {
						if m := gjson.Get(payload, path); m.Exists() {
							declarations = append(declarations, m.String())
						}
					}
				}
				require.NotEmpty(t, declarations)
				for _, id := range declarations {
					require.Equal(t, public, id)
				}
			})
		}
	}
}

func TestRaccoonChatChunkModelPreservesOpaqueFieldsAndFraming(t *testing.T) {
	const prefix = "data:\t "
	const fields = `,"response":{"model":"opaque"},"choices":[]}`
	require.Equal(t, prefix+`{"model":"public"`+fields, rewriteRaccoonChatChunkModel(prefix+`{"model":"deployment"`+fields, "public"))
	for _, line := range []string{"", ": heartbeat", "event: message", "data: [DONE]", prefix + `{"choices":[]}`, prefix + `{"model":null}`, prefix + `{"model":""}`, prefix + `{"model":"pu\u0062lic"}`} {
		require.Equal(t, line, rewriteRaccoonChatChunkModel(line, "public"))
	}
}

func TestRaccoonChatModelPrefersCompositePublicIdentity(t *testing.T) {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	a := raccoonTestAccount()
	require.Equal(t, "body-model", chatClientResponseModel(c, a, "body-model"))
	ctx := context.WithValue(c.Request.Context(), ctxkey.Model, "channel-model")
	c.Request = c.Request.WithContext(context.WithValue(ctx, ctxkey.RequestedPublicModel, "public-alias"))
	require.Equal(t, "public-alias", chatClientResponseModel(c, a, "body-model"))
	require.Equal(t, "body-model", chatClientResponseModel(c, rawChatCompletionsTestAccount(), "body-model"))
}

func TestRaccoonNonStreamSSEResponseModelRewriting(t *testing.T) {
	const public, selected, echo = "public-alias", "channel-model", "internal-model"
	const wire = `data: {"id":"fixture","model":"internal-model","choices":[{"index":0,"delta":{"role":"assistant","content":"OK"}}]}` + "\n\n" + firstDeliveryTail
	for _, ingress := range routingMatrixIngresses() {
		if ingress.name == "chat_responses_shape" {
			continue
		}
		t.Run(ingress.name, func(t *testing.T) {
			upstream := &httpUpstreamRecorder{resp: racoonSSE(wire)}
			svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), httpUpstream: upstream}
			req := routingMatrixCase{ingress: ingress, model: selected}.body()
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest(http.MethodPost, ingress.path, bytes.NewReader(req))
			c.Request = c.Request.WithContext(context.WithValue(c.Request.Context(), ctxkey.Model, public))
			require.NoError(t, ingress.forward(svc, c, raccoonTestAccount(), req))
			require.Equal(t, selected, gjson.GetBytes(upstream.lastBody, "model").String())
			require.True(t, gjson.GetBytes(upstream.lastBody, "stream").Bool())
			require.Equal(t, echo, observedUpstreamResponseModel(c))
			require.Equal(t, "application/json; charset=utf-8", w.Header().Get("Content-Type"))
			require.Equal(t, public, gjson.GetBytes(w.Body.Bytes(), "model").String())
		})
	}
}
