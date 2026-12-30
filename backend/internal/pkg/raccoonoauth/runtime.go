package raccoonoauth

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// RuntimeID reproduces the desktop runtime heartbeat identifier
// (runtimeHeartbeat.js runtimeId): HMAC-SHA256 keyed by the lowercased
// account user_info.uuid over the 5-minute clock window, truncated to 16
// bytes and formatted as a version-8/variant RFC 4122 UUID. This is the only
// HMAC-derived header in Raccoon desktop traffic and authenticates the
// heartbeat request only; chat, image, document, check-in and community
// requests carry no client-side signature.
func RuntimeID(userUUID string, now time.Time) (string, error) {
	key := strings.ToLower(strings.TrimSpace(userUUID))
	if key == "" {
		return "", fmt.Errorf("runtime id requires user_info.uuid")
	}
	window := now.UnixMilli() / 300000
	if now.UnixMilli() < 0 {
		window = -((-now.UnixMilli() + 299999) / 300000)
	}
	mac := hmac.New(sha256.New, []byte(key))
	_, _ = mac.Write([]byte(strconv.FormatInt(window, 10)))
	digest := mac.Sum(nil)[:16]
	digest[6] = (digest[6] & 0x0f) | 0x80
	digest[8] = (digest[8] & 0x3f) | 0x80
	encoded := hex.EncodeToString(digest)
	return encoded[0:8] + "-" + encoded[8:12] + "-" + encoded[12:16] + "-" + encoded[16:20] + "-" + encoded[20:32], nil
}
