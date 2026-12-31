package raccoonoauth

import (
	"encoding/json"
	"github.com/stretchr/testify/require"
	"strings"
	"testing"
)

func TestParsePointsBalance(t *testing.T) {
	body := []byte(`{"biz_code":"OK","code":0,"data":{"available_points":6540,"daily_points":540,"monthly_points":0,"reward_points":6000,"topup_points":0,"enterprise_topup_points":0,"total_chargeable_points":6540,"enterprise_reserved":false,"topup_frozen":false,"owner_id":"private-owner"}}`)
	b, err := ParsePointsBalance(body)
	require.NoError(t, err)
	require.EqualValues(t, 6540, b.AvailablePoints)
	require.EqualValues(t, 540, *b.DailyPoints)
	require.NotNil(t, b.MonthlyPoints)
	require.Zero(t, *b.MonthlyPoints)
	out, err := json.Marshal(b)
	require.NoError(t, err)
	require.NotContains(t, string(out), "owner")
	zero, err := ParsePointsBalance([]byte(`{"code":0,"data":{"available_points":0}}`))
	require.NoError(t, err)
	require.Zero(t, zero.AvailablePoints)
	require.Nil(t, zero.DailyPoints)
	for _, raw := range []string{`null`, `{}`, `{"data":{"available_points":1}}`,
		`{"code":401,"data":{"available_points":1}}`, `{"code":0,"biz_code":"DENIED","data":{"available_points":1}}`,
		`{"code":0,"data":null}`, `{"code":0,"data":{}}`, `{"code":0,"data":{"available_points":null}}`,
		`{"code":0,"data":{"available_points":-1}}`, `{"code":0,"data":{"available_points":1.5}}`,
		`{"code":0,"data":{"available_points":9007199254740992}}`,
		`{"code":0,"data":{"available_points":1,"reward_points":-1}}`,
		`{"code":0,"data":{"available_points":"6540"}}`, `<html>private-token</html>`} {
		b, err := ParsePointsBalance([]byte(raw))
		require.Error(t, err, raw)
		require.Nil(t, b)
		require.NotContains(t, err.Error(), "private-token")
	}
}

func TestParsePointsBills(t *testing.T) {
	bills, err := ParsePointsBills([]byte(`{"code":0,"data":{"items":[{"group_id":"group","points":-10,"bill_count":20}],"has_more":false}}`))
	require.NoError(t, err)
	require.EqualValues(t, -10, *bills.Items[0].Points)
	for _, body := range []string{`null`, `{"code":0,"data":{"items":[],"has_more":true}}`, `{"code":0,"data":{"items":[{"points":0}],"has_more":false}}`, `{"code":0,"data":{"items":[{"bill_id":"one"}],"has_more":false}}`, `{"code":0,"data":{"items":null,"has_more":false}}`} {
		_, err = ParsePointsBills([]byte(body))
		require.Error(t, err)
	}
}

func TestParsePointsBillsDesktopCursorFallbacks(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		hasMore    bool
		cursor     string
		wantErr    bool
	}{
		{"top-level cursor without has_more", `{"code":0,"data":{"items":[],"next_cursor":"c1"}}`, true, "c1", false},
		{"null next_cursor falls back to cursor", `{"code":0,"data":{"items":[],"next_cursor":null,"cursor":"c2"}}`, true, "c2", false},
		{"paging next_cursor fallback", `{"code":0,"data":{"items":[],"paging":{"next_cursor":"c3"}}}`, true, "c3", false},
		{"paging cursor fallback with has_more false", `{"code":0,"data":{"items":[],"paging":{"cursor":"c4","has_more":false}}}`, false, "c4", false},
		{"paging has_more with top-level cursor", `{"code":0,"data":{"items":[],"cursor":"c5","paging":{"has_more":true}}}`, true, "c5", false},
		{"has_more false still exposes final cursor", `{"code":0,"data":{"items":[],"has_more":false,"next_cursor":"tail"}}`, false, "tail", false},
		{"empty cursor without has_more ends", `{"code":0,"data":{"items":[],"next_cursor":""}}`, false, "", false},
		{"paging has_more true without cursor", `{"code":0,"data":{"items":[],"paging":{"has_more":true}}}`, false, "", true},
		{"oversized cursor", `{"code":0,"data":{"items":[],"cursor":"` + strings.Repeat("x", 16385) + `"}}`, false, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bills, err := ParsePointsBills([]byte(tc.body))
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.hasMore, bills.HasMore)
			require.Equal(t, tc.cursor, bills.NextCursor)
		})
	}
}
