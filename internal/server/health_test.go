package server

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/chelmertz/elly/internal/storage"
	"github.com/chelmertz/elly/internal/types"
)

func healthBody(status, note string, expires time.Time) string {
	return `{"status":"` + status + `","note":"` + note + `","nextTickAt":"` + rfc(testNow.Add(5*time.Minute)) + `","expiresAt":"` + rfc(expires) + `"}`
}

func TestValidateHealth(t *testing.T) {
	in15 := testNow.Add(15 * time.Minute)
	expected := []string{"claude-review"}
	cases := []struct {
		name, source, body string
		ok                 bool
	}{
		{"ok", "claude-review", healthBody("ok", "", in15), true},
		{"each status", "claude-review", healthBody("auth", "unlock it", in15), true},
		{"unexpected source", "other", healthBody("ok", "", in15), false},
		{"unknown status", "claude-review", healthBody("down", "", in15), false},
		{"unknown field", "claude-review", strings.Replace(healthBody("ok", "", in15), `{`, `{"extra":1,`, 1), false},
		{"control character", "claude-review", healthBody("failing", `a\u0007b`, in15), false},
		{"format character", "claude-review", healthBody("failing", `a‮b`, in15), false},
		{"note too long", "claude-review", healthBody("failing", strings.Repeat("n", 301), in15), false},
		{"expiry at the cap", "claude-review", healthBody("ok", "", testNow.Add(3*time.Hour)), true},
		{"expiry past the cap", "claude-review", healthBody("ok", "", testNow.Add(3*time.Hour+time.Second)), false},
		{"expiry under the minimum", "claude-review", healthBody("ok", "", testNow.Add(minAnnotationTTL-time.Second)), false},
		{"expiry at the minimum", "claude-review", healthBody("ok", "", testNow.Add(minAnnotationTTL)), true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := validateHealth(c.source, strings.NewReader(c.body), expected, testNow)
			if (err == nil) != c.ok {
				t.Errorf("err %v, want ok %v", err, c.ok)
			}
		})
	}
}

// The cap is a literal claude-review's schedule.go also pins: its longest
// report expiry must stay under it, or every night report is refused.
func TestMaxHealthTTLLiteral(t *testing.T) {
	if maxHealthTTL != 3*time.Hour {
		t.Errorf("maxHealthTTL is %v; claude-review's TestHealthExpiryUnderEllysCap pins 3h", maxHealthTTL)
	}
}

func TestHealthRoute(t *testing.T) {
	store := storage.NewStorage(slog.New(slog.NewTextHandler(io.Discard, nil)), filepath.Join(t.TempDir(), "elly.db"))
	cfg := HttpServerConfig{Store: store, AnnotationToken: "secret", HealthSources: []string{"claude-review"}}
	mux := http.NewServeMux()
	registerAnnotationRoutes(mux, cfg)
	do := func(source, token, b string) int {
		r := httptest.NewRequest("PUT", "/api/v0/sources/"+source+"/health", strings.NewReader(b))
		if token != "" {
			r.Header.Set("Authorization", "Bearer "+token)
		}
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		return w.Code
	}
	good := `{"status":"paused","note":"logged out","nextTickAt":"` + rfc(time.Now().Add(5*time.Minute)) + `","expiresAt":"` + rfc(time.Now().Add(time.Hour)) + `"}`
	if got := do("claude-review", "", good); got != http.StatusUnauthorized {
		t.Errorf("no token: %d", got)
	}
	if got := do("claude-review", "wrong", good); got != http.StatusUnauthorized {
		t.Errorf("wrong token: %d", got)
	}
	if got := do("other", "secret", good); got != http.StatusBadRequest {
		t.Errorf("unexpected source: %d", got)
	}
	if got := do("claude-review", "secret", good); got != http.StatusNoContent {
		t.Errorf("good report: %d", got)
	}
	hs, err := store.SourceHealth()
	if err != nil || len(hs) != 1 || hs[0].Status != types.HealthPaused || hs[0].Note != "logged out" {
		t.Errorf("stored %+v, %v", hs, err)
	}
}

