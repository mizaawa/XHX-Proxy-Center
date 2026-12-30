package raccoonoauth

import (
	"bytes"
	"encoding/json"
	"fmt"

	"github.com/Wei-Shaw/sub2api/internal/pkg/apicompat"
)

// PreparedRequest is the explicit boundary between inbound protocols and the
// native Chat endpoint. Notices describe semantics the upstream cannot provide;
// they contain field names only, never request values or credentials.
type PreparedRequest struct {
	Body    []byte
	Notices []string
}

// PrepareRequest uses Sub2API's bridges rather than a second tool/SSE dialect.
// Raw Chat is kept raw, retaining unknown vendor fields and large JSON numbers.
// Like the existing CN Responses adapter it is stateless: conversation is an
// error; previous_response_id/store are removed, and full history must be sent.
func PrepareRequest(protocol string, raw []byte) (*PreparedRequest, error) {
	return PrepareRequestWithOptions(protocol, raw, nil)
}

// PrepareRequestWithOptions applies per-account catalog capabilities before
// encoding the native Chat request. A nil options value uses the built-in 1.3.9
// catalog table and hosted max_tokens fallback.
func PrepareRequestWithOptions(protocol string, raw []byte, opts *PrepareOptions) (*PreparedRequest, error) {
	var root map[string]json.RawMessage
	if json.Unmarshal(raw, &root) != nil || root == nil {
		return nil, fmt.Errorf("request must be a JSON object")
	}
	out := &PreparedRequest{}
	var chat *apicompat.ChatCompletionsRequest
	var err error
	switch protocol {
	case "chat":
		out.Body, err = normalizeChatRequest(raw, root, opts)
	case "responses":
		if v := root["conversation"]; len(v) > 0 && !bytes.Equal(bytes.TrimSpace(v), []byte("null")) {
			return nil, fmt.Errorf("conversation is unsupported on the stateless Raccoon endpoint; send full input history")
		}
		for _, field := range []string{"previous_response_id", "store", "prompt_cache_key", "prompt_cache_options", "metadata"} {
			if v := root[field]; len(v) > 0 && !bytes.Equal(bytes.TrimSpace(v), []byte("null")) {
				out.Notices = append(out.Notices, field+": not forwarded to stateless Chat upstream")
			}
		}
		var request apicompat.ResponsesRequest
		if err = json.Unmarshal(raw, &request); err == nil {
			chat, err = apicompat.ResponsesToChatCompletionsRequest(&request)
		}
	case "anthropic":
		var request apicompat.AnthropicRequest
		if err = json.Unmarshal(raw, &request); err == nil {
			chat, err = apicompat.AnthropicToChatCompletionsRequestWithMinOutputTokens(&request, 1)
			if err == nil {
				chat.ReasoningEffort = MessagesReasoningEffort(&request)
			}
		}
		// Anthropic identity/cache metadata is not a Chat auth/device signature.
		for _, field := range []string{"metadata", "cache_control"} {
			if v := root[field]; len(v) > 0 && !bytes.Equal(bytes.TrimSpace(v), []byte("null")) {
				out.Notices = append(out.Notices, field+": no native Chat equivalent")
			}
		}
	default:
		return nil, fmt.Errorf("unsupported inbound protocol")
	}
	if err != nil {
		return nil, err
	}
	if chat != nil {
		out.Body, err = json.Marshal(chat)
		if err != nil {
			return nil, err
		}
		var fields map[string]json.RawMessage
		if err = json.Unmarshal(out.Body, &fields); err == nil {
			out.Body, err = normalizeChatRequest(out.Body, fields, opts)
		}
		if err != nil {
			return nil, err
		}
	}
	out.Body, err = PrepareChatAttachments(out.Body)
	if err != nil {
		return nil, err
	}
	return out, nil
}
