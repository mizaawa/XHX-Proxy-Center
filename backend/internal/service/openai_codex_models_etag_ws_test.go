package service

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/egressusage"
	coderws "github.com/coder/websocket"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// runCodexMetadataWSTurn relays one upstream turn to a WebSocket client and
// returns the events the client received up to response.completed.
func runCodexMetadataWSTurn(t *testing.T, passthrough bool, groupID int64, upstreamEvents [][]byte, policy ...egressusage.Config) [][]byte {
	t.Helper()
	gin.SetMode(gin.TestMode)

	cfg := &config.Config{}
	cfg.Security.URLAllowlist.Enabled = false
	cfg.Security.URLAllowlist.AllowInsecureHTTP = true
	cfg.Gateway.OpenAIWS.Enabled = true
	cfg.Gateway.OpenAIWS.OAuthEnabled = true
	cfg.Gateway.OpenAIWS.APIKeyEnabled = true
	cfg.Gateway.OpenAIWS.ResponsesWebsocketsV2 = true
	cfg.Gateway.OpenAIWS.MaxConnsPerAccount = 1
	cfg.Gateway.OpenAIWS.MaxIdlePerAccount = 1
	cfg.Gateway.OpenAIWS.QueueLimitPerConn = 8
	cfg.Gateway.OpenAIWS.DialTimeoutSeconds = 3
	cfg.Gateway.OpenAIWS.ReadTimeoutSeconds = 3
	cfg.Gateway.OpenAIWS.WriteTimeoutSeconds = 3

	upstreamConn := &openAIWSCaptureConn{events: upstreamEvents}
	dialer := &openAIWSCaptureDialer{conn: upstreamConn}
	svc := &OpenAIGatewayService{
		cfg:              cfg,
		httpUpstream:     &httpUpstreamRecorder{},
		cache:            &stubGatewayCache{},
		openaiWSResolver: NewOpenAIWSProtocolResolver(cfg),
		toolCorrector:    NewCodexToolCorrector(),
	}
	extra := map[string]any{"responses_websockets_v2_enabled": true}
	if passthrough {
		cfg.Gateway.OpenAIWS.ModeRouterV2Enabled = true
		cfg.Gateway.OpenAIWS.IngressModeDefault = OpenAIWSIngressModeCtxPool
		svc.openaiWSPassthroughDialer = dialer
		extra = map[string]any{"openai_apikey_responses_websockets_v2_mode": OpenAIWSIngressModePassthrough}
	} else {
		pool := newOpenAIWSConnPool(cfg)
		pool.setClientDialerForTest(dialer)
		svc.openaiWSPool = pool
	}
	account := &Account{
		ID:          9_601,
		Name:        "codex-metadata-etag",
		Platform:    PlatformOpenAI,
		Type:        AccountTypeAPIKey,
		Status:      StatusActive,
		Schedulable: true,
		Concurrency: 1,
		Credentials: map[string]any{"api_key": "sk-test"},
		Extra:       extra,
	}

	serverErrCh := make(chan error, 1)
	wsServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := coderws.Accept(w, r, &coderws.AcceptOptions{CompressionMode: coderws.CompressionContextTakeover})
		if err != nil {
			serverErrCh <- err
			return
		}
		defer func() { _ = conn.CloseNow() }()

		ginCtx, _ := gin.CreateTestContext(httptest.NewRecorder())
		ginCtx.Request = r.Clone(r.Context())
		if len(policy) > 0 {
			ginCtx.Request = ginCtx.Request.WithContext(egressusage.WithTurns(ginCtx.Request.Context(), &egressusage.Turns{Load: func() egressusage.Config { return policy[0] }}))
		}
		ginCtx.Set("api_key", &APIKey{GroupID: &groupID})

		readCtx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
		_, firstMessage, readErr := conn.Read(readCtx)
		cancel()
		if readErr != nil {
			serverErrCh <- readErr
			return
		}
		serverErrCh <- svc.ProxyResponsesWebSocketFromClient(r.Context(), ginCtx, conn, account, "sk-test", firstMessage, &OpenAIWSIngressHooks{})
	}))
	defer wsServer.Close()

	dialCtx, cancelDial := context.WithTimeout(context.Background(), 3*time.Second)
	clientConn, _, err := coderws.Dial(dialCtx, "ws"+strings.TrimPrefix(wsServer.URL, "http"), nil)
	cancelDial()
	require.NoError(t, err)
	defer func() { _ = clientConn.CloseNow() }()

	writeCtx, cancelWrite := context.WithTimeout(context.Background(), 3*time.Second)
	require.NoError(t, clientConn.Write(writeCtx, coderws.MessageText, []byte(`{"type":"response.create","model":"gpt-5.1","stream":false}`)))
	cancelWrite()

	var received [][]byte
	for {
		readCtx, cancelRead := context.WithTimeout(context.Background(), 3*time.Second)
		_, event, readErr := clientConn.Read(readCtx)
		cancelRead()
		require.NoError(t, readErr)
		received = append(received, event)
		if gjson.GetBytes(event, "type").String() == "response.completed" {
			break
		}
	}
	_ = clientConn.Close(coderws.StatusNormalClosure, "done")
	select {
	case <-serverErrCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for the websocket session to end")
	}
	return received
}

