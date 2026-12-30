package service

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"hash"
	"net/http"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"github.com/tidwall/gjson"
)

const (
	raccoonSessionIDHeader = "X-RACCOON-Session-ID"
	raccoonTurnIDHeader    = "X-RACCOON-Turn-ID"
	raccoonCallKindHeader  = "X-RACCOON-Call-Kind"
	raccoonTitleHeader     = "X-RACCOON-Title"
)

// raccoonConversationIDs are stable affinity identifiers for the upstream
// prefix cache. They are derived from the caller, account and conversation
// shape, so a restarted gateway keeps hitting the same cache entries.
type raccoonConversationIDs struct {
	Session string
	Turn    string
}

func raccoonIdentifier(value string) string {
	value = strings.TrimSpace(value)
	if value == "" || len(value) > 256 {
		return ""
	}
	for i := 0; i < len(value); i++ {
		if value[i] < 0x21 || value[i] > 0x7e {
			return ""
		}
	}
	return value
}

func raccoonHeaderIdentifier(headers http.Header, names ...string) string {
	for _, name := range names {
		if value := raccoonIdentifier(headers.Get(name)); value != "" {
			return value
		}
	}
	return ""
}

func raccoonCodexMetadataIdentifier(headers http.Header, field string) string {
	raw := headers.Get("X-Codex-Turn-Metadata")
	if raw == "" || len(raw) > 16384 {
		return ""
	}
	var metadata map[string]json.RawMessage
	if json.Unmarshal([]byte(raw), &metadata) != nil {
		return ""
	}
	var value string
	if json.Unmarshal(metadata[field], &value) != nil {
		return ""
	}
	return raccoonIdentifier(value)
}

func raccoonExplicitSession(headers http.Header, root gjson.Result) string {
	if value := raccoonHeaderIdentifier(headers,
		raccoonSessionIDHeader, "X-Conversation-ID", "Ah-Thread-Id", claudeCodeSessionHeader,
		"session_id", "conversation_id", "X-OpenCode-Session", "X-Session-ID",
		"X-Session-Affinity", "Session-ID", "Conversation-ID",
	); value != "" {
		return value
	}
	if value := raccoonCodexMetadataIdentifier(headers, "session_id"); value != "" {
		return value
	}
	for _, path := range []string{"session_id", "conversation_id", "metadata.session_id", "metadata.conversation_id"} {
		if id := raccoonIdentifier(root.Get(path).Str); id != "" {
			return id
		}
	}
	userID := root.Get("metadata.user_id").Str
	if parsed := ParseMetadataUserID(userID); parsed != nil {
		if id := raccoonIdentifier(parsed.SessionID); id != "" {
			return id
		}
	}
	if strings.HasPrefix(strings.TrimSpace(userID), "{") && gjson.Valid(userID) {
		if id := raccoonIdentifier(gjson.Get(userID, "session_id").Str); id != "" {
			return id
		}
	}
	return raccoonIdentifier(root.Get("prompt_cache_key").Str)
}

