package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"time"

	"github.com/chelmertz/elly/internal/types"
)

// maxHealthTTL caps a health report's expiry. It sits above the longest
// expiry claude-review sends (rowTTL in its schedule.go: up to 2 h to the
// next tick plus a margin), so a report that lapses means no tick ran; and
// it bounds how long one stray "ok" can hide an outage. Both sides pin the
// literal in a test.
const maxHealthTTL = 3 * time.Hour

// silentAfterStart is how long an expected source may go unheard after elly
// starts before the page says it never reported: one maxHealthTTL, the
// longest a working source can take.
const silentAfterStart = maxHealthTTL

// validateHealth parses a health PUT. Its errors go back to the writer.
func validateHealth(source string, body io.Reader, expected []string, now time.Time) (types.SourceHealth, error) {
	var req struct {
		Status     string `json:"status"`
		Note       string `json:"note"`
		NextTickAt string `json:"nextTickAt"`
		ExpiresAt  string `json:"expiresAt"`
	}
	dec := json.NewDecoder(body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		return types.SourceHealth{}, fmt.Errorf("invalid body: %w", err)
	}
	// A consistency check, not authentication: any process that can read
	// the token can name any source (DECISIONS 2026-11-25). It keeps junk
	// and retired sources off the page.
	if !slices.Contains(expected, source) {
		return types.SourceHealth{}, errors.New("source is not named in -health-sources")
	}
	if !slices.Contains(types.HealthStatuses, req.Status) {
		return types.SourceHealth{}, errors.New("status must be ok, paused, held, failing or auth")
	}
	if err := plainText(req.Note, maxAnnotationNote); err != nil {
		return types.SourceHealth{}, fmt.Errorf("note: %w", err)
	}
	expires, err := time.Parse(time.RFC3339, req.ExpiresAt)
	if err != nil {
		return types.SourceHealth{}, fmt.Errorf("expiresAt: %w", err)
	}
	if ttl := expires.Sub(now); ttl < minAnnotationTTL || ttl > maxHealthTTL {
		return types.SourceHealth{}, fmt.Errorf("expiresAt must be between %v and %v from now", minAnnotationTTL, maxHealthTTL)
	}
	next, err := time.Parse(time.RFC3339, req.NextTickAt)
	if err != nil {
		return types.SourceHealth{}, fmt.Errorf("nextTickAt: %w", err)
	}
	return types.SourceHealth{Source: source, Status: req.Status, Note: req.Note, At: now, NextTickAt: next, ExpiresAt: expires}, nil
}

func registerHealthRoute(mux *http.ServeMux, cfg HttpServerConfig, authorized func(http.ResponseWriter, *http.Request) bool) {
	mux.HandleFunc("PUT /api/v0/sources/{source}/health", func(w http.ResponseWriter, r *http.Request) {
		if !authorized(w, r) {
			return
		}
		h, err := validateHealth(r.PathValue("source"), http.MaxBytesReader(w, r.Body, maxAnnotationBody), cfg.HealthSources, time.Now())
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if err := cfg.Store.PutSourceHealth(h); err != nil {
			cfg.logger().Error("could not store source health", "error", err)
			http.Error(w, "could not store the report", http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
}

// HealthBanner is one line of the page's sticky banner. ReloadAt is when it
// may change by time alone (a report expiring), so the page re-renders then.
type HealthBanner struct {
	Text     string
	ReloadAt string
}

// healthView is the page's banner lines and its quiet "ticked" lines, one
// per expected source, in the order of expected. A failing source shows
// from its second run in a row, as ReviewTickFailing does: one blip is left
// to the next run. Rows of sources no longer expected are ignored.
func healthView(rows []types.SourceHealth, expected []string, started, now time.Time) (banners []HealthBanner, quiet []HealthBanner) {
	for _, src := range expected {
		i := slices.IndexFunc(rows, func(h types.SourceHealth) bool { return h.Source == src })
		if i < 0 {
			if now.Sub(started) >= silentAfterStart {
				banners = append(banners, HealthBanner{Text: src + " has not reported to this elly"})
			} else {
				quiet = append(quiet, HealthBanner{Text: src + " has not reported yet", ReloadAt: rfc(started.Add(silentAfterStart))})
			}
			continue
		}
		h := rows[i]
		if !now.Before(h.ExpiresAt) {
			banners = append(banners, HealthBanner{Text: src + " has not reported since " + clock(h.At, now)})
			continue
		}
		reload := rfc(h.ExpiresAt)
		switch h.Status {
		case types.HealthPaused:
			banners = append(banners, HealthBanner{Text: src + " paused since " + clock(h.Since, now) + ": " + h.Note, ReloadAt: reload})
		case types.HealthAuth:
			banners = append(banners, HealthBanner{Text: src + " stopped since " + clock(h.Since, now) + ": " + h.Note, ReloadAt: reload})
		case types.HealthHeld:
			banners = append(banners, HealthBanner{Text: src + " held since " + clock(h.Since, now) + ": " + h.Note, ReloadAt: reload})
		case types.HealthFailing:
			if h.Runs >= 2 {
				banners = append(banners, HealthBanner{Text: fmt.Sprintf("%s failing since %s (%d runs): %s", src, clock(h.Since, now), h.Runs, h.Note), ReloadAt: reload})
				continue
			}
			quiet = append(quiet, HealthBanner{Text: src + " failed once at " + clock(h.At, now) + "; next " + clock(h.NextTickAt, now), ReloadAt: reload})
		default:
			quiet = append(quiet, HealthBanner{Text: src + " ticked " + clock(h.At, now) + " · next " + clock(h.NextTickAt, now), ReloadAt: reload})
		}
	}
	return banners, quiet
}

// clock is t in local time: "15:04" today, "Mon 15:04" within a week,
// "2 Jan 15:04" before that.
func clock(t, now time.Time) string {
	t, now = t.Local(), now.Local()
	switch {
	case t.YearDay() == now.YearDay() && t.Year() == now.Year():
		return t.Format("15:04")
	case now.Sub(t) < 6*24*time.Hour && now.Sub(t) > -6*24*time.Hour:
		return t.Format("Mon 15:04")
	}
	return t.Format("2 Jan 15:04")
}

func rfc(t time.Time) string { return t.UTC().Format(time.RFC3339) }
