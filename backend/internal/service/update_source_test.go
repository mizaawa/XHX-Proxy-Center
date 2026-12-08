package service

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

type forkUpdateCache struct{ data string }

func (c *forkUpdateCache) GetUpdateInfo(context.Context) (string, error) {
	if c.data == "" {
		return "", errors.New("cache miss")
	}
	return c.data, nil
}
func (c *forkUpdateCache) SetUpdateInfo(_ context.Context, data string, _ time.Duration) error {
	c.data = data
	return nil
}

type forkReleaseClient struct {
	latestRepo, recentRepo string
	fail                   bool
}

func (c *forkReleaseClient) FetchLatestRelease(_ context.Context, repo string) (*GitHubRelease, error) {
	c.latestRepo = repo
	if c.fail {
		return nil, errors.New("no published release")
	}
	return &GitHubRelease{TagName: "v0.2.29", HTMLURL: "https://github.com/" + repo + "/releases/tag/v0.2.29"}, nil
}
func (c *forkReleaseClient) FetchRecentReleases(_ context.Context, repo string, _ int) ([]*GitHubRelease, error) {
	c.recentRepo = repo
	return []*GitHubRelease{{TagName: "v0.2.27", HTMLURL: "https://github.com/" + repo + "/releases/tag/v0.2.27"}}, nil
}
func (*forkReleaseClient) DownloadFile(context.Context, string, string, int64) error {
	return errors.New("unexpected download")
}
func (*forkReleaseClient) FetchChecksumFile(context.Context, string) ([]byte, error) {
	return nil, errors.New("unexpected checksum fetch")
}

func TestForkUpdateSourceAndRollback(t *testing.T) {
	c := &forkReleaseClient{}
	cache := &forkUpdateCache{}
	svc := NewUpdateService(cache, c, "0.2.28", "release")
	info, err := svc.CheckUpdate(context.Background(), true)
	if err != nil || !info.HasUpdate || c.latestRepo != "mizaawa/XHX-Proxy-Center" {
		t.Fatalf("wrong update source: %+v, %v, %s", info, err, c.latestRepo)
	}
	versions, err := svc.ListRollbackVersions(context.Background())
	if err != nil || len(versions) != 1 || c.recentRepo != c.latestRepo {
		t.Fatalf("wrong rollback source: %+v, %v", versions, err)
	}
	if !strings.HasPrefix(info.ReleaseInfo.HTMLURL, "https://github.com/mizaawa/XHX-Proxy-Center/") {
		t.Fatal(info.ReleaseInfo.HTMLURL)
	}
	cached, err := svc.getFromCache(context.Background())
	if err != nil || !cached.Cached {
		t.Fatalf("new cache rejected: %v", err)
	}
}
func TestForkUpdateRejectsForeignAndLegacyCache(t *testing.T) {
	for _, repo := range []string{"", "Wei-Shaw/sub2api", "other/repo"} {
		t.Run(repo, func(t *testing.T) {
			data, _ := json.Marshal(map[string]any{"repository": repo, "latest": "99.0.0", "timestamp": time.Now().Unix()})
			c := &forkReleaseClient{fail: true}
			svc := NewUpdateService(&forkUpdateCache{data: string(data)}, c, "0.2.28", "release")
			info, err := svc.CheckUpdate(context.Background(), false)
			if err != nil || info.HasUpdate || info.Cached || info.Warning == "" || c.latestRepo != githubRepo {
				t.Fatalf("foreign cache survived: %+v, %v", info, err)
			}
		})
	}
}
func TestForkUpdateDownloadURLs(t *testing.T) {
	base := "https://github.com/mizaawa/XHX-Proxy-Center/releases/download/v0.2.29/"
	for _, asset := range []string{"sub2api_0.2.29_linux_amd64.tar.gz", "checksums.txt"} {
		if err := validateDownloadURL(base + asset); err != nil {
			t.Fatal(err)
		}
	}
	for _, u := range []string{
		"https://github.com/Wei-Shaw/sub2api/releases/download/v0.2.29/checksums.txt",
		"https://github.com/mizaawa/XHX-Proxy-Center-other/releases/download/v0.2.29/a",
		"https://github.com/mizaawa/XHX-Proxy-Center/releases/download/v0.2.29/../../../../other/repo/a",
		"https://github.com/mizaawa/XHX-Proxy-Center/releases/download/",
		"http://github.com/mizaawa/XHX-Proxy-Center/releases/download/v1/a",
		"https://user@github.com/mizaawa/XHX-Proxy-Center/releases/download/v1/a",
		"https://evil.github.com/mizaawa/XHX-Proxy-Center/releases/download/v1/a",
		"https://objects.githubusercontent.com/asset",
	} {
		if validateDownloadURL(u) == nil {
			t.Errorf("accepted foreign/invalid URL: %s", u)
		}
	}
}
