package raccoonoauth

import (
	"encoding/json"
	"os"
	"testing"
	"time"
)

func TestNativeExpiryFixtures(t *testing.T) {
	data, err := os.ReadFile("testdata/native-expiry.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct {
		Name  string `json:"name"`
		IAM   bool   `json:"iam"`
		Delta *int64 `json:"delta"`
		Needs *bool  `json:"native_needs_refresh"`
	}
	if json.Unmarshal(data, &cases) != nil {
		t.Fatal("invalid fixture")
	}
	now := time.Unix(2000000000, 0)
	for _, c := range cases {
		t.Run(c.Name, func(t *testing.T) {
			credentials := Credentials{IAM: c.IAM}
			if c.Delta != nil {
				credentials.ExpiresAt = now.Add(time.Duration(*c.Delta) * time.Second)
			}
			expected := c.Needs == nil || *c.Needs
			if credentials.NeedsRefresh(now) != expected {
				t.Fatal("native expiry differs")
			}
		})
	}
}
