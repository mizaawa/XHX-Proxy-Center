package raccoonoauth

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
)

func TestDesktopIdentityPersistenceAndConcurrency(t *testing.T) {
	dir := t.TempDir()
	const count = 24
	results := make(chan DesktopIdentity, count)
	failures := make(chan error, count)
	var wg sync.WaitGroup
	for i := 0; i < count; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			id, err := LoadOrCreateDesktopIdentity(dir)
			if err != nil {
				failures <- err
				return
			}
			results <- id
		}()
	}
	wg.Wait()
	close(results)
	close(failures)
	for err := range failures {
		t.Fatal(err)
	}
	var first DesktopIdentity
	for id := range results {
		if first.ClientDeviceID == "" {
			first = id
		}
		if id != first {
			t.Fatal("concurrent callers acquired different installation identities")
		}
	}
	if !regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`).MatchString(first.ClientDeviceID) {
		t.Fatal("not UUID v4")
	}
	restarted, err := LoadOrCreateDesktopIdentity(dir)
	if err != nil || restarted != first {
		t.Fatal("persisted identity was not reused")
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 || entries[0].Name() != DesktopIdentityFile {
		t.Fatal("temporary files left behind")
	}
	t.Log("UUID v4; 24 concurrent callers and restart reuse one persisted identity")
}

func TestDesktopIdentityCorruptFileIsPreserved(t *testing.T) {
	for _, data := range []string{"not json", `{}`, `{"schemaVersion":2}`, strings.Repeat("x", 16385)} {
		dir := t.TempDir()
		path := filepath.Join(dir, DesktopIdentityFile)
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadOrCreateDesktopIdentity(dir); !errors.Is(err, ErrDesktopIdentity) {
			t.Fatal("invalid state accepted or silently rotated")
		}
		after, err := os.ReadFile(path)
		if err != nil || string(after) != data {
			t.Fatal("original file was modified")
		}
	}
	if _, err := LoadOrCreateDesktopIdentity(""); err == nil {
		t.Fatal("empty directory accepted")
	}
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, DesktopIdentityFile), 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadOrCreateDesktopIdentity(dir); !errors.Is(err, ErrDesktopIdentity) {
		t.Fatal("directory accepted as identity")
	}
	t.Log("invalid persisted state is preserved; identity is never silently rotated")
}

func TestDesktopNativeOracleFixtures(t *testing.T) {
	raw, err := os.ReadFile("testdata/desktop-1.2.9.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixtures struct {
		Version  string `json:"version"`
		Metadata []struct {
			Input struct {
				ClientDeviceID string `json:"clientDeviceId"`
				Platform       string `json:"platform"`
				AppVersion     string `json:"appVersion"`
				Hostname       string `json:"hostname"`
				OSRelease      string `json:"osRelease"`
			} `json:"input"`
			Expected DesktopDeviceMetadata `json:"expected"`
		} `json:"metadata"`
		Revisions []struct{ Content, Expected string } `json:"revisions"`
	}
	if err := json.Unmarshal(raw, &fixtures); err != nil {
		t.Fatal(err)
	}
	if fixtures.Version != "1.2.9" || len(fixtures.Metadata) != 18 || len(fixtures.Revisions) != 6 {
		t.Fatal("wrong native fixtures")
	}
	for _, tc := range fixtures.Metadata {
		id := DesktopIdentity{SchemaVersion: 1, ClientDeviceID: tc.Input.ClientDeviceID, CreatedAt: "2026-12-08T00:00:00.000Z"}
		actual, err := BuildDesktopDeviceMetadata(id, DesktopEnvironment{tc.Input.Platform, tc.Input.AppVersion, tc.Input.Hostname, tc.Input.OSRelease})
		if err != nil || actual != tc.Expected {
			t.Fatalf("native metadata mismatch for %q (%s)", tc.Input.Hostname, tc.Input.Platform)
		}
	}
	for _, tc := range fixtures.Revisions {
		if ConfigRevision(tc.Content) != tc.Expected {
			t.Fatal("native UTF-8 SHA256 mismatch")
		}
	}
	if ConfigRevision("x\ny") == ConfigRevision("x\r\ny") {
		t.Fatal("line endings incorrectly normalized")
	}
	if _, err := BuildDesktopDeviceMetadata(DesktopIdentity{}, DesktopEnvironment{Platform: "unknown"}); err != ErrDesktopPlatform {
		t.Fatal("unknown platform accepted")
	}
	if _, err := BuildDesktopDeviceMetadata(DesktopIdentity{}, DesktopEnvironment{Platform: "win32"}); err != ErrDesktopIdentity {
		t.Fatal("invalid identity accepted")
	}
	t.Log("18 native metadata fixtures and 6 native SHA256 fixtures match; no network requests")
}
