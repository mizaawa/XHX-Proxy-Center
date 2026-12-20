package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/raccoonoauth"
	"github.com/google/uuid"
)

// Official Raccoon 1.3.3 daily activity ("2026-winter" 21-day check-in).
// The desktop client opens the activity, fetches today's case and submits one
// LLM turn registered as a local activity turn. The server grants the daily
// check-in when that turn completes with the official client shape.
const (
	raccoonActivityCode         = "2026-winter"
	raccoonCheckinModel         = "raccoon-090dd3"
	raccoonCheckinMaxTokens     = 80000
	raccoonCheckinMaxSSEBytes   = 8 << 20
	raccoonCheckinDefaultPrompt = "完成今天的活动任务"
)

var (
	raccoonTaskOfficeOrigin    = "https://xiaohuanxiong.com"
	raccoonTaskCommunityOrigin = "https://community.xiaohuanxiong.com"
)

// raccoonTaskTimeZone is fixed to Asia/Shanghai: daily check-in dates and the
// scheduled run time are defined by Beijing time regardless of host timezone.
var shanghaiLocation = func() *time.Location {
	if loc, err := time.LoadLocation("Asia/Shanghai"); err == nil && loc != nil {
		return loc
	}
	return time.FixedZone("Asia/Shanghai", 8*60*60)
}()

// raccoonCheckinDate returns the Beijing calendar date (YYYY-MM-DD).
func raccoonCheckinDate(now time.Time) string {
	return now.In(shanghaiLocation).Format("2006-01-02")
}

// raccoonActivityTurnID reproduces uuid5(NAMESPACE_URL, JSON.stringify([...]))
// from the desktop client for the first activity turn.
func raccoonActivityTurnID(sessionID, activityCode string) string {
	payload, err := json.Marshal([]string{"desktop-activity-first-turn", sessionID, activityCode})
	if err != nil {
		return ""
	}
	return uuid.NewSHA1(uuid.NameSpaceURL, payload).String()
}

type raccoonActivityCase struct {
	Name         string `json:"name"`
	Desc         string `json:"desc"`
	Prompt       string `json:"prompt"`
	ExampleID    string `json:"example_id"`
	ActivityCode string `json:"activity_code"`
	Date         string `json:"date"`
	Available    bool   `json:"available"`
}

type raccoonCheckinStatus struct {
	Status      string `json:"status"`
	CheckinDate string `json:"checkin_date"`
	ReceiptID   string `json:"receipt_id"`
}

func raccoonIsCheckedInStatus(status string) bool {
	return status == "checked_auto" || status == "checked_makeup"
}

// raccoonClient is the minimal protocol client for the daily check-in flow.
// Every request uses the selected account proxy via raccoonAccountTransport and
// never redirects or retries implicitly.
type raccoonClient struct {
	upstream         HTTPUpstream
	account          *Account
	officeOrigin     string
	communityOrigin  string
	requestTimeout   time.Duration
	completionWindow time.Duration
	pollInterval     time.Duration
	now              func() time.Time
}

func newRaccoonCheckinClient(upstream HTTPUpstream, account *Account) *raccoonClient {
	return &raccoonClient{
		upstream:         upstream,
		account:          account,
		officeOrigin:     raccoonTaskOfficeOrigin,
		communityOrigin:  raccoonTaskCommunityOrigin,
		requestTimeout:   30 * time.Second,
		completionWindow: 240 * time.Second,
		pollInterval:     2 * time.Second,
		now:              time.Now,
	}
}

func (c *raccoonClient) httpClient() *http.Client {
	return &http.Client{Transport: raccoonTaskTransport{upstream: c.upstream, account: c.account}}
}

// raccoonTaskTransport restricts activity traffic to the two fixed first-party
// origins, uses the account's configured proxy and refuses redirects.
type raccoonTaskTransport struct {
	upstream HTTPUpstream
	account  *Account
}

func (t raccoonTaskTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if t.upstream == nil || t.account == nil || req == nil || req.URL == nil {
		return nil, errors.New("raccoon task HTTP transport unavailable")
	}
	if req.URL.Scheme != "https" || req.URL.User != nil ||
		(req.URL.Host != "xiaohuanxiong.com" && req.URL.Host != "community.xiaohuanxiong.com") {
		return nil, errors.New("raccoon task origin mismatch")
	}
	proxy := ""
	if t.account.ProxyID != nil {
		if t.account.Proxy == nil {
			return nil, errors.New("configured Raccoon proxy unavailable")
		}
		proxy = t.account.Proxy.URL()
	}
	clone := req.Clone(WithHTTPUpstreamRedirectsDisabled(req.Context()))
	return t.upstream.Do(clone, proxy, t.account.ID, t.account.Concurrency)
}

