package raccoonoauth

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf16"
)

const DesktopIdentityFile = "desktop-device-identity.json"

var (
	ErrDesktopIdentity = errors.New("invalid desktop identity; existing file preserved")
	ErrDesktopPlatform = errors.New("unsupported desktop platform")
)

// DesktopIdentity is an installation identifier, not an authentication proof.
// Keep it in the gateway's own data directory, never in the installed app's data.
type DesktopIdentity struct {
	SchemaVersion  int    `json:"schemaVersion"`
	ClientDeviceID string `json:"clientDeviceId"`
	CreatedAt      string `json:"createdAt"`
}

// DesktopEnvironment supplies real metadata for this installation. Platform
// uses Node's names (win32/darwin/linux), as the desktop 1.2.9 implementation does.
// These fields do not grant account permissions or complete provider challenges.
type DesktopEnvironment struct {
	Platform, AppVersion, Hostname, OSRelease string
}

type DesktopDeviceMetadata struct {
	ClientDeviceID string `json:"clientDeviceId"`
	ClientPlatform string `json:"clientPlatform"`
	ClientVersion  string `json:"clientVersion"`
	DeviceName     string `json:"deviceName"`
	OS             string `json:"os"`
	OSVersion      string `json:"osVersion"`
}

func (id DesktopIdentity) valid() bool {
	if id.SchemaVersion != 1 || strings.TrimSpace(id.ClientDeviceID) == "" || len(id.ClientDeviceID) > 256 {
		return false
	}
	_, err := time.Parse(time.RFC3339Nano, id.CreatedAt)
	return err == nil
}

func readDesktopIdentity(path string) (DesktopIdentity, error) {
	var id DesktopIdentity
	info, err := os.Lstat(path)
	if err != nil {
		return id, err
	}
	if !info.Mode().IsRegular() || info.Size() > 16384 {
		return id, ErrDesktopIdentity
	}
	f, err := os.Open(path)
	if err != nil {
		return id, err
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, 16385))
	if err != nil {
		return id, err
	}
	if len(data) > 16384 || json.Unmarshal(data, &id) != nil || !id.valid() {
		return DesktopIdentity{}, ErrDesktopIdentity
	}
	return id, nil
}

// LoadOrCreateDesktopIdentity reproduces randomUUID + persisted schemaVersion,
// clientDeviceId and ISO creation time. Repeated calls and concurrent processes
// reuse the first identity. No hardware identifier, stored account or browser
// fingerprint is read. Corruption fails closed instead of silently rotating ID.
// Publishing via a hard link makes a complete file visible atomically without
// replacing a concurrent writer; filesystems without that support return error.
func LoadOrCreateDesktopIdentity(dataDir string) (DesktopIdentity, error) {
	var empty DesktopIdentity
	if strings.TrimSpace(dataDir) == "" {
		return empty, ErrDesktopIdentity
	}
	if err := os.MkdirAll(dataDir, 0700); err != nil {
		return empty, err
	}
	path := filepath.Join(dataDir, DesktopIdentityFile)
	existing, err := readDesktopIdentity(path)
	if err == nil {
		return existing, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return empty, err
	}
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return empty, err
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	h := hex.EncodeToString(b[:])
	id := DesktopIdentity{
		SchemaVersion:  1,
		ClientDeviceID: h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:],
		CreatedAt:      time.Now().UTC().Format("2006-01-02T15:04:05.000Z"),
	}
	data, err := json.MarshalIndent(id, "", "  ")
	if err != nil {
		return empty, err
	}
	temp, err := os.CreateTemp(dataDir, ".desktop-identity-*")
	if err != nil {
		return empty, err
	}
	defer func() { _ = os.Remove(temp.Name()) }()
	if _, err := temp.Write(append(data, '\n')); err != nil {
		_ = temp.Close()
		return empty, err
	}
	if err := temp.Sync(); err != nil {
		_ = temp.Close()
		return empty, err
	}
	if err := temp.Close(); err != nil {
		return empty, err
	}
	if err := os.Link(temp.Name(), path); err != nil {
		if errors.Is(err, os.ErrExist) {
			return readDesktopIdentity(path)
		}
		return empty, fmt.Errorf("persist desktop identity: %w", err)
	}
	return readDesktopIdentity(path)
}

func jsWhitespace(r rune) bool {
	switch r {
	case '\t', '\n', '\v', '\f', '\r', ' ', '\u00a0', '\u1680', '\u2028', '\u2029', '\u202f', '\u205f', '\u3000', '\ufeff':
		return true
	}
	return r >= '\u2000' && r <= '\u200a'
}

func sanitizeDesktopDeviceName(hostname string) string {
	// Same ASCII-control replacement and ECMAScript whitespace set as 1.2.9.
	// unicode.IsSpace is intentionally not used: JS does not trim U+0085.
	var out strings.Builder
	space := false
	for _, r := range hostname {
		if r <= 0x1f || r == 0x7f {
			r = ' '
		}
		if jsWhitespace(r) {
			space = out.Len() > 0
			continue
		}
		if space {
			_ = out.WriteByte(' ')
			space = false
		}
		_, _ = out.WriteRune(r)
	}
	normalized := out.String()
	if normalized == "" {
		return "Desktop"
	}
	units := utf16.Encode([]rune(normalized))
	if len(units) > 120 {
		units = units[:120]
	}
	// A lone surrogate at JS's slice boundary becomes U+FFFD in Go, matching
	// the value obtained when encoding/json reads the native JSON result.
	return string(utf16.Decode(units))
}

func BuildDesktopDeviceMetadata(id DesktopIdentity, env DesktopEnvironment) (DesktopDeviceMetadata, error) {
	var clientPlatform, operatingSystem string
	switch env.Platform {
	case "win32":
		clientPlatform, operatingSystem = "desktop-windows", "windows"
	case "darwin":
		clientPlatform, operatingSystem = "desktop-macos", "macos"
	case "linux":
		clientPlatform, operatingSystem = "desktop-linux", "linux"
	default:
		return DesktopDeviceMetadata{}, ErrDesktopPlatform
	}
	if !id.valid() {
		return DesktopDeviceMetadata{}, ErrDesktopIdentity
	}
	return DesktopDeviceMetadata{
		ClientDeviceID: id.ClientDeviceID, ClientPlatform: clientPlatform,
		ClientVersion: env.AppVersion, DeviceName: sanitizeDesktopDeviceName(env.Hostname),
		OS: operatingSystem, OSVersion: env.OSRelease,
	}, nil
}

// ConfigRevision is the exact UTF-8 content digest used by boxAgentConfig.js.
// It is not an HMAC, token signature, CAPTCHA proof or request authorization.
func ConfigRevision(content string) string {
	sum := sha256.Sum256([]byte(content))
	return hex.EncodeToString(sum[:])
}