// Resolve before protocol conversion: Responses and Messages may lose session
// metadata on the way to native Chat. UA, request IDs and turn IDs are not
// conversation boundaries. Only the digest is retained for subsequent attempts.
func raccoonAffinitySeed(headers http.Header, body []byte, keyID int64) (string, bool) {
	root := openAIRequestPayloadView(body)
	h := sha256.New()
	if keyID > 0 {
		writeRaccoonHashField(h, "api-key-id", []byte(strconv.FormatInt(keyID, 10)))
	} else {
		// Direct callers without an authenticated gateway context (e.g. admin probes).
		for _, name := range []string{"Authorization", "X-Api-Key"} {
			if value := strings.TrimSpace(headers.Get(name)); value != "" {
				writeRaccoonHashField(h, name, []byte(value))
			}
		}
	}
	if id := strings.TrimSpace(headers.Get("X-Client-ID")); id != "" {
		writeRaccoonHashField(h, "client-id", []byte(id))
	}
	for _, field := range []string{"user", "metadata.user_id"} {
		if user := root.Get(field); user.Exists() && user.Type != gjson.Null {
			writeRaccoonHashField(h, field, canonicalRaccoonJSON([]byte(user.Raw)))
		}
	}
	explicit := raccoonExplicitSession(headers, root)
	if explicit != "" {
		writeRaccoonHashField(h, "session", []byte(explicit))
	} else if hasOpenAIContentSessionUserAnchor(body) {
		// Include model, system/developer prefix, tools and the first user message,
		// never later turns. Anthropic's top-level system is outside the OpenAI seed.
		if system := root.Get("system"); system.Exists() {
			writeRaccoonHashField(h, "system", canonicalRaccoonJSON([]byte(system.Raw)))
		}
		fields, _, ok := scanOpenAISessionRootFields(body)
		// Responses clients commonly send input as a string on turn one and as
		// a message array on later turns. Use the same first-user anchor for both.
		if fields.input.Type == gjson.String && !fields.messages.Exists() {
			fields.input = gjson.Parse(`[{"role":"user","content":` + fields.input.Raw + `}]`)
		}
		if wrote, valid := writeOpenAIContentSessionSeedFromFields(h, fields, contentSessionSeedPrefix); !ok || !wrote || !valid {
			writeRaccoonHashField(h, "request", canonicalRaccoonJSON(body))
		}
	} else if len(body) > 0 {
		// Do not put all unanchored tool-only requests for a model in one session.
		writeRaccoonHashField(h, "request", canonicalRaccoonJSON(body))
	} else {
		return "", false
	}
	return "raccoon:v2:" + hex.EncodeToString(h.Sum(nil)), explicit != ""
}

func raccoonExplicitTurn(headers http.Header) string {
	if value := raccoonHeaderIdentifier(headers,
		raccoonTurnIDHeader,
		"X-Conversation-Request-ID",
		"Ah-Trace-Id",
		"X-Turn-ID",
	); value != "" {
		return value
	}
	return raccoonCodexMetadataIdentifier(headers, "turn_id")
}