func applyRaccoonTaskClientHeaders(req *http.Request) {
	if req == nil {
		return
	}
	headers := req.Header
	headers.Set("X-Client-Name", raccoonDesktopClientName)
	headers.Set("X-Client-Platform", "desktop-"+raccoonDesktopOS()+"-"+raccoonDesktopArch())
	headers.Set("X-Client-Version", raccoonDesktopClientVersion)
	headers.Set("X-Client-Channel", raccoonDesktopClientChannel)
	if version := raccoonClientOSVersion(); version != "" {
		headers.Set("X-Client-OS-Version", version)
	}
}

func (c *raccoonClient) doJSON(ctx context.Context, req *http.Request, maxBytes int64) (int, []byte, error) {
	client := c.httpClient()
	resp, err := client.Do(req.WithContext(ctx))
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		return resp.StatusCode, nil, err
	}
	if int64(len(body)) > maxBytes {
		return resp.StatusCode, nil, errors.New("raccoon response too large")
	}
	return resp.StatusCode, body, nil
}

// fetchActivityCase loads today's public activity case (no authentication).
func (c *raccoonClient) fetchActivityCase(ctx context.Context, date string) (*raccoonActivityCase, error) {
	query := url.Values{"activity_code": {raccoonActivityCode}, "date": {date}}
	u := c.officeOrigin + "/api/web/office/v3/activity_cases?" + query.Encode()
	req, err := http.NewRequest(http.MethodGet, u, nil)
	if err != nil {
		return nil, errors.New("raccoon activity request unavailable")
	}
	req.Header.Set("Accept", "application/json")
	reqCtx, cancel := context.WithTimeout(ctx, c.requestTimeout)
	defer cancel()
	status, body, err := c.doJSON(reqCtx, req, 1<<20)
	if err != nil {
		return nil, errors.New("raccoon activity request failed")
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("raccoon activity HTTP %d", status)
	}
	var envelope struct {
		Code *int `json:"code"`
		Data struct {
			ActivityCode string                `json:"activity_code"`
			Cases        []raccoonActivityCase `json:"cases"`
		} `json:"data"`
	}
	if json.Unmarshal(body, &envelope) != nil || envelope.Code == nil || *envelope.Code != 0 {
		return nil, errors.New("raccoon activity response invalid")
	}
	if envelope.Data.ActivityCode != raccoonActivityCode {
		return nil, errors.New("raccoon activity mismatch")
	}
	for i := range envelope.Data.Cases {
		item := envelope.Data.Cases[i]
		if item.ActivityCode == raccoonActivityCode && item.Date == date {
			prompt := strings.TrimSpace(item.Prompt)
			if item.Available && strings.TrimSpace(item.ExampleID) != "" && prompt != "" {
				item.Prompt = prompt
				return &item, nil
			}
			return nil, errors.New("today's activity case is unavailable")
		}
	}
	return nil, errors.New("today's activity case was not published")
}

