package raccoonoauth

import (
	"testing"
	"time"
)

func TestRuntimeIDMatchesDesktopVector(t *testing.T) {
	got, err := RuntimeID("123E4567-e89b-12d3-a456-426614174000", time.UnixMilli(1700000000000))
	if err != nil {
		t.Fatal(err)
	}
	if got != "d5e8f6e2-5090-8cc5-b388-412cd02e9d95" {
		t.Fatalf("unexpected runtime id: %s", got)
	}
	next, err := RuntimeID("123e4567-e89b-12d3-a456-426614174000", time.UnixMilli(1700000000000+300000))
	if err != nil {
		t.Fatal(err)
	}
	if next == got {
		t.Fatal("runtime id must roll over with the 5-minute window")
	}
	if _, err := RuntimeID("", time.Now()); err == nil {
		t.Fatal("empty uuid accepted")
	}
}
