// Package update checks GitHub Releases for newer Flows versions on startup
// and once per local day around midday while the desktop app stays running.
package update

import (
	"context"
	"encoding/json"
	"errors"
	"math/rand/v2"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	DefaultReleaseAPIURL = "https://api.github.com/repos/RomanVolkov/flows/releases/latest"
	DefaultReleaseWebURL = "https://github.com/RomanVolkov/flows/releases/latest"
	defaultStartupDelay  = 3 * time.Second
	defaultTickInterval  = 15 * time.Minute
	defaultHTTPTimeout   = 10 * time.Second
)

// Release describes a newer published Flows release.
type Release struct {
	Version string
	Tag     string
	URL     string
}

// Config configures a Checker.
type Config struct {
	CurrentVersion string
	StatePath      string
	APIURL         string
	HTTPClient     *http.Client
	Now            func() time.Time
	StartupDelay   time.Duration
	TickInterval   time.Duration
	// MiddayMinute selects the minute (0..59) within the 12:00-13:00 local window.
	// A negative value chooses a random minute in [0, 59].
	MiddayMinute int
	// OnUpdate is invoked when a newer unnotified release is found.
	// Return true if a notification was delivered so this version is not repeated.
	OnUpdate func(Release) bool
}

// Checker polls GitHub Releases on startup and once per day around 12:00-13:00 local time.
type Checker struct {
	cfg          Config
	middayMinute int
}

type persistedState struct {
	LastCheckedDate     string `json:"last_checked_date,omitempty"`
	LastNotifiedVersion string `json:"last_notified_version,omitempty"`
}

type semver struct {
	major int
	minor int
	patch int
}

// NewChecker constructs a Checker with sensible defaults.
func NewChecker(cfg Config) *Checker {
	if cfg.APIURL == "" {
		cfg.APIURL = DefaultReleaseAPIURL
	}
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = &http.Client{Timeout: defaultHTTPTimeout}
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.StartupDelay == 0 {
		cfg.StartupDelay = defaultStartupDelay
	}
	if cfg.TickInterval == 0 {
		cfg.TickInterval = defaultTickInterval
	}
	minute := cfg.MiddayMinute
	if minute < 0 || minute > 59 {
		minute = rand.IntN(60)
	}
	return &Checker{
		cfg:          cfg,
		middayMinute: minute,
	}
}

// ParseVersion parses a semantic version such as "v1.3.5" or "1.3.5".
func parseVersion(raw string) (semver, bool) {
	s := strings.TrimSpace(raw)
	s = strings.TrimPrefix(s, "v")
	s = strings.TrimPrefix(s, "V")
	parts := strings.Split(s, ".")
	if len(parts) != 3 {
		return semver{}, false
	}
	major, err1 := strconv.Atoi(parts[0])
	minor, err2 := strconv.Atoi(parts[1])
	patch, err3 := strconv.Atoi(parts[2])
	if err1 != nil || err2 != nil || err3 != nil || major < 0 || minor < 0 || patch < 0 {
		return semver{}, false
	}
	return semver{major: major, minor: minor, patch: patch}, true
}

// IsNewer reports whether candidate is strictly greater than current.
func IsNewer(candidate, current string) bool {
	a, okA := parseVersion(candidate)
	b, okB := parseVersion(current)
	if !okA || !okB {
		return false
	}
	if a.major != b.major {
		return a.major > b.major
	}
	if a.minor != b.minor {
		return a.minor > b.minor
	}
	return a.patch > b.patch
}

// Run checks once after StartupDelay and then checks once per local day
// around 12:00-13:00 until ctx is cancelled. Non-semver builds (e.g. "dev") return immediately.
func (c *Checker) Run(ctx context.Context) {
	if _, ok := parseVersion(c.cfg.CurrentVersion); !ok {
		return
	}
	if c.cfg.StartupDelay > 0 {
		timer := time.NewTimer(c.cfg.StartupDelay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
	c.CheckOnce(ctx, true)

	ticker := time.NewTicker(c.cfg.TickInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			c.CheckOnce(ctx, false)
		}
	}
}

// CheckOnce performs an update check. When force is false, it only runs if no
// check has succeeded today and local wall-clock time has reached the midday slot.
func (c *Checker) CheckOnce(ctx context.Context, force bool) {
	if _, ok := parseVersion(c.cfg.CurrentVersion); !ok {
		return
	}
	now := c.cfg.Now().In(time.Local)
	today := now.Format("2006-01-02")
	st := c.loadState()
	if !force {
		if st.LastCheckedDate == today {
			return
		}
		if now.Hour() < 12 || (now.Hour() == 12 && now.Minute() < c.middayMinute) {
			return
		}
	}

	rel, ok, err := c.fetchLatest(ctx)
	if err != nil {
		return
	}
	st.LastCheckedDate = today
	if ok && IsNewer(rel.Version, c.cfg.CurrentVersion) &&
		st.LastNotifiedVersion != rel.Version &&
		!IsNewer(st.LastNotifiedVersion, rel.Version) {
		if c.cfg.OnUpdate != nil && c.cfg.OnUpdate(rel) {
			st.LastNotifiedVersion = rel.Version
		}
	}
	c.saveState(st)
}

func (c *Checker) fetchLatest(ctx context.Context) (Release, bool, error) {
	reqCtx, cancel := context.WithTimeout(ctx, defaultHTTPTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, c.cfg.APIURL, nil)
	if err != nil {
		return Release{}, false, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "Flows/"+strings.TrimPrefix(strings.TrimSpace(c.cfg.CurrentVersion), "v"))

	resp, err := c.cfg.HTTPClient.Do(req)
	if err != nil {
		return Release{}, false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return Release{}, false, errors.New(resp.Status)
	}
	var payload struct {
		TagName    string `json:"tag_name"`
		HTMLURL    string `json:"html_url"`
		Draft      bool   `json:"draft"`
		Prerelease bool   `json:"prerelease"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return Release{}, false, err
	}
	if payload.Draft || payload.Prerelease {
		return Release{}, false, nil
	}
	if _, ok := parseVersion(payload.TagName); !ok {
		return Release{}, false, nil
	}
	ver := strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(payload.TagName), "v"), "V")
	url := strings.TrimSpace(payload.HTMLURL)
	if !strings.HasPrefix(url, "https://") && !strings.HasPrefix(url, "http://") {
		url = DefaultReleaseWebURL
	}
	return Release{
		Version: ver,
		Tag:     "v" + ver,
		URL:     url,
	}, true, nil
}

func (c *Checker) loadState() persistedState {
	if c.cfg.StatePath == "" {
		return persistedState{}
	}
	data, err := os.ReadFile(c.cfg.StatePath)
	if err != nil {
		return persistedState{}
	}
	var st persistedState
	if json.Unmarshal(data, &st) != nil {
		return persistedState{}
	}
	return st
}

func (c *Checker) saveState(st persistedState) {
	if c.cfg.StatePath == "" {
		return
	}
	if err := os.MkdirAll(filepath.Dir(c.cfg.StatePath), 0700); err != nil {
		return
	}
	data, err := json.Marshal(st)
	if err != nil {
		return
	}
	tmp, err := os.CreateTemp(filepath.Dir(c.cfg.StatePath), ".update-check-*")
	if err != nil {
		return
	}
	name := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(name)
		return
	}
	if err := tmp.Chmod(0600); err != nil {
		_ = tmp.Close()
		_ = os.Remove(name)
		return
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(name)
		return
	}
	if err := os.Rename(name, c.cfg.StatePath); err != nil {
		_ = os.Remove(name)
	}
}