// calendarTodayStatus returns the account's check-in status for date, or ""
// when the activity is not active.
func (c *raccoonClient) calendarTodayStatus(ctx context.Context, token, date string) (string, error) {
	u := c.communityOrigin + "/api/web/community/v1/activities/" + raccoonActivityCode + "/checkin/calendar"
	req, err := http.NewRequest(http.MethodGet, u, nil)
	if err != nil {
		return "", errors.New("raccoon calendar request unavailable")
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	if err := applyRaccoonIdentity(req, c.account); err != nil {
		return "", err
	}
	reqCtx, cancel := context.WithTimeout(ctx, c.requestTimeout)
	defer cancel()
	status, body, err := c.doJSON(reqCtx, req, 1<<20)
	if err != nil {
		return "", errors.New("raccoon calendar request failed")
	}
	if status != http.StatusOK {
		return "", fmt.Errorf("raccoon calendar HTTP %d", status)
	}
	var envelope struct {
		BizCode string `json:"biz_code"`
		Data    struct {
			ActivityStatus string `json:"activity_status"`
			Cycles         []struct {
				Days []struct {
					Date   string `json:"date"`
					Status string `json:"status"`
				} `json:"days"`
			} `json:"cycles"`
		} `json:"data"`
	}
	if json.Unmarshal(body, &envelope) != nil || envelope.BizCode != "success" {
		return "", errors.New("raccoon calendar response invalid")
	}
	if envelope.Data.ActivityStatus != "active" {
		return "", errors.New("raccoon activity is not active")
	}
	for _, cycle := range envelope.Data.Cycles {
		for _, day := range cycle.Days {
			if day.Date == date {
				return day.Status, nil
			}
		}
	}
	return "", errors.New("raccoon calendar has no entry for today")
}

func (c *raccoonClient) allowConsent(ctx context.Context, token string) error {
	payload, err := json.Marshal(map[string]bool{"accepted": true})
	if err != nil {
		return errors.New("raccoon consent request unavailable")
	}
	u := c.communityOrigin + "/api/web/community/v1/winter/consent"
	req, err := http.NewRequest(http.MethodPost, u, bytes.NewReader(payload))
	if err != nil {
		return errors.New("raccoon consent request unavailable")
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	if err := applyRaccoonIdentity(req, c.account); err != nil {
		return err
	}
	reqCtx, cancel := context.WithTimeout(ctx, c.requestTimeout)
	defer cancel()
	status, body, err := c.doJSON(reqCtx, req, 1<<20)
	if err != nil {
		return errors.New("raccoon consent request failed")
	}
	if status != http.StatusOK {
		return fmt.Errorf("raccoon consent HTTP %d", status)
	}
	var envelope struct {
		BizCode string `json:"biz_code"`
		Data    struct {
			Accepted *bool `json:"accepted"`
		} `json:"data"`
	}
	if json.Unmarshal(body, &envelope) != nil || envelope.BizCode != "success" || envelope.Data.Accepted == nil || !*envelope.Data.Accepted {
		return errors.New("raccoon consent was rejected")
	}
	return nil
}

func (c *raccoonClient) localTurn(ctx context.Context, token, action, sessionID, turnID string) (*raccoonCheckinStatus, error) {
	payload, err := json.Marshal(map[string]string{
		"activity_code": raccoonActivityCode,
		"session_id":    sessionID,
		"turn_id":       turnID,
	})
	if err != nil {
		return nil, errors.New("raccoon local turn request unavailable")
	}
	u := c.officeOrigin + "/api/web/office/v3/activity_cases/local_turns"
	if action != "" {
		u += "/" + action
	}
	req, err := http.NewRequest(http.MethodPost, u, bytes.NewReader(payload))
	if err != nil {
		return nil, errors.New("raccoon local turn request unavailable")
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	if err := applyRaccoonIdentity(req, c.account); err != nil {
		return nil, err
	}
	applyRaccoonTaskClientHeaders(req)
	reqCtx, cancel := context.WithTimeout(ctx, c.requestTimeout)
	defer cancel()
	status, body, err := c.doJSON(reqCtx, req, 1<<20)
	if err != nil {
		return nil, errors.New("raccoon local turn request failed")
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("raccoon local turn HTTP %d", status)
	}
	var envelope struct {
		Code *int `json:"code"`
		Data struct {
			ActivityCode string                `json:"activity_code"`
			SessionID    string                `json:"session_id"`
			TurnID       string                `json:"turn_id"`
			Checkin      *raccoonCheckinStatus `json:"checkin"`
		} `json:"data"`
	}
	if json.Unmarshal(body, &envelope) != nil || envelope.Code == nil || *envelope.Code != 0 {
		return nil, errors.New("raccoon local turn response invalid")
	}
	if envelope.Data.ActivityCode != raccoonActivityCode || envelope.Data.SessionID != sessionID || envelope.Data.TurnID != turnID {
		return nil, errors.New("raccoon local turn response mismatch")
	}
	return envelope.Data.Checkin, nil
}

// submitCheckinTurn sends the official desktop activity turn: a fresh UUIDv4
// session, derived turn id, X-RACCOON-Title with the case name, and NO
// X-RACCOON-Call-Kind header (the desktop main turn omits an empty call kind;
// sending main_chat makes the check-in ineligible).
func (c *raccoonClient) submitCheckinTurn(ctx context.Context, token string, item *raccoonActivityCase, sessionID, turnID string) error {
	payload, err := json.Marshal(map[string]any{
		"model":          raccoonCheckinModel,
		"stream":         true,
		"stream_options": map[string]bool{"include_usage": true},
		"max_tokens":     raccoonCheckinMaxTokens,
		"messages":       []map[string]string{{"role": "user", "content": item.Prompt}},
	})
	if err != nil {
		return errors.New("raccoon check-in request unavailable")
	}
	req, err := http.NewRequest(http.MethodPost, RaccoonChatURL, bytes.NewReader(payload))
	if err != nil {
		return errors.New("raccoon check-in request unavailable")
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	if err := applyRaccoonIdentity(req, c.account); err != nil {
		return err
	}
	applyRaccoonClientHeaders(req)
	req.Header.Set(raccoonSessionIDHeader, sessionID)
	req.Header.Set(raccoonTurnIDHeader, turnID)
	title := strings.TrimSpace(item.Name)
	title = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, title)
	if title != "" {
		req.Header.Set(raccoonTitleHeader, title)
	}
	req.Header.Del(raccoonCallKindHeader)

	resp, err := c.httpClient().Do(req.WithContext(ctx))
	if err != nil {
		return errors.New("raccoon check-in request failed")
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, raccoonCheckinMaxSSEBytes+1))
	if err != nil {
		return errors.New("raccoon check-in response unreadable")
	}
	if int64(len(body)) > raccoonCheckinMaxSSEBytes {
		return errors.New("raccoon check-in response too large")
	}
	if raccoonoauth.IsClientRestriction(resp.StatusCode, body) {
		return raccoonoauth.ErrAccountRestricted
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("raccoon check-in chat HTTP %d", resp.StatusCode)
	}
	if !bytes.Contains(body, []byte("[DONE]")) && !bytes.Contains(body, []byte("\"choices\"")) {
		return errors.New("raccoon check-in response incomplete")
	}
	return nil
}

// runCheckin performs the full daily check-in and returns a safe status.
// The returned status is one of: success, already_done, ineligible.
func (c *raccoonClient) runCheckin(ctx context.Context, token string) (*raccoonCheckinStatus, error) {
	now := c.now()
	date := raccoonCheckinDate(now)

	calendarStatus, err := c.calendarTodayStatus(ctx, token, date)
	if err != nil {
		return nil, err
	}
	if raccoonIsCheckedInStatus(calendarStatus) {
		return &raccoonCheckinStatus{Status: "already_done", CheckinDate: date}, nil
	}

	if err := c.allowConsent(ctx, token); err != nil {
		return nil, err
	}
	item, err := c.fetchActivityCase(ctx, date)
	if err != nil {
		return nil, err
	}
	sessionID := uuid.NewString()
	turnID := raccoonActivityTurnID(sessionID, raccoonActivityCode)
	if turnID == "" {
		return nil, errors.New("raccoon turn id unavailable")
	}
	if _, err := c.localTurn(ctx, token, "", sessionID, turnID); err != nil {
		return nil, err
	}
	if err := c.submitCheckinTurn(ctx, token, item, sessionID, turnID); err != nil {
		return nil, err
	}

	deadline := time.Now().Add(c.completionWindow)
	lastStatus := "pending"
	for {
		checkin, err := c.localTurn(ctx, token, "status", sessionID, turnID)
		if err != nil {
			return nil, err
		}
		if checkin != nil {
			lastStatus = checkin.Status
			switch checkin.Status {
			case "first_success", "already_done":
				// Finalize server-side bookkeeping; ignore its duplicate result.
				_, _ = c.localTurn(ctx, token, "complete", sessionID, turnID)
				return checkin, nil
			case "ineligible":
				return checkin, nil
			}
		}
		if time.Now().After(deadline) {
			break
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(c.pollInterval):
		}
	}
	return &raccoonCheckinStatus{Status: lastStatus, CheckinDate: date}, nil
}

// applyRaccoonIdentity sets the organization header without imposing the chat
// host restriction, because the activity endpoints span xiaohuanxiong.com and
// community.xiaohuanxiong.com. Origin is enforced by raccoonTaskTransport.
func applyRaccoonIdentity(req *http.Request, account *Account) error {
	req.Header.Del("Cookie")
	req.Header.Del("X-Api-Key")
	req.Header.Del("X-Org-Code")
	identity := ""
	if account != nil {
		identity = strings.TrimSpace(account.GetCredential("office_identity"))
	}
	if strings.ContainsAny(identity, "\r\n\x00") || len(identity) > 1024 {
		return raccoonoauth.ErrTokenResponse
	}
	if identity != "" && identity != "personal" {
		req.Header.Set("X-Org-Code", identity)
	}
	return nil
}

func raccoonCheckinDateValid(v string) bool {
	if len(v) != 10 {
		return false
	}
	_, err := time.Parse("2006-01-02", v)
	return err == nil
}

func raccoonParseClock(value string) (hour, minute int, ok bool) {
	parts := strings.Split(strings.TrimSpace(value), ":")
	if len(parts) != 2 {
		return 0, 0, false
	}
	h, err1 := strconv.Atoi(parts[0])
	m, err2 := strconv.Atoi(parts[1])
	if err1 != nil || err2 != nil || h < 0 || h > 23 || m < 0 || m > 59 {
		return 0, 0, false
	}
	return h, m, true
}
