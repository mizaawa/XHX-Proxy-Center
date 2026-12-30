package service

import (
	"bytes"
	"io"
	"net/http"
	"strings"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// Raccoon accepts max_tokens first. Only when the upstream explicitly rejects
// that parameter in favor of max_completion_tokens does the official client
// retry once and remember the binding per (api_base, model) for later requests.
func raccoonTokenLimitBindingKey(targetURL, model string) string {
	return strings.TrimSpace(targetURL) + "|" + strings.TrimSpace(model)
}

func (s *OpenAIGatewayService) hasRaccoonMaxCompletionBinding(targetURL, model string) bool {
	if s == nil {
		return false
	}
	_, ok := s.raccoonMaxCompletionBindings.Load(raccoonTokenLimitBindingKey(targetURL, model))
	return ok
}

func (s *OpenAIGatewayService) rememberRaccoonMaxCompletionBinding(targetURL, model string) {
	if s == nil {
		return
	}
	s.raccoonMaxCompletionBindings.Store(raccoonTokenLimitBindingKey(targetURL, model), struct{}{})
}

func raccoonBodyModel(body []byte) string {
	return strings.TrimSpace(gjson.GetBytes(body, "model").String())
}

func raccoonRetryRequestWithBody(req *http.Request, body []byte) *http.Request {
	retry := req.Clone(req.Context())
	retry.Body = io.NopCloser(bytes.NewReader(body))
	retry.ContentLength = int64(len(body))
	retry.GetBody = func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(body)), nil
	}
	return retry
}

// rewriteRaccoonMaxTokensToCompletion moves a positive max_tokens value to
// max_completion_tokens. It returns false when the body has nothing to move.
func rewriteRaccoonMaxTokensToCompletion(body []byte) ([]byte, bool) {
	raw := gjson.GetBytes(body, "max_tokens")
	if !raw.Exists() || raw.Type != gjson.Number || raw.Int() <= 0 {
		return body, false
	}
	rewritten, err := sjson.SetRawBytes(body, "max_completion_tokens", []byte(raw.Raw))
	if err != nil {
		return body, false
	}
	rewritten, err = sjson.DeleteBytes(rewritten, "max_tokens")
	if err != nil {
		return body, false
	}
	return rewritten, true
}

func raccoonUnsupportedMaxTokensError(body []byte) bool {
	if len(body) == 0 || !gjson.ValidBytes(body) {
		return false
	}
	code := strings.TrimSpace(gjson.GetBytes(body, "error.code").String())
	if code == "" {
		code = strings.TrimSpace(gjson.GetBytes(body, "code").String())
	}
	if code != "unsupported_parameter" {
		return false
	}
	param := strings.TrimSpace(gjson.GetBytes(body, "error.param").String())
	if param == "" {
		param = strings.TrimSpace(gjson.GetBytes(body, "param").String())
	}
	if param != "max_tokens" {
		return false
	}
	message := gjson.GetBytes(body, "error.message").String()
	if message == "" {
		message = gjson.GetBytes(body, "message").String()
	}
	return strings.Contains(strings.ToLower(message), "max_completion_tokens")
}

// peekRaccoonUnsupportedMaxTokens inspects a 400 error body and restores the
// response stream for the normal error path when no retry applies.
func peekRaccoonUnsupportedMaxTokens(resp *http.Response) (bool, error) {
	if resp == nil || resp.StatusCode != http.StatusBadRequest || resp.Body == nil {
		return false, nil
	}
	peeked, err := io.ReadAll(io.LimitReader(resp.Body, raccoonAuthRejectionPeekLimit))
	if err != nil {
		resp.Body = &prefixedReadCloser{Reader: io.MultiReader(bytes.NewReader(peeked), resp.Body), Closer: resp.Body}
		return false, err
	}
	if raccoonUnsupportedMaxTokensError(peeked) {
		return true, nil
	}
	resp.Body = &prefixedReadCloser{Reader: io.MultiReader(bytes.NewReader(peeked), resp.Body), Closer: resp.Body}
	return false, nil
}
