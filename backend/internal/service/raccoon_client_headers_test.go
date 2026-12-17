package service

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRaccoonClientHeadersMatchOfficialDesktopClient(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, RaccoonChatURL, nil)
	req.Header.Set("Authorization", "Bearer fixture-token")
	req.Header.Set("X-Org-Code", "org-fixture")

	applyRaccoonClientHeaders(req)
	h := req.Header

	require.Equal(t, "AsyncOpenAI/Python 2.8.0", h.Get("User-Agent"))
	require.Equal(t, "python", h.Get("X-Stainless-Lang"))
	require.Equal(t, "2.8.0", h.Get("X-Stainless-Package-Version"))
	require.Equal(t, raccoonStainlessOS(), h.Get("X-Stainless-OS"))
	require.Equal(t, raccoonStainlessArch(), h.Get("X-Stainless-Arch"))
	require.Equal(t, "CPython", h.Get("X-Stainless-Runtime"))
	require.Equal(t, "3.12.16", h.Get("X-Stainless-Runtime-Version"))
	require.Equal(t, "async:asyncio", h.Get("X-Stainless-Async"))
	require.Equal(t, "0", h.Get("X-Stainless-Retry-Count"))
	require.Equal(t, "@raccoon/office-desktop", h.Get("X-Client-Name"))
	require.Equal(t, "desktop-"+raccoonDesktopOS()+"-"+raccoonDesktopArch(), h.Get("X-Client-Platform"))
	require.Equal(t, "v1.3.3", h.Get("X-Client-Version"))
	require.Equal(t, "official", h.Get("X-Client-Channel"))

	// Client identity never touches authentication or organization headers.
	require.Equal(t, "Bearer fixture-token", h.Get("Authorization"))
	require.Equal(t, "org-fixture", h.Get("X-Org-Code"))

	// A stale OS version header must not survive a host without one.
	req2 := httptest.NewRequest(http.MethodPost, RaccoonChatURL, nil)
	req2.Header.Set("X-Client-OS-Version", "stale")
	applyRaccoonClientHeaders(req2)
	if raccoonClientOSVersion() == "" {
		require.Empty(t, req2.Header.Get("X-Client-OS-Version"))
	}
}

func TestRaccoonStainlessArchMapping(t *testing.T) {
	// Values mirror openai-python's platform.machine() translation.
	// Guard the current host, since the helper is compiled for runtime.GOARCH.
	require.Contains(t, []string{"x64", "x32", "arm64", "arm", "other:amd64", "unknown"}, raccoonStainlessArch())
}
