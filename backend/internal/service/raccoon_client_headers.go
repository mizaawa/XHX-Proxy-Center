package service

import (
	"net/http"
	"os"
	"runtime"
	"strings"
)

// The official desktop client 1.3.9 ("@raccoon/office-desktop") runs chat
// traffic through box-agent 1.0.10: an openai-python 2.8.0 client on bundled
// CPython 3.12. Every chat request carries that client identity plus the
// per-request correlation headers (X-RACCOON-Session-ID / -Turn-ID / -Title;
// ordinary main-chat turns leave -Call-Kind empty). The Raccoon gateway treats
// traffic without the desktop identity as a bare third-party caller. Reproduce
// the same stable values here so outbound requests match the official client
// shape; no device id is fabricated and no account-specific client fingerprint
// is claimed.
const (
	raccoonDesktopClientName    = "@raccoon/office-desktop"
	raccoonDesktopClientVersion = "v1.3.9"
	raccoonDesktopClientChannel = "official"
	raccoonDesktopSDKVersion    = "2.8.0"
	raccoonDesktopPythonVersion = "3.12.16"

	// Electron/renderer HTTP requests (check-in local_turn calls and other
	// workbench fetches) use the desktop workbench identity profile rather than
	// the box-agent LLM profile.
	raccoonRendererClientName    = "raccoon-work"
	raccoonRendererClientVersion = "1.3.9"
	raccoonRendererClientPage    = "background"
)

func applyRaccoonRendererHeaders(req *http.Request) {
	if req == nil {
		return
	}
	headers := req.Header
	headers.Set("X-Client-Name", raccoonRendererClientName)
	headers.Set("X-Client-Platform", "desktop-"+raccoonDesktopOS())
	headers.Set("X-Client-Version", raccoonRendererClientVersion)
	headers.Set("X-Client-Page", raccoonRendererClientPage)
}

// The desktop renderer's generic fetchWithAuth sends JSON content type, the
// browser Accept default, the headerAdapter language value and the workbench
// identity. The renderer clientInfo has no deviceId, so no device id is sent.
func applyRaccoonPointsHeaders(req *http.Request) {
	if req == nil {
		return
	}
	req.Header.Set("Accept", "*/*")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Raccoon-Language", "zh")
	applyRaccoonRendererHeaders(req)
}

func raccoonDesktopOS() string {
	switch runtime.GOOS {
	case "linux":
		return "linux"
	case "darwin":
		return "macos"
	case "windows":
		return "windows"
	default:
		return "unknown"
	}
}

func raccoonDesktopArch() string {
	switch runtime.GOARCH {
	case "amd64":
		return "x64"
	case "arm64":
		return "arm64"
	case "386":
		return "x86"
	case "arm":
		return "arm"
	default:
		return "unknown"
	}
}

func raccoonStainlessOS() string {
	switch runtime.GOOS {
	case "linux":
		return "Linux"
	case "darwin":
		return "MacOS"
	case "windows":
		return "Windows"
	case "freebsd":
		return "FreeBSD"
	case "openbsd":
		return "OpenBSD"
	default:
		return "Unknown"
	}
}

// raccoonStainlessArch mirrors openai-python's platform.machine() mapping.
func raccoonStainlessArch() string {
	switch runtime.GOARCH {
	case "amd64":
		if runtime.GOOS == "windows" {
			return "other:amd64"
		}
		return "x64"
	case "arm64":
		return "arm64"
	case "386":
		return "x32"
	case "arm":
		return "arm"
	default:
		return "unknown"
	}
}

// raccoonClientOSVersion returns the host kernel release the way the Electron
// box-agent computes os.release() on Linux. Empty means "omit" (the header is
// optional and the official client does not send it without a real value).
func raccoonClientOSVersion() string {
	if runtime.GOOS != "linux" {
		return ""
	}
	raw, err := os.ReadFile("/proc/sys/kernel/osrelease")
	if err != nil {
		return ""
	}
	value := strings.TrimSpace(string(raw))
	if value == "" || len(value) > 128 {
		return ""
	}
	for i := 0; i < len(value); i++ {
		if value[i] < 0x20 || value[i] > 0x7e {
			return ""
		}
	}
	return value
}

// applyRaccoonClientHeaders stamps the official box-agent OpenAI SDK client
// identity on a Raccoon chat request. It must run after generic defaults and
// account header overrides so the protocol identity is not clobbered by an
// unrelated default user agent.
func applyRaccoonClientHeaders(req *http.Request) {
	if req == nil {
		return
	}
	headers := req.Header
	headers.Set("User-Agent", "AsyncOpenAI/Python "+raccoonDesktopSDKVersion)
	headers.Set("X-Stainless-Lang", "python")
	headers.Set("X-Stainless-Package-Version", raccoonDesktopSDKVersion)
	headers.Set("X-Stainless-OS", raccoonStainlessOS())
	headers.Set("X-Stainless-Arch", raccoonStainlessArch())
	headers.Set("X-Stainless-Runtime", "CPython")
	headers.Set("X-Stainless-Runtime-Version", raccoonDesktopPythonVersion)
	headers.Set("X-Stainless-Async", "async:asyncio")
	headers.Set("X-Stainless-Retry-Count", "0")
	headers.Set("X-Stainless-Raw-Response", "raw")
	headers.Set("X-Stainless-Read-Timeout", "1200.0")
	headers.Set("X-Client-Name", raccoonDesktopClientName)
	headers.Set("X-Client-Platform", "desktop-"+raccoonDesktopOS()+"-"+raccoonDesktopArch())
	headers.Set("X-Client-Version", raccoonDesktopClientVersion)
	headers.Set("X-Client-Channel", raccoonDesktopClientChannel)
	if version := raccoonClientOSVersion(); version != "" {
		headers.Set("X-Client-OS-Version", version)
	} else {
		headers.Del("X-Client-OS-Version")
	}
}
