package server

import (
	"encoding/json"
	"log"
	"net/http"
	"strconv"
	"time"

	"pr-review-server/db"
)

const reviewQualityPath = "/api/telemetry/review-quality"

type reviewQualityStore interface {
	ReviewQualitySince(since time.Time) (*db.ReviewQuality, error)
}

// reviewQualityWindowStart is the Monday (UTC) on or before the first day of
// the window, because the panel charts whole Monday-start weeks.
func reviewQualityWindowStart(now time.Time, days int) time.Time {
	since := now.UTC().Truncate(24*time.Hour).AddDate(0, 0, -(days - 1))
	return since.AddDate(0, 0, -((int(since.Weekday()) + 6) % 7))
}

// handleReviewQuality serves comment grade counts per day and the revisions
// that booted in the window. Counts only, for any signed-in user.
func (s *Server) handleReviewQuality(w http.ResponseWriter, r *http.Request) {
	if !allowGetOrHead(w, r) {
		return
	}
	store, ok := s.db.(reviewQualityStore)
	if !ok {
		http.Error(w, "Not found", http.StatusNotFound)
		return
	}
	days := 90
	if parsed, err := strconv.Atoi(r.URL.Query().Get("days")); err == nil && parsed > 0 && parsed <= 365 {
		days = parsed
	}
	stats, err := store.ReviewQualitySince(reviewQualityWindowStart(time.Now(), days))
	if err != nil {
		log.Printf("[TELEMETRY] Error fetching review quality: %v", err)
		http.Error(w, "Failed to fetch review quality", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate")
	_ = json.NewEncoder(w).Encode(stats)
}
