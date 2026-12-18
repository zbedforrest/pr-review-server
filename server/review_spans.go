package server

import (
	"errors"
	"log"
	"net/http"
	"path/filepath"
	"strings"
	"syscall"

	"pr-review-server/gcs"
	"pr-review-server/internal/spanflame"
)

const (
	reviewSpansPath = "/reviews/spans/"
	reviewSpansCSP  = "default-src 'none'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'"
)

func (s *Server) registerReviewRoutes(mux *http.ServeMux, withAuth func(http.HandlerFunc) http.Handler) {
	mux.Handle("/reviews/", withAuth(s.handleReviewFromGCS))
	mux.Handle(reviewSpansPath, withAuth(s.handleReviewSpans))
}

func (s *Server) handleReviewSpans(w http.ResponseWriter, r *http.Request) {
	if !allowGetOrHead(w, r) {
		return
	}
	filename := strings.TrimPrefix(r.URL.Path, reviewSpansPath)
	if filename == "" || strings.ContainsRune(filename, 0) {
		http.Error(w, "Invalid filename", http.StatusBadRequest)
		return
	}
	cleaned := filepath.Clean(filename)
	if cleaned == "." || strings.Contains(cleaned, "..") || filepath.IsAbs(cleaned) {
		http.Error(w, "Invalid filename", http.StatusBadRequest)
		return
	}
	if !strings.HasSuffix(cleaned, ".html") {
		http.Error(w, "Review spans not found", http.StatusNotFound)
		return
	}

	sidecarName := gcs.ReviewJSONFileName(cleaned)
	if !isServableReviewObject(filepath.ToSlash(sidecarName)) {
		http.Error(w, "Review spans not found", http.StatusNotFound)
		return
	}
	sidecarBytes, err := s.fetchReviewBytes(r.Context(), sidecarName)
	if errors.Is(err, errReviewNotFound) {
		fallback, fallbackErr := s.immutableFallbackForCanonicalReview(sidecarName)
		if fallbackErr != nil {
			log.Printf("[REVIEWS] Resolve immutable fallback for spans %s: %v", sidecarName, fallbackErr)
			http.Error(w, "Failed to fetch review spans", http.StatusInternalServerError)
			return
		}
		if fallback == "" {
			http.Error(w, "Review spans not found", http.StatusNotFound)
			return
		}
		sidecarName = fallback
		sidecarBytes, err = s.fetchReviewBytes(r.Context(), fallback)
	}
	if err != nil {
		switch {
		case errors.Is(err, errReviewNotFound), errors.Is(err, syscall.EISDIR), errors.Is(err, syscall.ENOTDIR):
			http.Error(w, "Review spans not found", http.StatusNotFound)
		case errors.Is(err, syscall.ENAMETOOLONG):
			http.Error(w, "Invalid filename", http.StatusBadRequest)
		default:
			log.Printf("[REVIEWS] Error fetching sidecar %s for spans: %v", sidecarName, err)
			http.Error(w, "Failed to fetch review spans", http.StatusInternalServerError)
		}
		return
	}

	page, err := spanflame.RenderSidecarHTML(sidecarBytes, sidecarName, "")
	if err != nil {
		if errors.Is(err, spanflame.ErrNoSpans) {
			http.Error(w, "Review spans not found", http.StatusNotFound)
			return
		}
		log.Printf("[REVIEWS] Error rendering spans for %s: %v", sidecarName, err)
		http.Error(w, "Failed to render review spans", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Security-Policy", reviewSpansCSP)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Cache-Control", "private, no-cache, must-revalidate")
	if r.Method == http.MethodHead {
		return
	}
	_, _ = w.Write(page) // nolint:errcheck
}
