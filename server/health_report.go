package server

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"log"
	"net/http"
	"strconv"
	"time"

	"pr-review-server/db"
	"pr-review-server/pkg/health"
	"pr-review-server/poller"
)

const (
	dailyHealthPath        = "/api/health/daily"
	healthJobTokenHeader   = "X-Prism-Job-Token"
	defaultHealthReportLim = 7
)

// healthStore is the slice of the database the daily report needs.
type healthStore interface {
	HealthMetrics(start, end, now time.Time, budget func(profile string, agentWallClockSec int) time.Duration) (health.Metrics, error)
	SaveHealthReport(*db.HealthReport) error
	ListHealthReports(limit int) ([]db.HealthReport, error)
}

// handleDailyHealthJob is what Cloud Scheduler calls: it evaluates the
// trailing 24 hours, stores the report, and returns it. The shared job token
// stands in for a user session; an unset token disables the endpoint.
func (s *Server) handleDailyHealthJob(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if s.cfg.HealthJobToken == "" {
		http.Error(w, "health job not configured", http.StatusServiceUnavailable)
		return
	}
	if subtle.ConstantTimeCompare([]byte(r.Header.Get(healthJobTokenHeader)), []byte(s.cfg.HealthJobToken)) != 1 {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	store, ok := s.db.(healthStore)
	if !ok {
		http.Error(w, "health store unavailable", http.StatusNotImplemented)
		return
	}
	// The scan runs first so its items and telemetry fall inside the window.
	outcome := s.scanFeedback(r.Context(), time.Now().UTC())
	report, err := s.runDailyHealth(store, time.Now().UTC(), outcome)
	if err != nil {
		log.Printf("[HEALTH] daily report failed: %v", err)
		http.Error(w, "health report failed", http.StatusInternalServerError)
		return
	}
	log.Printf("[HEALTH] daily report: %s", report.Headline)
	s.postHealthSummary(r.Context(), report)
	w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate")
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(report) // nolint:errcheck
}

// postHealthSummary sends a report that is not OK to the alert channel, once
// per report day. Without a webhook the report is only stored.
func (s *Server) postHealthSummary(ctx context.Context, report health.Report) {
	if s.alerts == nil || report.Overall == health.StatusOK {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	key := "daily_health:" + report.WindowEnd.UTC().Format("2006-01-02")
	if _, err := s.alerts.Post(ctx, key, report.SlackSummary()); err != nil {
		log.Printf("[HEALTH] daily report not posted: %v", err)
	}
}

func (s *Server) runDailyHealth(store healthStore, now time.Time, feedbackRun feedbackOutcome) (health.Report, error) {
	// A run's budget is its lease: the most agent time its profile can grant
	// (its own wall clock, which API callers may raise, the capped-diff and
	// size budgets, an ensemble's fallback), the pipeline margin, and an
	// ensemble's verify, gate and rewrite allowances.
	budget := func(profile string, agentWallClockSec int) time.Duration {
		if agentWallClockSec <= 0 {
			agentWallClockSec = s.cfg.AgentWallClockSec
		}
		if leases, ok := s.poller.(interface {
			ReviewLease(profile string, agentWallClockSec int) time.Duration
		}); ok {
			return leases.ReviewLease(profile, agentWallClockSec)
		}
		return time.Duration(poller.AgentBudgetSeconds(profile, agentWallClockSec))*time.Second + poller.ReviewPipelineMargin
	}
	metrics, err := store.HealthMetrics(now.Add(-24*time.Hour), now, now, budget)
	if err != nil {
		return health.Report{}, err
	}
	metrics.WallClock = time.Duration(s.cfg.AgentWallClockSec) * time.Second
	if status, err := s.db.GetWebhookStatus(now); err != nil {
		log.Printf("[HEALTH] auto-review backlog query failed: %v", err)
	} else {
		metrics.AutoReview.Queued = status.IntentsQueued
		if status.OldestQueuedAt != nil {
			metrics.AutoReview.OldestQueuedAge = now.Sub(*status.OldestQueuedAt)
		}
	}
	metrics.PollingDisabled = s.cfg.DisablePolling
	metrics.AutoReview.DailyRoundCap = poller.DailyRoundCap(s.db, s.cfg)
	if !s.cfg.DisablePolling && s.cfg.AutoReviewSyncDebounceSec > 0 {
		metrics.AutoReview.SyncDebounce = time.Duration(s.cfg.AutoReviewSyncDebounceSec) * time.Second
	}
	metrics.Feedback = s.feedbackMetrics(now, feedbackRun)
	metrics.Quality.Enabled = s.cfg.GraderEnabled && !s.cfg.DisablePolling
	report := health.Evaluate(metrics)
	body, err := json.Marshal(report)
	if err != nil {
		return health.Report{}, err
	}
	return report, store.SaveHealthReport(&db.HealthReport{
		WindowStart: report.WindowStart, WindowEnd: report.WindowEnd, Overall: string(report.Overall), Headline: report.Headline,
		ReportJSON: string(body), Markdown: report.Markdown(), CreatedAt: now,
	})
}

// handleDailyHealth returns stored reports to authenticated users, newest
// first; format=md returns the latest one as readable markdown.
func (s *Server) handleDailyHealth(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	store, ok := s.db.(healthStore)
	if !ok {
		http.Error(w, "health store unavailable", http.StatusNotImplemented)
		return
	}
	limit := defaultHealthReportLim
	if v := r.URL.Query().Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 90 {
			http.Error(w, "limit must be between 1 and 90", http.StatusBadRequest)
			return
		}
		limit = n
	}
	rows, err := store.ListHealthReports(limit)
	if err != nil {
		log.Printf("[HEALTH] list reports: %v", err)
		http.Error(w, "health reports unavailable", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate")
	if r.URL.Query().Get("format") == "md" {
		w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
		if len(rows) == 0 {
			_, _ = w.Write([]byte("# PRism daily health\n\nNo reports yet.\n"))
			return
		}
		_, _ = w.Write([]byte(rows[0].Markdown))
		return
	}
	items := make([]map[string]any, 0, len(rows))
	for _, row := range rows {
		// A malformed stored report must not blank the whole listing.
		var report any = json.RawMessage(row.ReportJSON)
		if !json.Valid([]byte(row.ReportJSON)) {
			report = nil
		}
		items = append(items, map[string]any{
			"id": row.ID, "window_start": row.WindowStart, "window_end": row.WindowEnd, "overall": row.Overall,
			"headline": row.Headline, "report": report, "markdown": row.Markdown, "created_at": row.CreatedAt,
		})
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"reports": items}) // nolint:errcheck
}