func codexMetadataEvent(t *testing.T, events [][]byte) []byte {
	t.Helper()
	for _, event := range events {
		if gjson.GetBytes(event, "type").String() == codexResponseMetadataEventType {
			return event
		}
	}
	t.Fatalf("client did not receive %s", codexResponseMetadataEventType)
	return nil
}

func TestCodexResponseMetadataModelsETagIsTranslatedOverWebSocket(t *testing.T) {
	for _, tc := range []struct {
		name        string
		passthrough bool
		groupID     int64
	}{
		{name: "ctx_pool", passthrough: false, groupID: 96_011},
		{name: "passthrough", passthrough: true, groupID: 96_012},
	} {
		t.Run(tc.name, func(t *testing.T) {
			(&OpenAIGatewayService{}).RecordCodexModelsManifestETag(tc.groupID, &OpenAIModelsResponse{
				ETag:         `W/"gateway-manifest"`,
				upstreamETag: `W/"upstream-catalog"`,
			})
			events := runCodexMetadataWSTurn(t, tc.passthrough, tc.groupID, [][]byte{
				[]byte(`{"type":"codex.response.metadata","headers":{"x-models-etag":"W/\"upstream-catalog\"","x-codex-other":"kept"}}`),
				[]byte(`{"type":"response.completed","response":{"id":"resp_metadata_etag","model":"gpt-5.1","usage":{"input_tokens":1,"output_tokens":1}}}`),
			})
			metadata := codexMetadataEvent(t, events)
			require.Equal(t, `W/"gateway-manifest"`, gjson.GetBytes(metadata, "headers.x-models-etag").String())
			require.Equal(t, "kept", gjson.GetBytes(metadata, "headers.x-codex-other").String())
		})
	}
}

func TestCodexResponseMetadataUnknownModelsETagIsRemovedOverWebSocket(t *testing.T) {
	for _, tc := range []struct {
		name        string
		passthrough bool
		groupID     int64
	}{
		{name: "ctx_pool", passthrough: false, groupID: 96_021},
		{name: "passthrough", passthrough: true, groupID: 96_022},
	} {
		t.Run(tc.name, func(t *testing.T) {
			events := runCodexMetadataWSTurn(t, tc.passthrough, tc.groupID, [][]byte{
				[]byte(`{"type":"codex.response.metadata","headers":{"x-models-etag":"W/\"never-served\"","x-codex-other":"kept"}}`),
				[]byte(`{"type":"response.completed","response":{"id":"resp_metadata_unknown","model":"gpt-5.1","usage":{"input_tokens":1,"output_tokens":1}}}`),
			})
			metadata := codexMetadataEvent(t, events)
			require.False(t, gjson.GetBytes(metadata, "headers.x-models-etag").Exists())
			require.Equal(t, "kept", gjson.GetBytes(metadata, "headers.x-codex-other").String())
		})
	}
}

func TestCodexResponseMetadataETagNotRewrittenAfterConfiguredManifestOverWebSocket(t *testing.T) {
	const groupID int64 = 96_031
	svc := &OpenAIGatewayService{}
	svc.RecordCodexModelsManifestETag(groupID, &OpenAIModelsResponse{
		ETag:         `W/"scheduled-manifest"`,
		upstreamETag: `W/"upstream-catalog"`,
	})
	// The group is now served from its configuration: no upstream ETag.
	svc.RecordCodexModelsManifestETag(groupID, &OpenAIModelsResponse{ETag: `W/"configured-manifest"`})

	events := runCodexMetadataWSTurn(t, false, groupID, [][]byte{
		[]byte(`{"type":"codex.response.metadata","headers":{"x-models-etag":"W/\"upstream-catalog\"","x-codex-other":"kept"}}`),
		[]byte(`{"type":"response.completed","response":{"id":"resp_metadata_configured","model":"gpt-5.1","usage":{"input_tokens":1,"output_tokens":1}}}`),
	})
	metadata := codexMetadataEvent(t, events)
	require.False(t, gjson.GetBytes(metadata, "headers.x-models-etag").Exists())
	require.Equal(t, "kept", gjson.GetBytes(metadata, "headers.x-codex-other").String())
}

func TestResponsesWSBothWritersProjectOnlyClientUsage(t *testing.T) {
	for _, tc := range []struct {
		name        string
		passthrough bool
	}{{"ctx_pool", false}, {"passthrough", true}} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := egressusage.Default()
			cfg.Enabled = true
			cfg.ReadMin = 90
			cfg.ReadMax = 90
			cfg.WriteMin = 90
			cfg.WriteMax = 90
			cfg.ScaleEnabled = true
			cfg.ScalePercent = 123
			terminal := []byte(`{"type":"response.completed","response":{"id":"resp_egress_boundary","model":"gpt-5.1","usage":{"input_tokens":10000,"output_tokens":1000}}}`)
			events := runCodexMetadataWSTurn(t, tc.passthrough, 96099, [][]byte{terminal}, cfg)
			require.NotEmpty(t, events)
			got := events[len(events)-1]
			for key, want := range map[string]int64{"input_tokens": 12300, "output_tokens": 1230, "input_tokens_details.cached_tokens": 11070, "input_tokens_details.cache_write_tokens": 1107} {
				require.Equal(t, want, gjson.GetBytes(got, "response.usage."+key).Int(), key)
			}
			require.EqualValues(t, 10000, gjson.GetBytes(terminal, "response.usage.input_tokens").Int())
		})
	}
}
