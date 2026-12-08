package update

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

func TestIsNewer(t *testing.T) {
	cases := []struct {
		cand, cur string
		want      bool
	}{
		{"v1.3.6", "1.3.5", true},
		{"1.3.10", "1.3.9", true},
		{"v2.0.0", "v1.9.9", true},
		{"v1.3.5", "1.3.5", false},
		{"v1.3.4", "1.3.5", false},
		{"v1.3.6", "dev", false},
		{"v1.3.6-rc.1", "1.3.5", false},
	}
	for _, tc := range cases {
		if got := IsNewer(tc.cand, tc.cur); got != tc.want {
			t.Errorf("IsNewer(%q, %q) = %v, want %v", tc.cand, tc.cur, got, tc.want)
		}
	}
}

func TestCheckOnceNotifiesOncePerVersion(t *testing.T) {
	var body atomic.Value
	body.Store(`{"tag_name":"v1.3.6","html_url":"https://github.com/RomanVolkov/flows/releases/tag/v1.3.6"}`)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(body.Load().(string)))
	}))
	defer srv.Close()

	statePath := filepath.Join(t.TempDir(), "update-check.json")
	var notified []Release
	now := time.Date(2026, 12, 8, 10, 0, 0, 0, time.Local)
	c := NewChecker(Config{
		CurrentVersion: "1.3.5",
		StatePath:      statePath,
		APIURL:         srv.URL,
		HTTPClient:     srv.Client(),
		Now:            func() time.Time { return now },
		MiddayMinute:   30,
		OnUpdate: func(r Release) bool {
			notified = append(notified, r)
			return true
		},
	})

	// Startup check notifies for v1.3.6.
	c.CheckOnce(context.Background(), true)
	if len(notified) != 1 || notified[0].Tag != "v1.3.6" || notified[0].URL != "https://github.com/RomanVolkov/flows/releases/tag/v1.3.6" {
		t.Fatalf("after first startup check: notified = %+v", notified)
	}

	// Second startup check (e.g. app restart) must NOT repeat v1.3.6.
	c.CheckOnce(context.Background(), true)
	if len(notified) != 1 {
		t.Fatalf("duplicate notification for same version: %+v", notified)
	}

	// Next day at 12:35 with v1.3.7 published notifies once for v1.3.7.
	body.Store(`{"tag_name":"v1.3.7","html_url":"https://github.com/RomanVolkov/flows/releases/tag/v1.3.7"}`)
	now = time.Date(2026, 12, 9, 12, 35, 0, 0, time.Local)
	c.CheckOnce(context.Background(), false)
	if len(notified) != 2 || notified[1].Tag != "v1.3.7" {
		t.Fatalf("expected notification for v1.3.7, got %+v", notified)
	}
}

func TestCheckOnceRespectsMiddayWindowAndDailyDedupe(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = w.Write([]byte(`{"tag_name":"v1.3.5"}`))
	}))
	defer srv.Close()

	statePath := filepath.Join(t.TempDir(), "update-check.json")
	now := time.Date(2026, 12, 8, 11, 59, 0, 0, time.Local)
	c := NewChecker(Config{
		CurrentVersion: "1.3.5",
		StatePath:      statePath,
		APIURL:         srv.URL,
		HTTPClient:     srv.Client(),
		Now:            func() time.Time { return now },
		MiddayMinute:   20,
	})

	// Before 12:20 local: skipped.
	c.CheckOnce(context.Background(), false)
	now = time.Date(2026, 12, 8, 12, 19, 0, 0, time.Local)
	c.CheckOnce(context.Background(), false)
	if hits.Load() != 0 {
		t.Fatalf("expected 0 hits before midday slot, got %d", hits.Load())
	}

	// At 12:20 local: runs once.
	now = time.Date(2026, 12, 8, 12, 20, 0, 0, time.Local)
	c.CheckOnce(context.Background(), false)
	if hits.Load() != 1 {
		t.Fatalf("expected 1 hit at 12:20, got %d", hits.Load())
	}

	// Later same day (16:00): skipped.
	now = time.Date(2026, 12, 8, 16, 0, 0, 0, time.Local)
	c.CheckOnce(context.Background(), false)
	if hits.Load() != 1 {
		t.Fatalf("expected no second check same day, got %d", hits.Load())
	}

	// Next day after laptop slept past noon (14:30): catches up once.
	now = time.Date(2026, 12, 9, 14, 30, 0, 0, time.Local)
	c.CheckOnce(context.Background(), false)
	if hits.Load() != 2 {
		t.Fatalf("expected catch-up hit next day at 14:30, got %d", hits.Load())
	}
}

func TestCheckOnceSkipsDevDraftPrereleaseAndRetriesAfterError(t *testing.T) {
	var fail atomic.Bool
	fail.Store(true)
	var payload atomic.Value
	payload.Store(`{"tag_name":"v1.3.6","prerelease":true}`)

	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if fail.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte(payload.Load().(string)))
	}))
	defer srv.Close()

	// Dev version never hits the network.
	dev := NewChecker(Config{
		CurrentVersion: "dev",
		StatePath:      filepath.Join(t.TempDir(), "dev.json"),
		APIURL:         srv.URL,
		HTTPClient:     srv.Client(),
	})
	dev.CheckOnce(context.Background(), true)
	if hits.Load() != 0 {
		t.Fatalf("dev build made %d HTTP requests", hits.Load())
	}

	statePath := filepath.Join(t.TempDir(), "state.json")
	now := time.Date(2026, 12, 8, 12, 45, 0, 0, time.Local)
	notified := 0
	c := NewChecker(Config{
		CurrentVersion: "1.3.5",
		StatePath:      statePath,
		APIURL:         srv.URL,
		HTTPClient:     srv.Client(),
		Now:            func() time.Time { return now },
		MiddayMinute:   0,
		OnUpdate: func(Release) bool {
			notified++
			return true
		},
	})

	// Failed HTTP response does not mark today as checked, so next tick retries.
	c.CheckOnce(context.Background(), false)
	if hits.Load() != 1 || notified != 0 {
		t.Fatalf("after error: hits=%d notified=%d", hits.Load(), notified)
	}

	// Next tick succeeds with prerelease -> marks today checked, does not notify.
	fail.Store(false)
	c.CheckOnce(context.Background(), false)
	if hits.Load() != 2 || notified != 0 {
		t.Fatalf("after prerelease: hits=%d notified=%d", hits.Load(), notified)
	}
	c.CheckOnce(context.Background(), false)
	if hits.Load() != 2 {
		t.Fatalf("expected day marked checked after 200 prerelease, hits=%d", hits.Load())
	}
}