func TestHealthView(t *testing.T) {
	now := testNow
	started := now.Add(-4 * time.Hour)
	row := func(status string, runs int) types.SourceHealth {
		return types.SourceHealth{Source: "claude-review", Status: status, Note: "why", Since: now.Add(-time.Hour), Runs: runs,
			At: now.Add(-time.Minute), NextTickAt: now.Add(4 * time.Minute), ExpiresAt: now.Add(time.Hour)}
	}
	exp := []string{"claude-review"}
	cases := []struct {
		name    string
		rows    []types.SourceHealth
		started time.Time
		banner  string // "" for none
		quiet   string
	}{
		{"ok", []types.SourceHealth{row(types.HealthOK, 3)}, started, "", "claude-review ticked "},
		{"paused", []types.SourceHealth{row(types.HealthPaused, 1)}, started, "claude-review paused since ", ""},
		{"auth at once", []types.SourceHealth{row(types.HealthAuth, 1)}, started, "claude-review stopped since ", ""},
		{"held at once", []types.SourceHealth{row(types.HealthHeld, 1)}, started, "claude-review held since ", ""},
		{"failing once is quiet", []types.SourceHealth{row(types.HealthFailing, 1)}, started, "", "claude-review failed once at "},
		{"failing twice", []types.SourceHealth{row(types.HealthFailing, 2)}, started, "claude-review failing since ", ""},
		{"expired", []types.SourceHealth{func() types.SourceHealth { r := row(types.HealthOK, 1); r.ExpiresAt = now; return r }()}, started, "claude-review has not reported since ", ""},
		{"never, past the grace", nil, started, "claude-review has not reported to this elly", ""},
		{"never, at the grace", nil, now.Add(-silentAfterStart), "claude-review has not reported to this elly", ""},
		{"never, within the grace", nil, now.Add(-time.Hour), "", "claude-review has not reported yet"},
		{"a source no longer expected", []types.SourceHealth{{Source: "gone", Status: types.HealthFailing, Runs: 9, ExpiresAt: now.Add(time.Hour)}, row(types.HealthOK, 1)}, started, "", "claude-review ticked "},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			banners, quiet := healthView(c.rows, exp, c.started, now)
			if c.banner == "" && len(banners) != 0 || c.banner != "" && (len(banners) != 1 || !strings.HasPrefix(banners[0].Text, c.banner)) {
				t.Errorf("banners %+v, want %q", banners, c.banner)
			}
			if c.quiet == "" && len(quiet) != 0 || c.quiet != "" && (len(quiet) != 1 || !strings.HasPrefix(quiet[0].Text, c.quiet)) {
				t.Errorf("quiet %+v, want %q", quiet, c.quiet)
			}
		})
	}
}

// The banner is on the page and in no JSON: /api/v0/prs is read by Claude
// sessions and the i3 widget, which must not take a tool's words as elly's.
func TestHealthBannerOnThePageOnly(t *testing.T) {
	store := storage.NewStorage(slog.New(slog.NewTextHandler(io.Discard, nil)), filepath.Join(t.TempDir(), "elly.db"))
	now := time.Now()
	if err := store.PutSourceHealth(types.SourceHealth{Source: "claude-review", Status: types.HealthPaused, Note: "you were logged out", At: now, NextTickAt: now.Add(time.Hour), ExpiresAt: now.Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if err := store.StoreRepoPrs(storage.PollTokens{}, []types.ViewPr{{Url: "https://github.com/o/r/pull/1", LastUpdated: now, RawJsonResponse: []byte("{}")}}); err != nil {
		t.Fatal(err)
	}
	cfg := HttpServerConfig{Store: store, Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), HealthSources: []string{"claude-review"}, Started: now}
	srv := httptest.NewServer(routes(cfg))
	defer srv.Close()
	get := func(path string) string {
		resp, err := http.Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		b, _ := io.ReadAll(resp.Body)
		return string(b)
	}
	if page := get("/"); !strings.Contains(page, `class="health"`) || !strings.Contains(page, "you were logged out") {
		t.Errorf("no banner on the page")
	}
	if prs := get("/api/v0/prs"); strings.Contains(prs, "logged out") {
		t.Errorf("health leaked into /api/v0/prs")
	}
	if status := get("/api/v0/config/status"); strings.Contains(status, "logged out") {
		t.Errorf("health leaked into /api/v0/config/status")
	}
}
