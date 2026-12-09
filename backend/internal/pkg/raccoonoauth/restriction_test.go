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