func canonicalRaccoonJSON(raw []byte) []byte {
	if len(raw) == 0 {
		return raw
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value any
	if decoder.Decode(&value) != nil {
		return raw
	}
	canonical, err := json.Marshal(value)
	if err != nil {
		return raw
	}
	return canonical
}

func writeRaccoonHashField(digest hash.Hash, name string, value []byte) {
	var length [8]byte
	binary.BigEndian.PutUint64(length[:], uint64(len(name)))
	_, _ = digest.Write(length[:])
	_, _ = digest.Write([]byte(name))
	binary.BigEndian.PutUint64(length[:], uint64(len(value)))
	_, _ = digest.Write(length[:])
	_, _ = digest.Write(value)
}

func raccoonMessageRole(raw json.RawMessage) string {
	var message struct {
		Role string `json:"role"`
	}
	if json.Unmarshal(raw, &message) != nil {
		return ""
	}
	return message.Role
}

func raccoonDerivedUUID(name string) string {
	return uuid.NewSHA1(uuid.NameSpaceURL, []byte("sub2api/raccoon/"+name)).String()
}

func deriveRaccoonConversationIDs(account *Account, inbound http.Header, body []byte) raccoonConversationIDs {
	seed, _ := raccoonAffinitySeed(inbound, body, 0)
	return raccoonConversationIDsForSeed(account, inbound, body, seed)
}

func raccoonConversationIDsForSeed(account *Account, inbound http.Header, body []byte, seed string) raccoonConversationIDs {
	var ids raccoonConversationIDs
	if account == nil || !account.IsRaccoon() {
		return ids
	}
	var payload struct {
		Messages []json.RawMessage `json:"messages"`
	}
	_ = json.Unmarshal(body, &payload)
	if inbound == nil {
		inbound = make(http.Header)
	}

	session := sha256.New()
	writeRaccoonHashField(session, "provider", []byte("raccoon"))
	writeRaccoonHashField(session, "account", []byte(strconv.FormatInt(account.ID, 10)))
	writeRaccoonHashField(session, "org", []byte(strings.TrimSpace(account.GetCredential("office_org_name")+"|"+account.GetCredential("office_org_role"))))
	writeRaccoonHashField(session, "identity", []byte(account.GetCredential("office_identity")))
	writeRaccoonHashField(session, "affinity", []byte(seed))
	sessionKey := session.Sum(nil)
	ids.Session = raccoonDerivedUUID(string(sessionKey))

	turn := sha256.New()
	writeRaccoonHashField(turn, "session", sessionKey)
	if explicit := raccoonExplicitTurn(inbound); explicit != "" {
		writeRaccoonHashField(turn, "turn", []byte(explicit))
	} else {
		lastUser := -1
		for i, message := range payload.Messages {
			if raccoonMessageRole(message) == "user" {
				lastUser = i
			}
		}
		if lastUser >= 0 {
			for _, message := range payload.Messages[:lastUser+1] {
				writeRaccoonHashField(turn, "message", canonicalRaccoonJSON(message))
			}
		} else {
			writeRaccoonHashField(turn, "request", canonicalRaccoonJSON(body))
		}
	}
	ids.Turn = raccoonDerivedUUID(string(turn.Sum(nil)))
	return ids
}

const raccoonDefaultRequestTitle = "Box-Agent"

var raccoonAllowedCallKinds = map[string]struct{}{
	"title_generate":         {},
	"context_summary":        {},
	"utility":                {},
	"subagent_step":          {},
	"memory_extract":         {},
	"memory_experience":      {},
	"experience_extract":     {},
	"experience_consolidate": {},
}

func raccoonSanitizedHeaderValue(headers http.Header, name string) string {
	if headers == nil {
		return ""
	}
	value := strings.TrimSpace(headers.Get(name))
	if value == "" || len(value) > 256 {
		return ""
	}
	cleaned := strings.Map(func(r rune) rune {
		if r == '\r' || r == '\n' || r == 0 || r < 0x20 && r != '\t' {
			return -1
		}
		return r
	}, value)
	cleaned = strings.TrimSpace(cleaned)
	if cleaned == "" || len(cleaned) > 256 {
		return ""
	}
	return cleaned
}

func raccoonRequestTitle(inbound http.Header) string {
	if title := raccoonSanitizedHeaderValue(inbound, raccoonTitleHeader); title != "" {
		return title
	}
	return raccoonDefaultRequestTitle
}

func raccoonRequestCallKind(inbound http.Header) string {
	kind := raccoonSanitizedHeaderValue(inbound, raccoonCallKindHeader)
	if _, ok := raccoonAllowedCallKinds[kind]; !ok {
		return ""
	}
	return kind
}

func applyRaccoonCorrelationHeaders(req *http.Request, account *Account, inbound http.Header, body []byte, passCallKind bool) {
	if req == nil {
		return
	}
	seed, _ := req.Context().Value(raccoonAffinityKey{}).(string)
	var ids raccoonConversationIDs
	if seed == "" {
		ids = deriveRaccoonConversationIDs(account, inbound, body)
	} else {
		ids = raccoonConversationIDsForSeed(account, inbound, body, seed)
	}
	if ids.Session != "" {
		req.Header.Set(raccoonSessionIDHeader, ids.Session)
	}
	if ids.Turn != "" {
		req.Header.Set(raccoonTurnIDHeader, ids.Turn)
	}
	if ids.Session != "" || ids.Turn != "" {
		req.Header.Set(raccoonTitleHeader, raccoonRequestTitle(inbound))
	}
	if passCallKind {
		if kind := raccoonRequestCallKind(inbound); kind != "" {
			req.Header.Set(raccoonCallKindHeader, kind)
		} else {
			req.Header.Del(raccoonCallKindHeader)
		}
	} else {
		req.Header.Del(raccoonCallKindHeader)
	}
}

func applyRaccoonConversationHeaders(req *http.Request, account *Account, inbound http.Header, body []byte) {
	// 1.3.9 box-agent main-chat turns carry no X-RACCOON-Call-Kind; only
	// utility/background calls stamp a known kind, and every turn carries a
	// title (default "Box-Agent").
	applyRaccoonCorrelationHeaders(req, account, inbound, body, true)
}
