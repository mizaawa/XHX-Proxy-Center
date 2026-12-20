package service

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"hash"
	"net/http"
	"strconv"
	"strings"

	"github.com/google/uuid"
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

type raccoonConversationPayload struct {
	Messages       []json.RawMessage `json:"messages"`
	User           json.RawMessage   `json:"user"`
	SessionID      string            `json:"session_id"`
	ConversationID string            `json:"conversation_id"`
	PromptCacheKey string            `json:"prompt_cache_key"`
	Metadata       json.RawMessage   `json:"metadata"`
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

func raccoonMetadataString(metadata json.RawMessage, field string) string {
	if len(metadata) == 0 {
		return ""
	}
	var object map[string]json.RawMessage
	if json.Unmarshal(metadata, &object) != nil {
		return ""
	}
	var value string
	if json.Unmarshal(object[field], &value) != nil {
		return ""
	}
	return raccoonIdentifier(value)
}

func raccoonMetadataUserSession(metadata json.RawMessage) string {
	if len(metadata) == 0 {
		return ""
	}
	var user string
	if json.Unmarshal(metadata, &user) != nil {
		return ""
	}
	user = strings.TrimSpace(user)
	if strings.HasPrefix(user, "{") {
		return raccoonMetadataString(json.RawMessage(user), "session_id")
	}
	device, session, ok := strings.Cut(strings.TrimPrefix(user, "user_"), "_account__session_")
	if !ok || len(device) != 64 {
		return ""
	}
	for i := 0; i < len(device); i++ {
		c := device[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') && (c < 'A' || c > 'F') {
			return ""
		}
	}
	return raccoonIdentifier(session)
}

func raccoonExplicitSession(headers http.Header, body raccoonConversationPayload) string {
	if value := raccoonHeaderIdentifier(headers,
		raccoonSessionIDHeader,
		"X-Conversation-ID",
		"Ah-Thread-Id",
		"X-OpenCode-Session",
		"X-Session-ID",
		"X-Session-Affinity",
		"Session-ID",
		"Session-Id",
	); value != "" {
		return value
	}
	if value := raccoonCodexMetadataIdentifier(headers, "session_id"); value != "" {
		return value
	}
	for _, value := range []string{body.SessionID, body.ConversationID} {
		if value = raccoonIdentifier(value); value != "" {
			return value
		}
	}
	for _, field := range []string{"session_id", "conversation_id"} {
		if value := raccoonMetadataString(body.Metadata, field); value != "" {
			return value
		}
	}
	if value := raccoonMetadataUserSession(body.Metadata); value != "" {
		return value
	}
	if value := raccoonIdentifier(body.PromptCacheKey); value != "" {
		return value
	}
	return ""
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
	var ids raccoonConversationIDs
	if account == nil || !account.IsRaccoon() {
		return ids
	}
	var payload raccoonConversationPayload
	_ = json.Unmarshal(body, &payload)
	if inbound == nil {
		inbound = make(http.Header)
	}

	session := sha256.New()
	writeRaccoonHashField(session, "provider", []byte("raccoon"))
	writeRaccoonHashField(session, "account", []byte(strconv.FormatInt(account.ID, 10)))
	writeRaccoonHashField(session, "org", []byte(strings.TrimSpace(account.GetCredential("office_org_name")+"|"+account.GetCredential("office_org_role"))))
	writeRaccoonHashField(session, "identity", []byte(account.GetCredential("office_identity")))
	for _, name := range []string{"Authorization", "X-Api-Key", "X-Client-Id"} {
		if value := strings.TrimSpace(inbound.Get(name)); value != "" {
			writeRaccoonHashField(session, name, []byte(value))
		}
	}
	if len(payload.User) > 0 {
		writeRaccoonHashField(session, "user", canonicalRaccoonJSON(payload.User))
	}
	if explicit := raccoonExplicitSession(inbound, payload); explicit != "" {
		writeRaccoonHashField(session, "session", []byte(explicit))
	} else {
		if client := strings.TrimSpace(inbound.Get("User-Agent")); client != "" {
			writeRaccoonHashField(session, "client", []byte(client))
		}
		var firstUser []byte
		for _, message := range payload.Messages {
			if raccoonMessageRole(message) == "user" {
				firstUser = canonicalRaccoonJSON(message)
				break
			}
		}
		if len(firstUser) > 0 {
			writeRaccoonHashField(session, "first-user", firstUser)
		} else {
			writeRaccoonHashField(session, "request", canonicalRaccoonJSON(body))
		}
	}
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

func applyRaccoonConversationHeaders(req *http.Request, account *Account, inbound http.Header, body []byte) {
	if req == nil {
		return
	}
	ids := deriveRaccoonConversationIDs(account, inbound, body)
	if ids.Session != "" {
		req.Header.Set(raccoonSessionIDHeader, ids.Session)
	}
	if ids.Turn != "" {
		req.Header.Set(raccoonTurnIDHeader, ids.Turn)
	}
	if ids.Session != "" || ids.Turn != "" {
		// Every official main-chat request carries the call kind; the gateway
		// uses it alongside the session pair to classify the request.
		req.Header.Set(raccoonCallKindHeader, raccoonCallKindMainChat)
	}
}
