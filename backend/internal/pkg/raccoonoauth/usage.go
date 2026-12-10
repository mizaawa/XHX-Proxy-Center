package raccoonoauth

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"time"
)

const PointsBalanceURL = "https://xiaohuanxiong.com/api/web/points/v1/balance"

// PointsBalance contains remaining native points, not dollars, tokens or a
// fixed quota. Missing buckets remain absent; zero is an actual upstream value.
// Owner identifiers are intentionally not exposed to the admin usage endpoint.
type PointsBalance struct {
	UsedPoints       *int64     `json:"used_points,omitempty"`
	UsageComplete    bool       `json:"usage_complete"`
	UsageWindowStart *time.Time `json:"usage_window_start,omitempty"`
	UsageWindowEnd   *time.Time `json:"usage_window_end,omitempty"`

	AvailablePoints       int64  `json:"available_points"`
	DailyPoints           *int64 `json:"daily_points,omitempty"`
	MonthlyPoints         *int64 `json:"monthly_points,omitempty"`
	RewardPoints          *int64 `json:"reward_points,omitempty"`
	TopupPoints           *int64 `json:"topup_points,omitempty"`
	EnterpriseTopupPoints *int64 `json:"enterprise_topup_points,omitempty"`
	TotalChargeablePoints *int64 `json:"total_chargeable_points,omitempty"`
	EnterpriseReserved    bool   `json:"enterprise_reserved"`
	TopupFrozen           bool   `json:"topup_frozen"`
}

func ParsePointsBalance(body []byte) (*PointsBalance, error) {
	invalid := errors.New("invalid Raccoon points balance response")
	var envelope struct {
		Code    *int   `json:"code"`
		BizCode string `json:"biz_code"`
		Data    *struct {
			PointsBalance
			Available *int64 `json:"available_points"`
		} `json:"data"`
	}
	if json.Unmarshal(body, &envelope) != nil || envelope.Code == nil || *envelope.Code != 0 ||
		(envelope.BizCode != "" && envelope.BizCode != "OK") || envelope.Data == nil || envelope.Data.Available == nil {
		return nil, invalid
	}
	balance := envelope.Data.PointsBalance
	balance.AvailablePoints = *envelope.Data.Available
	balance.UsedPoints = nil
	balance.UsageComplete = false
	balance.UsageWindowStart = nil
	balance.UsageWindowEnd = nil
	for _, value := range []*int64{&balance.AvailablePoints, balance.DailyPoints, balance.MonthlyPoints,
		balance.RewardPoints, balance.TopupPoints, balance.EnterpriseTopupPoints, balance.TotalChargeablePoints} {
		if value != nil && (*value < 0 || *value > 9007199254740991) {
			return nil, invalid
		}
	}
	return &balance, nil
}

const PointsBillsURL = "https://xiaohuanxiong.com/api/web/points/v2/bills"

// Bill groups already contain their aggregate points: never multiply bill_count.
type PointsBill struct {
	GroupID string `json:"group_id"`
	BillID  string `json:"bill_id"`
	Points  *int64 `json:"points"`
}
type PointsBills struct {
	Items      []PointsBill `json:"items"`
	HasMore    bool         `json:"has_more"`
	NextCursor string       `json:"next_cursor"`
}

func ParsePointsBills(body []byte) (*PointsBills, error) {
	var envelope struct {
		Code    *int   `json:"code"`
		BizCode string `json:"biz_code"`
		Data    *struct {
			Items      *[]PointsBill `json:"items"`
			HasMore    *bool         `json:"has_more"`
			NextCursor string        `json:"next_cursor"`
		} `json:"data"`
	}
	invalid := errors.New("invalid Raccoon points bills response")
	if json.Unmarshal(body, &envelope) != nil || envelope.Code == nil || *envelope.Code != 0 || (envelope.BizCode != "" && envelope.BizCode != "OK") || envelope.Data == nil || envelope.Data.Items == nil || envelope.Data.HasMore == nil {
		return nil, invalid
	}
	d := envelope.Data
	if *d.HasMore && (d.NextCursor == "" || len(d.NextCursor) > 16384) {
		return nil, invalid
	}
	for _, item := range *d.Items {
		if (item.GroupID == "" && item.BillID == "") || item.Points == nil || *item.Points < -9007199254740991 || *item.Points > 9007199254740991 {
			return nil, invalid
		}
	}
	return &PointsBills{Items: *d.Items, HasMore: *d.HasMore, NextCursor: d.NextCursor}, nil
}

// Only public time bounds are surfaced. The opaque cursor can contain owner IDs.
func PointsBillWindow(cursor string) (*time.Time, *time.Time) {
	raw, err := base64.RawURLEncoding.DecodeString(cursor)
	if err != nil {
		raw, err = base64.URLEncoding.DecodeString(cursor)
	}
	if err != nil {
		return nil, nil
	}
	var window struct {
		Start time.Time `json:"start"`
		End   time.Time `json:"end"`
	}
	if json.Unmarshal(raw, &window) != nil || window.Start.IsZero() || window.End.IsZero() || !window.Start.Before(window.End) {
		return nil, nil
	}
	return &window.Start, &window.End
}
