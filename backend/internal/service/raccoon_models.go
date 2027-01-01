package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/raccoonoauth"
)

const raccoonModelCatalogURL = RaccoonBaseURL + "/model_catalog?include_upgrade_model_previews=true"

const (
	raccoonCatalogAttemptTimeout = 10 * time.Second
	raccoonCatalogTimeoutRetry   = 500 * time.Millisecond
)

func isRaccoonCatalogTimeout(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) || os.IsTimeout(err) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

func sleepRaccoonCatalogRetry(ctx context.Context) bool {
	timer := time.NewTimer(raccoonCatalogTimeoutRetry)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// fetchRaccoonModelCatalog is an explicit single-account, read-only catalog
// request. It uses the existing credential lifecycle and proxy, never alternate
// accounts/endpoints, default IDs, public-registry enrichment or chat probes.
// A catalog entry is not proof of that account's inference entitlement.
func (s *AccountTestService) fetchRaccoonModelCatalog(ctx context.Context, account *Account) (*UpstreamModelCatalog, error) {
	if s == nil || s.httpUpstream == nil || s.openaiGatewayService == nil {
		return nil, newUpstreamModelSyncConfigError("Raccoon model catalog service is not configured", nil)
	}
	if account == nil || !account.IsRaccoon() || account.Type != AccountTypeOAuth || account.ID <= 0 {
		return nil, newUpstreamModelSyncUnsupportedError("Save a validated Raccoon OAuth account before pulling models", nil)
	}
	if account.ProxyID != nil && account.Proxy == nil {
		return nil, newUpstreamModelSyncConfigError("Configured Raccoon proxy is unavailable", nil)
	}
	timeoutRetried := false
	authRetried := false
	rejectedToken := ""
	lastStatus := 0
	for {
		if err := ctx.Err(); err != nil {
			return nil, newUpstreamModelSyncUpstreamError("Raccoon model catalog request canceled", err)
		}
		attemptCtx, cancel := context.WithTimeout(ctx, raccoonCatalogAttemptTimeout)
		attempt, token, err := s.openaiGatewayService.raccoonDispatchCredential(attemptCtx, account, rejectedToken)
		if err != nil {
			cancel()
			if errors.Is(err, raccoonoauth.ErrRateLimited) || errors.Is(err, raccoonoauth.ErrAccountRestricted) {
				return nil, &UpstreamModelSyncError{Kind: UpstreamModelSyncErrorUpstream, StatusCode: http.StatusTooManyRequests, Message: raccoonoauth.ErrRateLimited.Error()}
			}
			if lastStatus == http.StatusUnauthorized {
				return nil, &UpstreamModelSyncError{Kind: UpstreamModelSyncErrorUpstream, StatusCode: http.StatusUnauthorized, Message: "Raccoon model catalog request failed with HTTP 401; no fallback or further retry was performed"}
			}
			return nil, newUpstreamModelSyncUpstreamError("Raccoon account is unavailable or requires login; check its credentials and status", err)
		}
		key := raccoonAuxiliaryScope(attempt, raccoonModelCatalogURL)
		if s.openaiGatewayService.raccoonAuxiliary.active(key, time.Now()) {
			cancel()
			return nil, &UpstreamModelSyncError{Kind: UpstreamModelSyncErrorUpstream, StatusCode: http.StatusTooManyRequests, Message: raccoonoauth.ErrRateLimited.Error()}
		}
		req, err := http.NewRequestWithContext(attemptCtx, http.MethodGet, raccoonModelCatalogURL, nil)
		if err != nil {
			cancel()
			return nil, newUpstreamModelSyncConfigError("Unable to construct Raccoon model catalog request", err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Accept", "application/json")
		if err := applyRaccoonHeaders(req, attempt); err != nil {
			cancel()
			return nil, newUpstreamModelSyncConfigError("Invalid Raccoon account identity", err)
		}
		// This transport checks the fixed origin and selected proxy and disables redirects.
		resp, err := (raccoonAccountTransport{s.httpUpstream, attempt}).RoundTrip(req)
		if err != nil {
			cancel()
			if !timeoutRetried && ctx.Err() == nil && isRaccoonCatalogTimeout(err) {
				timeoutRetried = true
				if !sleepRaccoonCatalogRetry(ctx) {
					return nil, newUpstreamModelSyncUpstreamError("Raccoon model catalog request canceled", ctx.Err())
				}
				continue
			}
			return nil, newUpstreamModelSyncUpstreamError("Failed to request Raccoon model catalog", err)
		}
		limit := resolveModelsListReadLimit(s.cfg)
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, limit+1))
		_ = resp.Body.Close()
		cancel()
		if readErr != nil {
			if !timeoutRetried && ctx.Err() == nil && isRaccoonCatalogTimeout(readErr) {
				timeoutRetried = true
				if !sleepRaccoonCatalogRetry(ctx) {
					return nil, newUpstreamModelSyncUpstreamError("Raccoon model catalog request canceled", ctx.Err())
				}
				continue
			}
			return nil, newUpstreamModelSyncUpstreamError("Failed to read Raccoon model catalog", readErr)
		}
		if int64(len(body)) > limit {
			return nil, newUpstreamModelSyncUpstreamError("Raccoon model catalog response is too large", nil)
		}
		if raccoonoauth.IsClientRestriction(resp.StatusCode, body) {
			// Preserve existing provider restriction handling; never retry or rotate accounts.
			if _, err := s.openaiGatewayService.cooldownRaccoonRestriction(ctx, attempt, resp.Header); err != nil {
				return nil, newUpstreamModelSyncInternalError("Raccoon restricted this account; failed to persist its cooldown", err)
			}
			return nil, &UpstreamModelSyncError{Kind: UpstreamModelSyncErrorUpstream, StatusCode: http.StatusTooManyRequests, Message: RaccoonRestrictionMessage}
		}
		if raccoonoauth.IsTransientRateLimit(resp.StatusCode, resp.Header, body) {
			s.openaiGatewayService.raccoonAuxiliary.record(ctx, s.openaiGatewayService, attempt, key, resp.Header)
			return nil, &UpstreamModelSyncError{Kind: UpstreamModelSyncErrorUpstream, StatusCode: http.StatusTooManyRequests, Message: raccoonoauth.ErrRateLimited.Error()}
		}
		if raccoonForbiddenResponse(resp.StatusCode, body) {
			return nil, &UpstreamModelSyncError{Kind: UpstreamModelSyncErrorUpstream, StatusCode: resp.StatusCode, Message: RaccoonForbiddenMessage}
		}
		if resp.StatusCode == http.StatusUnauthorized && !authRetried {
			authRetried = true
			rejectedToken = token
			lastStatus = http.StatusUnauthorized
			continue
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return nil, &UpstreamModelSyncError{Kind: UpstreamModelSyncErrorUpstream, StatusCode: resp.StatusCode, Message: fmt.Sprintf("Raccoon model catalog request failed with HTTP %d; no fallback or retry was performed", resp.StatusCode)}
		}
		catalog, err := parseRaccoonModelCatalog(body)
		if err != nil {
			return nil, newUpstreamModelSyncUpstreamError("Raccoon returned an invalid or unsuccessful model catalog", err)
		}
		return catalog, nil
	}
}

type raccoonCatalogEnvelope struct {
	Code *int            `json:"code"`
	Data json.RawMessage `json:"data"`
}

type raccoonCatalogModelRaw struct {
	Name               *string         `json:"name"`
	ModelName          *string         `json:"model_name"`
	Description        string          `json:"description"`
	DisplayDescription string          `json:"display_description"`
	Visible            *bool           `json:"visible"`
	ContextWindow      *int64          `json:"context_window"`
	Tags               json.RawMessage `json:"tags"`
	AbilityLevel       *int64          `json:"ability_level"`
	ReasoningEfforts   json.RawMessage `json:"reasoning_efforts"`
	Params             struct {
		ContextWindow   *int64          `json:"context_window"`
		MaxTokens       *int64          `json:"max_tokens"`
		RaccoonThinking json.RawMessage `json:"raccoon_thinking"`
	} `json:"params"`
}

type raccoonCatalogCategory struct {
	Type         string                   `json:"type"`
	DefaultModel string                   `json:"default_model"`
	Models       []raccoonCatalogModelRaw `json:"models"`
}

type raccoonCatalogPayload struct {
	Categories *[]raccoonCatalogCategory `json:"categories"`
}

func normalizeRaccoonCatalogTags(raw json.RawMessage) []string {
	if len(raw) == 0 {
		return nil
	}
	var values []string
	if json.Unmarshal(raw, &values) != nil {
		return nil
	}
	seen := make(map[string]struct{})
	tags := make([]string, 0, len(values))
	for _, value := range values {
		tag := strings.ToLower(strings.TrimSpace(value))
		if tag == "" || len(tag) > 64 {
			continue
		}
		invalid := false
		for _, r := range tag {
			if r < 0x20 || r == 0x7f {
				invalid = true
				break
			}
		}
		if invalid {
			continue
		}
		if tag == "image" || tag == "image-understanding" {
			tag = "vision"
		}
		if _, ok := seen[tag]; ok {
			continue
		}
		seen[tag] = struct{}{}
		tags = append(tags, tag)
		if len(tags) == 32 {
			break
		}
	}
	return tags
}

func normalizeRaccoonCatalogReasoningEfforts(raw json.RawMessage) []string {
	if len(raw) == 0 {
		return nil
	}
	var declared []string
	if json.Unmarshal(raw, &declared) != nil {
		return nil
	}
	available := []string{"fast", "medium", "high", "xhigh", "max"}
	found := make(map[string]struct{}, len(declared))
	for _, value := range declared {
		found[strings.TrimSpace(value)] = struct{}{}
	}
	result := make([]string, 0, len(available))
	for _, effort := range available {
		if _, ok := found[effort]; ok {
			result = append(result, effort)
		}
	}
	if len(result) == 0 {
		return []string{"fast"}
	}
	return result
}

// parseRaccoonModelCatalog accepts the native categories[].models[] envelope.
// It follows the desktop 1.3.9 normalizer: require code===0 and data.categories,
// select the chat category, prefer model_name over trimmed name, preserve hidden
// entries in metadata for the default model, and validate raccoon_thinking.
// Only visible IDs are advertised in Models; duplicates keep their first entry.
func parseRaccoonModelCatalog(body []byte) (*UpstreamModelCatalog, error) {
	var envelope raccoonCatalogEnvelope
	if err := json.Unmarshal(body, &envelope); err != nil {
		return nil, errors.New("invalid catalog JSON")
	}
	if envelope.Code == nil || *envelope.Code != 0 {
		return nil, errors.New("catalog business error")
	}
	if len(envelope.Data) == 0 || string(envelope.Data) == "null" {
		return nil, errors.New("missing catalog data")
	}
	var payload raccoonCatalogPayload
	if err := json.Unmarshal(envelope.Data, &payload); err != nil || payload.Categories == nil {
		return nil, errors.New("missing or invalid catalog categories")
	}
	var chat *raccoonCatalogCategory
	for i := range *payload.Categories {
		if (*payload.Categories)[i].Type == "chat" {
			chat = &(*payload.Categories)[i]
			break
		}
	}
	if chat == nil {
		return nil, errors.New("catalog has no chat category")
	}
	catalog := &UpstreamModelCatalog{
		Models:          []string{},
		Metadata:        map[string]UpstreamModelMetadata{},
		DiscoverySource: "upstream",
	}
	seen := make(map[string]struct{})
	firstModel := ""
	for _, entry := range chat.Models {
		id := ""
		if entry.ModelName != nil {
			id = *entry.ModelName
		} else if entry.Name != nil {
			id = strings.TrimSpace(*entry.Name)
		}
		if id == "" {
			continue
		}
		if _, exists := seen[id]; exists {
			continue
		}
		seen[id] = struct{}{}
		display := strings.TrimSpace(entry.DisplayDescription)
		if display == "" {
			display = strings.TrimSpace(entry.Description)
		}
		if display == "" {
			display = id
		}
		metadata := UpstreamModelMetadata{
			ID:          id,
			DisplayName: display,
			Description: strings.TrimSpace(entry.Description),
		}
		var contextWindow int64
		if entry.Params.ContextWindow != nil {
			contextWindow = *entry.Params.ContextWindow
		} else if entry.ContextWindow != nil {
			contextWindow = *entry.ContextWindow
		}
		if contextWindow > 0 {
			metadata.ContextWindow = contextWindow
		}
		if entry.Params.MaxTokens != nil && *entry.Params.MaxTokens > 0 {
			metadata.MaxOutputTokens = *entry.Params.MaxTokens
		}
		if capability, err := raccoonoauth.ParseRaccoonThinking(entry.Params.RaccoonThinking); err == nil {
			metadata.RaccoonThinking = capability
		}
		if entry.Tags != nil {
			if tags := normalizeRaccoonCatalogTags(entry.Tags); len(tags) > 0 {
				metadata.Tags = tags
			}
		}
		if entry.ReasoningEfforts != nil {
			if efforts := normalizeRaccoonCatalogReasoningEfforts(entry.ReasoningEfforts); len(efforts) > 0 {
				metadata.ReasoningEfforts = efforts
			}
		}
		metadata.AbilityLevel = 1
		if entry.AbilityLevel != nil && *entry.AbilityLevel > 0 && *entry.AbilityLevel <= (1<<53-1) {
			metadata.AbilityLevel = int(*entry.AbilityLevel)
		}
		if firstModel == "" {
			firstModel = id
		}
		catalog.Metadata[id] = metadata
		if entry.Visible == nil || *entry.Visible {
			catalog.Models = append(catalog.Models, id)
		}
	}
	if len(catalog.Metadata) == 0 {
		return nil, errors.New("catalog has no chat models")
	}
	catalog.Models = dedupeAndSortModelIDs(catalog.Models)
	declaredDefault := strings.TrimSpace(chat.DefaultModel)
	if declaredDefault != "" {
		for _, entry := range chat.Models {
			if entry.Name != nil && *entry.Name == declaredDefault {
				if entry.ModelName != nil {
					declaredDefault = *entry.ModelName
				}
				break
			}
		}
	}
	if _, ok := catalog.Metadata[declaredDefault]; ok {
		catalog.DefaultModel = declaredDefault
	} else {
		catalog.DefaultModel = firstModel
	}
	return catalog, nil
}

// raccoonPrepareOptions converts an account's synced Raccoon catalog snapshot
// into per-request preparation overrides.
func raccoonPrepareOptions(account *Account) *raccoonoauth.PrepareOptions {
	opts := &raccoonoauth.PrepareOptions{
		Models:           map[string]raccoonoauth.RaccoonModelOptions{},
		DefaultMaxTokens: raccoonoauth.RaccoonHostedDefaultMaxTokens,
	}
	if account == nil {
		return opts
	}
	snapshot := account.GetUpstreamModelMetadataSnapshot()
	if snapshot == nil {
		return opts
	}
	for id, metadata := range snapshot.Models {
		key := strings.ToLower(strings.TrimSpace(id))
		if key == "" {
			continue
		}
		opts.Models[key] = raccoonoauth.RaccoonModelOptions{
			Thinking:  metadata.RaccoonThinking.Clone(),
			MaxTokens: metadata.MaxOutputTokens,
		}
	}
	return opts
}
