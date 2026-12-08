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

// handleReviewQuality serves comment grade counts per day and the revisions
// that booted in the window. Counts only, for any signed-in user.
func (s *Server) handleReviewQuality(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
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
	since := time.Now().UTC().Truncate(24*time.Hour).AddDate(0, 0, -(days - 1))
	stats, err := store.ReviewQualitySince(since)
	if err != nil {
		log.Printf("[TELEMETRY] Error fetching review quality: %v", err)
		http.Error(w, "Failed to fetch review quality", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate")
	_ = json.NewEncoder(w).Encode(stats)
}
