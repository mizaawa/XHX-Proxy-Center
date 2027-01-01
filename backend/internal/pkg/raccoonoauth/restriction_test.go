package raccoonoauth

import "testing"

func TestClientRestrictionClassification(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
		want   bool
	}{
		{"observed", 429, `{"error":{"code":200109,"type":"rate_limit_error"}}`, true},
		{"transient", 429, `{"error":{"code":200001}}`, false},
		{"message only", 429, `{"error":{"message":"200109"}}`, false},
		{"wrong status", 200, `{"error":{"code":200109}}`, false},
		{"malformed", 429, `{"error":{"code":200109}`, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := IsClientRestriction(c.status, []byte(c.body)); got != c.want {
				t.Fatalf("got %v, want %v", got, c.want)
			}
		})
	}
}

func TestCloudflareBotBlockClassification(t *testing.T) {
	cases := []struct {
		name string
		body string
		want bool
	}{
		{"json1010", `{"cloudflare_error":true,"code":1010,"error_name":"browser_signature_banned"}`, true},
		{"nested1010", `{"error":{"cloudflare_error":true,"error_code":"1010"}}`, true},
		{"html1010", `<html>Error code: 1010</html>`, true},
		{"plain403", `{"message":"forbidden"}`, false},
		{"malformed", `{"cloudflare_error":true`, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := IsCloudflareBotBlockResponse([]byte(c.body)); got != c.want {
				t.Fatalf("got %v, want %v", got, c.want)
			}
		})
	}
}

func TestForbiddenBusinessCodes(t *testing.T) {
	for _, tc := range []struct {
		body                        string
		restricted, limited, points bool
	}{
		{`{"code":"200109"}`, true, false, false},
		{`{"code":403,"error":{"code":200109,"type":"rate_limit_error"}}`, true, false, false},
		{`{"error":{"code":"200001"}}`, false, true, false},
		{`{"error":{"type":"rate_limit_error"}}`, false, true, false},
		{`{"error":{"code":"1000007"}}`, false, false, true},
		{`{"code":1000007}`, false, false, true},
		{`{"message":"200109 rate_limit_error 1000007"}`, false, false, false},
		{`{"code":200109`, false, false, false},
		{`{"error":{"code":200109},"cloudflare_error":true,"code":1010}`, false, false, false},
	} {
		b := []byte(tc.body)
		if IsClientRestriction(403, b) != tc.restricted || IsTransientRateLimit(403, nil, b) != tc.limited || IsInsufficientPoints(403, b) != tc.points {
			t.Errorf("misclassified %s", tc.body)
		}
	}
}
