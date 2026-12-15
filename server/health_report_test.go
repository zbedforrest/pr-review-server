package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"pr-review-server/db"
	"pr-review-server/pkg/alerts"
	"pr-review-server/pkg/health"
)

func seedLease(t *testing.T, database *db.GormDB) {
	t.Helper()
	ok, err := database.TryAcquireOrRenewLeadership("prism-test", 1, time.Minute)
	require.NoError(t, err)
	require.True(t, ok)
}

func TestDailyHealth_JobTokenRunsAndStoresAReport(t *testing.T) {
	server, database := newTestServer(t, "tester")
	server.cfg.HealthJobToken = "secret-job-token"
	seedLease(t, database)

	req := httptest.NewRequest(http.MethodPost, "/api/health/daily", nil)
	req.Header.Set("X-Prism-Job-Token", "secret-job-token")
	w := httptest.NewRecorder()
	server.handleDailyHealthJob(w, req)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())

	var got map[string]any
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &got))
	assert.Equal(t, "warn", got["overall"], "an empty day is a quiet day, not a failure")
	assert.Contains(t, got["headline"], "Quiet day")
	autoReview := got["metrics"].(map[string]any)["auto_review"].(map[string]any)
	assert.Equal(t, float64(4), autoReview["daily_round_cap"], "the report carries the cap the poller enforces")
	assert.Equal(t, float64(0), autoReview["rounds_per_pr_per_day"].(map[string]any)["pr_days"])

	rows, err := database.ListHealthReports(5)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	assert.Equal(t, "warn", rows[0].Overall)
	assert.True(t, strings.HasPrefix(rows[0].Markdown, "# PRism daily health"))
}

func TestDailyHealth_JobRejectsMissingOrWrongToken(t *testing.T) {
	server, _ := newTestServer(t, "tester")
	server.cfg.HealthJobToken = "secret-job-token"
	for _, token := range []string{"", "nope"} {
		req := httptest.NewRequest(http.MethodPost, "/api/health/daily", nil)
		if token != "" {
			req.Header.Set("X-Prism-Job-Token", token)
		}
		w := httptest.NewRecorder()
		server.handleDailyHealthJob(w, req)
		assert.Equal(t, http.StatusUnauthorized, w.Code, "token %q", token)
	}
	server.cfg.HealthJobToken = ""
	req := httptest.NewRequest(http.MethodPost, "/api/health/daily", nil)
	req.Header.Set("X-Prism-Job-Token", "")
	w := httptest.NewRecorder()
	server.handleDailyHealthJob(w, req)
	assert.Equal(t, http.StatusServiceUnavailable, w.Code, "an unconfigured job token never matches")
}

func TestDailyHealth_ReadReturnsLatestReportsAndMarkdown(t *testing.T) {
	server, database := newTestServer(t, "tester")
	server.cfg.HealthJobToken = "secret-job-token"
	seedLease(t, database)
	req := httptest.NewRequest(http.MethodPost, "/api/health/daily", nil)
	req.Header.Set("X-Prism-Job-Token", "secret-job-token")
	server.handleDailyHealthJob(httptest.NewRecorder(), req)

	w := httptest.NewRecorder()
	server.handleDailyHealth(w, httptest.NewRequest(http.MethodGet, "/api/health/daily?limit=3", nil))
	require.Equal(t, http.StatusOK, w.Code)
	var got struct {
		Reports []map[string]any `json:"reports"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &got))
	require.Len(t, got.Reports, 1)
	assert.Equal(t, "warn", got.Reports[0]["overall"])

	w = httptest.NewRecorder()
	server.handleDailyHealth(w, httptest.NewRequest(http.MethodGet, "/api/health/daily?format=md", nil))
	require.Equal(t, http.StatusOK, w.Code)
	assert.True(t, strings.HasPrefix(w.Header().Get("Content-Type"), "text/markdown"))
	assert.Contains(t, w.Body.String(), "# PRism daily health")
}

func TestDailyHealth_PostsANotOKReportToSlackOncePerDay(t *testing.T) {
	var posts []string
	slack := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		var body struct {
			Text string `json:"text"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		posts = append(posts, body.Text)
	}))
	defer slack.Close()

	server, database := newTestServer(t, "tester")
	server.cfg.HealthJobToken = "secret-job-token"
	server.SetAlerts(alerts.NewSlack(slack.URL))
	run := func() {
		req := httptest.NewRequest(http.MethodPost, "/api/health/daily", nil)
		req.Header.Set("X-Prism-Job-Token", "secret-job-token")
		w := httptest.NewRecorder()
		server.handleDailyHealthJob(w, req)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	}
	run()
	require.Len(t, posts, 1, "no poller lease is critical")
	assert.Contains(t, posts[0], "PRism daily health: *CRITICAL*")
	assert.Contains(t, posts[0], "• *poller lease* (critical): no poller lease row")
	assert.NotContains(t, posts[0], "queue age", "checks that are OK are left out")
	run()
	require.Len(t, posts, 1, "a rerun on the same day does not post again")

	rows, err := database.ListHealthReports(5)
	require.NoError(t, err)
	require.Len(t, rows, 1)
}

func TestPostHealthSummary_SkipsOKStandingWarningsAndAMissingWebhook(t *testing.T) {
	posts := 0
	slack := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { posts++ }))
	defer slack.Close()
	server, _ := newTestServer(t, "tester")
	bad := health.Report{Overall: health.StatusWarn, WindowEnd: time.Now(), Headline: "WARN",
		Checks: []health.Check{{Name: "dependencies", Status: health.StatusWarn}}}
	server.postHealthSummary(context.Background(), bad)
	server.SetAlerts(alerts.NewSlack(slack.URL))
	server.postHealthSummary(context.Background(), health.Report{Overall: health.StatusOK, WindowEnd: time.Now()})
	standing := health.Report{Overall: health.StatusWarn, WindowEnd: time.Now(),
		Checks: []health.Check{{Name: "PR error messages", Status: health.StatusWarn}}}
	server.postHealthSummary(context.Background(), standing)
	assert.Equal(t, 0, posts)
	server.postHealthSummary(context.Background(), bad)
	assert.Equal(t, 1, posts)
}
