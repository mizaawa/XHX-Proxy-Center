package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/raccoonoauth"
)

const raccoonModelCatalogURL = RaccoonBaseURL + "/model_catalog"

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
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	token, err := s.openaiGatewayService.getRaccoonAccessToken(ctx, account, "")
	if err != nil {
		return nil, newUpstreamModelSyncUpstreamError("Raccoon account is unavailable or requires login; check its credentials and status", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, raccoonModelCatalogURL, nil)
	if err != nil {
		return nil, newUpstreamModelSyncConfigError("Unable to construct Raccoon model catalog request", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	if err := applyRaccoonHeaders(req, account); err != nil {
		return nil, newUpstreamModelSyncConfigError("Invalid Raccoon account identity", err)
	}
	// This transport checks the fixed origin and selected proxy and disables redirects.
	resp, err := (raccoonAccountTransport{s.httpUpstream, account}).RoundTrip(req)
	if err != nil {
		return nil, newUpstreamModelSyncUpstreamError("Failed to request Raccoon model catalog", err)
	}
	defer func() { _ = resp.Body.Close() }()
	limit := resolveModelsListReadLimit(s.cfg)
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, newUpstreamModelSyncUpstreamError("Failed to read Raccoon model catalog", err)
	}
	if int64(len(body)) > limit {
		return nil, newUpstreamModelSyncUpstreamError("Raccoon model catalog response is too large", nil)
	}
	if raccoonoauth.IsClientRestriction(resp.StatusCode, body) {
		// Preserve existing provider restriction handling; never retry or rotate accounts.
		attempted := snapshotOAuthRefreshAccount(account)
		attempted.Credentials["access_token"] = token
		if _, err := s.openaiGatewayService.quarantineRaccoonRestriction(ctx, attempted); err != nil {
			return nil, newUpstreamModelSyncInternalError("Raccoon restricted this account; failed to persist its paused state", err)
		}
		return nil, &UpstreamModelSyncError{Kind: UpstreamModelSyncErrorUpstream, StatusCode: resp.StatusCode, Message: RaccoonRestrictionMessage}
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

// parseRaccoonModelCatalog accepts the native categories[].models[] envelope.
// Only IDs explicitly returned and not marked hidden are offered. Duplicate IDs
// keep their first visible entry; empty IDs and non-catalog responses never become
// a successful default-model fallback. No server text is included in errors.
func parseRaccoonModelCatalog(body []byte) (*UpstreamModelCatalog, error) {
	var envelope struct {
		Code *int            `json:"code"`
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		return nil, errors.New("invalid catalog JSON")
	}
	if envelope.Code != nil && *envelope.Code != 0 {
		return nil, errors.New("catalog business error")
	}
	root := body
	if len(envelope.Data) > 0 && string(envelope.Data) != "null" {
		root = envelope.Data
	}
	var payload struct {
		Categories *[]struct {
			Models []struct {
				Name               string `json:"name"`
				ModelName          string `json:"model_name"`
				Description        string `json:"description"`
				DisplayDescription string `json:"display_description"`
				Visible            *bool  `json:"visible"`
				ContextWindow      int64  `json:"context_window"`
				MaxTokens          int64  `json:"max_tokens"`
				Params             struct {
					ContextWindow int64 `json:"context_window"`
					MaxTokens     int64 `json:"max_tokens"`
				} `json:"params"`
			} `json:"models"`
		} `json:"categories"`
	}
	if err := json.Unmarshal(root, &payload); err != nil || payload.Categories == nil {
		return nil, errors.New("missing or invalid catalog categories")
	}
	catalog := &UpstreamModelCatalog{Models: []string{}, Metadata: map[string]UpstreamModelMetadata{}, DiscoverySource: "upstream"}
	for _, category := range *payload.Categories {
		for _, entry := range category.Models {
			if entry.Visible != nil && !*entry.Visible {
				continue
			}
			id := strings.TrimSpace(entry.Name)
			if id == "" {
				id = strings.TrimSpace(entry.ModelName)
			}
			if id == "" {
				continue
			}
			if _, exists := catalog.Metadata[id]; exists {
				continue
			}
			display := strings.TrimSpace(entry.DisplayDescription)
			if display == "" {
				display = strings.TrimSpace(entry.Description)
			}
			if display == "" {
				display = id
			}
			contextWindow, maxTokens := entry.ContextWindow, entry.MaxTokens
			if contextWindow <= 0 {
				contextWindow = entry.Params.ContextWindow
			}
			if maxTokens <= 0 {
				maxTokens = entry.Params.MaxTokens
			}
			metadata := UpstreamModelMetadata{ID: id, DisplayName: display}
			if contextWindow > 0 {
				metadata.ContextWindow = contextWindow
			}
			if maxTokens > 0 {
				metadata.MaxOutputTokens = maxTokens
			}
			catalog.Models = append(catalog.Models, id)
			catalog.Metadata[id] = metadata
		}
	}
	catalog.Models = dedupeAndSortModelIDs(catalog.Models)
	return catalog, nil
}
