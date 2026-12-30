//go:build unit

package service

import (
	"bytes"
	"io"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestRewriteRaccoonMaxTokensToCompletion(t *testing.T) {
	body := []byte(`{"model":"sn-deepseek-v4-1-flash-1017","max_tokens":32,"messages":[]}`)
	rewritten, ok := rewriteRaccoonMaxTokensToCompletion(body)
	require.True(t, ok)
	require.False(t, gjson.GetBytes(rewritten, "max_tokens").Exists())
	require.Equal(t, int64(32), gjson.GetBytes(rewritten, "max_completion_tokens").Int())

	unchanged, ok := rewriteRaccoonMaxTokensToCompletion([]byte(`{"model":"m","max_tokens":0}`))
	require.False(t, ok)
	require.Equal(t, []byte(`{"model":"m","max_tokens":0}`), unchanged)
}

func TestRaccoonUnsupportedMaxTokensError(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
		want bool
	}{
		{
			"nested unsupported_parameter",
			`{"error":{"code":"unsupported_parameter","param":"max_tokens","message":"Use max_completion_tokens instead"}}`,
			true,
		},
		{
			"top-level unsupported_parameter",
			`{"code":"unsupported_parameter","param":"max_tokens","message":"max_tokens is not supported; use max_completion_tokens"}`,
			true,
		},
		{"other parameter", `{"error":{"code":"unsupported_parameter","param":"temperature","message":"use max_completion_tokens"}}`, false},
		{"other code", `{"error":{"code":"invalid_request_error","param":"max_tokens","message":"use max_completion_tokens"}}`, false},
		{"unrelated bad request", `{"error":{"code":"invalid_request_error","param":"max_tokens","message":"wrong value"}}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, raccoonUnsupportedMaxTokensError([]byte(tc.body)))
		})
	}
}

func TestRaccoonRetryRequestWithBodyUpdatesContentLength(t *testing.T) {
	originalBody := []byte(`{"model":"m","max_tokens":16}`)
	rewritten, ok := rewriteRaccoonMaxTokensToCompletion(originalBody)
	require.True(t, ok)
	original, err := http.NewRequest(http.MethodPost, "https://chat.xiaohuanxiong.com/api/v1/chat/completions", bytes.NewReader(originalBody))
	require.NoError(t, err)

	retry := raccoonRetryRequestWithBody(original, rewritten)
	require.Equal(t, int64(len(rewritten)), retry.ContentLength)
	require.NotEqual(t, original.ContentLength, retry.ContentLength)
	got, err := io.ReadAll(retry.Body)
	require.NoError(t, err)
	require.Equal(t, rewritten, got)
	cloned, err := retry.GetBody()
	require.NoError(t, err)
	gotAgain, err := io.ReadAll(cloned)
	require.NoError(t, err)
	require.Equal(t, rewritten, gotAgain)
}
