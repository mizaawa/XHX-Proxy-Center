//go:build unit

package service

import (
	"context"
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// Only an explicitly supplied single-account credential file enables this live
// test. It exercises the real daily check-in protocol through the same client
// used by RaccoonTaskService and never logs credentials or upstream bodies.
func TestRaccoonDailyCheckinLive(t *testing.T) {
	file := os.Getenv("RACCOON_CHECKIN_CREDENTIAL_FILE")
	if file == "" {
		t.Skip("requires explicit authorized single-account file")
	}
	account := raccoonTestAccount()
	account.Credentials = loadLiveRaccoonCredentials(t, file)
	live := &raccoonLiveActivityHTTP{client: &http.Client{Timeout: 300 * time.Second, CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }}}
	client := newRaccoonCheckinClient(live, account)
	result, err := client.runCheckin(context.Background(), account.GetCredential("access_token"))
	require.NoError(t, err)
	t.Logf("checkin status=%s date=%s receipt=%s", result.Status, result.CheckinDate, result.ReceiptID)
	require.Contains(t, []string{"first_success", "already_done"}, result.Status)
}

type raccoonLiveActivityHTTP struct {
	HTTPUpstream
	client *http.Client
}

func (u *raccoonLiveActivityHTTP) Do(req *http.Request, proxy string, _ int64, _ int) (*http.Response, error) {
	if proxy != "" || req.URL.Scheme != "https" ||
		(req.URL.Host != "xiaohuanxiong.com" && req.URL.Host != "community.xiaohuanxiong.com") {
		return nil, os.ErrPermission
	}
	return u.client.Do(req)
}
