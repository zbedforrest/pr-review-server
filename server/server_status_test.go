package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"pr-review-server/db"
	"pr-review-server/pkg/depwatch"
	"pr-review-server/pkg/depwatch/depwatchtest"
	"pr-review-server/poller"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBuildStatusSnapshot_IncludesCurrentStatusAndAbsoluteTimes(t *testing.T) {
	server, database := newTestServer(t, "status-user")
	defer database.Close()

	server.startTime = time.Now().Add(-2 * time.Minute)

	completedAt := time.Now().Add(-5 * time.Minute)
	require.NoError(t, database.UpsertPR(&db.PR{
		RepoOwner:      "owner",
		RepoName:       "repo",
		PRNumber:       1,
		LastCommitSHA:  "sha-1",
		Status:         "completed",
		Title:          "Completed PR",
		Author:         "alice",
		LastReviewedAt: &completedAt,
	}))

	require.NoError(t, database.UpsertPR(&db.PR{
		RepoOwner:     "owner",
		RepoName:      "repo",
		PRNumber:      2,
		LastCommitSHA: "sha-2",
		Status:        "pending",
		Title:         "",
		Author:        "",
	}))

	require.NoError(t, database.UpsertPR(&db.PR{
		RepoOwner:     "owner",
		RepoName:      "repo",
		PRNumber:      3,
		LastCommitSHA: "sha-3",
		Status:        "generating",
		Title:         "Generating PR",
		Author:        "bob",
	}))

	snapshot, err := server.buildStatusSnapshot(context.Background())
	require.NoError(t, err)
	require.NotNil(t, snapshot)

	assert.Equal(t, 1, snapshot.Counts.Completed)
	assert.Equal(t, 1, snapshot.Counts.Pending)
	assert.Equal(t, 1, snapshot.Counts.Generating)
	assert.Equal(t, 0, snapshot.Counts.Error)
	assert.Equal(t, 1, snapshot.MissingMetadataCount)
	assert.False(t, snapshot.ReviewerRunning)
	assert.Equal(t, 0, snapshot.ReviewerDurationSeconds)
	assert.Nil(t, snapshot.ReviewerStartedAtUnix)
	assert.Nil(t, snapshot.NextPollAtUnix)
	assert.Greater(t, snapshot.UptimeSeconds, 0)
	assert.NotZero(t, snapshot.ServerTimeUnix)
	assert.NotZero(t, snapshot.ServerStartedAtUnix)
	assert.NotZero(t, snapshot.Timestamp)

	require.Len(t, snapshot.RecentCompletions, 1)
	assert.Equal(t, 1, snapshot.RecentCompletions[0].Number)
	assert.Equal(t, "owner/repo", snapshot.RecentCompletions[0].Repo)
	assert.NotEmpty(t, snapshot.RecentCompletions[0].ReviewedAt)
}

func TestHandleStatus_ReportsPollingEnabled(t *testing.T) {
	server, database := newTestServer(t, "status-user")
	defer database.Close()

	fetchStatusJSON := func() map[string]any {
		t.Helper()
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/api/status", nil)
		server.handleStatus(rec, req)
		require.Equal(t, http.StatusOK, rec.Code)

		var payload map[string]any
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &payload))
		return payload
	}

	assert.Equal(t, true, fetchStatusJSON()["polling_enabled"])

	server.cfg.DisablePolling = true
	assert.Equal(t, false, fetchStatusJSON()["polling_enabled"])
}

func TestBuildStatusSnapshot_RecentCompletionsOrderedByMostRecentAttempt(t *testing.T) {
	server, database := newTestServer(t, "status-user")
	defer database.Close()

	now := time.Now().UTC().Truncate(time.Second)
	created1 := now.Add(-4 * time.Hour)
	created2 := now.Add(-3 * time.Hour)
	created3 := now.Add(-2 * time.Hour)
	created4 := now.Add(-1 * time.Hour)
	created5 := now.Add(-10 * time.Minute)

	reviewed1 := now.Add(-30 * time.Minute)
	reviewed2 := now.Add(-1 * time.Minute)
	reviewed3 := now.Add(-10 * time.Minute)
	reviewed4 := now.Add(-5 * time.Minute)
	reviewed5 := now.Add(-20 * time.Minute)

	for _, pr := range []*db.PR{
		{
			RepoOwner:      "acme",
			RepoName:       "example",
			PRNumber:       1,
			LastCommitSHA:  "sha-1",
			Status:         "completed",
			CreatedAt:      &created1,
			LastReviewedAt: &reviewed1,
		},
		{
			RepoOwner:      "acme",
			RepoName:       "example",
			PRNumber:       2,
			LastCommitSHA:  "sha-2",
			Status:         "completed",
			CreatedAt:      &created2,
			LastReviewedAt: &reviewed2,
		},
		{
			RepoOwner:      "acme",
			RepoName:       "example",
			PRNumber:       3,
			LastCommitSHA:  "sha-3",
			Status:         "completed",
			CreatedAt:      &created3,
			LastReviewedAt: &reviewed3,
		},
		{
			RepoOwner:      "acme",
			RepoName:       "example",
			PRNumber:       4,
			LastCommitSHA:  "sha-4",
			Status:         "completed",
			CreatedAt:      &created4,
			LastReviewedAt: &reviewed4,
		},
		{
			RepoOwner:      "acme",
			RepoName:       "example",
			PRNumber:       5,
			LastCommitSHA:  "sha-5",
			Status:         "completed",
			CreatedAt:      &created5,
			LastReviewedAt: &reviewed5,
		},
	} {
		require.NoError(t, database.UpsertPR(pr))
	}

	snapshot, err := server.buildStatusSnapshot(context.Background())
	require.NoError(t, err)
	require.Len(t, snapshot.RecentCompletions, 3)

	assert.Equal(t, []int{2, 4, 3}, []int{
		snapshot.RecentCompletions[0].Number,
		snapshot.RecentCompletions[1].Number,
		snapshot.RecentCompletions[2].Number,
	})
}

func TestHandleReviewerHealth_UsesMostRecentAttempts(t *testing.T) {
	t.Run("recent completions override older errors", func(t *testing.T) {
		server, database := newTestServer(t, "status-user")
		defer database.Close()
		server.cfg.GeminiAPIKey = "test-key"

		now := time.Now().UTC().Truncate(time.Second)
		created1 := now.Add(-4 * time.Hour)
		created2 := now.Add(-3 * time.Hour)
		created3 := now.Add(-2 * time.Hour)
		created4 := now.Add(-1 * time.Hour)

		reviewed1 := now.Add(-3 * time.Hour)
		reviewed2 := now.Add(-2 * time.Hour)
		reviewed3 := now.Add(-5 * time.Minute)
		reviewed4 := now.Add(-1 * time.Minute)

		for _, pr := range []*db.PR{
			{RepoOwner: "acme", RepoName: "example", PRNumber: 1, LastCommitSHA: "s1", Status: "error", CreatedAt: &created1, LastReviewedAt: &reviewed1},
			{RepoOwner: "acme", RepoName: "example", PRNumber: 2, LastCommitSHA: "s2", Status: "error", CreatedAt: &created2, LastReviewedAt: &reviewed2},
			{RepoOwner: "acme", RepoName: "example", PRNumber: 3, LastCommitSHA: "s3", Status: "completed", CreatedAt: &created3, LastReviewedAt: &reviewed3},
			{RepoOwner: "acme", RepoName: "example", PRNumber: 4, LastCommitSHA: "s4", Status: "completed", CreatedAt: &created4, LastReviewedAt: &reviewed4},
		} {
			require.NoError(t, database.UpsertPR(pr))
		}

		req := httptest.NewRequest(http.MethodGet, "/api/reviewer-health", nil)
		rec := httptest.NewRecorder()
		server.handleReviewerHealth(rec, req)
		require.Equal(t, http.StatusOK, rec.Code)

		var body map[string]any
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
		assert.Equal(t, true, body["healthy"])
		assert.Equal(t, "show_columns", body["recommendation"])
	})

	t.Run("most recent failed attempt marks unhealthy regardless of creation order", func(t *testing.T) {
		server, database := newTestServer(t, "status-user")
		defer database.Close()
		server.cfg.GeminiAPIKey = "test-key"

		now := time.Now().UTC().Truncate(time.Second)
		createdOldest := now.Add(-4 * time.Hour)
		createdMiddle := now.Add(-20 * time.Minute)
		createdNewest := now.Add(-10 * time.Minute)

		reviewedOlder1 := now.Add(-15 * time.Minute)
		reviewedMostRecent := now.Add(-1 * time.Minute)
		reviewedOlder2 := now.Add(-10 * time.Minute)

		for _, pr := range []*db.PR{
			{RepoOwner: "acme", RepoName: "example", PRNumber: 10, LastCommitSHA: "s10", Status: "completed", CreatedAt: &createdOldest, LastReviewedAt: &reviewedOlder1},
			{RepoOwner: "acme", RepoName: "example", PRNumber: 11, LastCommitSHA: "s11", Status: "error", CreatedAt: &createdMiddle, LastReviewedAt: &reviewedMostRecent},
			{RepoOwner: "acme", RepoName: "example", PRNumber: 12, LastCommitSHA: "s12", Status: "completed", CreatedAt: &createdNewest, LastReviewedAt: &reviewedOlder2},
		} {
			require.NoError(t, database.UpsertPR(pr))
		}

		req := httptest.NewRequest(http.MethodGet, "/api/reviewer-health", nil)
		rec := httptest.NewRecorder()
		server.handleReviewerHealth(rec, req)
		require.Equal(t, http.StatusOK, rec.Code)

		var body map[string]any
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
		assert.Equal(t, false, body["healthy"])
		assert.Equal(t, "Most recent review attempt failed", body["reason"])
	})
}

func TestHandleStatus_OmitsNextPollWhenPollingDisabled(t *testing.T) {
	server, database := newTestServer(t, "status-user")
	defer database.Close()

	server.SetPoller(newReviewAPITestPoller(database))
	server.cfg.DisablePolling = true

	req := httptest.NewRequest(http.MethodGet, "/api/status", nil)
	rec := httptest.NewRecorder()
	server.handleStatus(rec, req)
	require.Equal(t, http.StatusOK, rec.Code)

	var body map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	assert.Nil(t, body["seconds_until_next_poll"])
	assert.Nil(t, body["next_poll_at_unix"])
}

func TestHandleStatus_ListsDependenciesFromMemoryAndTheRollupTable(t *testing.T) {
	server, database := newTestServer(t, "status-user")
	defer database.Close()
	w := depwatchtest.InstallRules(t, map[string]depwatch.Rule{
		depwatch.Jev: {Rate: 0.5, Window: 30 * time.Minute, MinCalls: 1, Cooldown: time.Hour},
	})
	now := time.Now().UTC()
	require.NoError(t, database.AddDependencyCalls([]depwatch.Rollup{
		{Hour: now.Add(-5 * time.Hour), Dependency: depwatch.OpenRouterFinder, Calls: 80},
		{Hour: now.Add(-5 * time.Hour), Dependency: depwatch.OpenRouterFinder, Code: "deadline_exceeded", Calls: 15, Failures: 15},
		{Hour: now.Add(-5 * time.Hour), Dependency: depwatch.OpenRouterFinder, Code: "agent_failed", Calls: 5, Failures: 5},
		{Hour: now.Add(-3 * time.Hour), Dependency: depwatch.GCS, Calls: 12},
		{Hour: now.Add(-30 * time.Hour), Dependency: depwatch.Jira, Calls: 9},
	}))
	for i := 0; i < 9; i++ {
		w.Record(depwatch.OpenRouterFinder, "finder", true, "", time.Second)
	}
	w.Record(depwatch.OpenRouterFinder, "finder", false, "provider_error", time.Second)
	w.Record(depwatch.Jev, "ask", false, depwatch.CodeHTTP429, time.Second)

	rec := httptest.NewRecorder()
	server.handleStatus(rec, httptest.NewRequest(http.MethodGet, "/api/status", nil))
	require.Equal(t, http.StatusOK, rec.Code)
	var payload struct {
		Dependencies []StatusDependency `json:"dependencies"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &payload))
	require.Equal(t, []StatusDependency{
		{Dependency: depwatch.GCS, Calls24h: 12, TopCodes: []depwatch.CodeCount{}},
		{Dependency: depwatch.Jev, Calls1h: 1, Failures1h: 1, FailureRate1h: 1, Calls24h: 1, Failures24h: 1, FailureRate24h: 1,
			TopCodes: []depwatch.CodeCount{{Code: depwatch.CodeHTTP429, Count: 1}}, Alerting: true},
		{Dependency: depwatch.OpenRouterFinder, Calls1h: 10, Failures1h: 1, FailureRate1h: 0.1, Calls24h: 100, Failures24h: 20, FailureRate24h: 0.2,
			TopCodes: []depwatch.CodeCount{{Code: "deadline_exceeded", Count: 15}, {Code: "agent_failed", Count: 5}}},
	}, payload.Dependencies, "a dependency last called 30 hours ago is left out")
}

func TestHandleStatus_DependenciesIsAnEmptyArrayWithoutCalls(t *testing.T) {
	server, database := newTestServer(t, "status-user")
	defer database.Close()
	rec := httptest.NewRecorder()
	server.handleStatus(rec, httptest.NewRequest(http.MethodGet, "/api/status", nil))
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Body.String(), `"dependencies":[]`)
}

type shortfallPoller struct {
	PollerInterface
	stats poller.FinderShortfallStats
}

func (p shortfallPoller) GetReviewerStatus() (bool, time.Duration)     { return false, 0 }
func (p shortfallPoller) GetSecondsUntilNextPoll() int                 { return 0 }
func (p shortfallPoller) FinderShortfall() poller.FinderShortfallStats { return p.stats }

func TestHandleStatus_ReportsTheFinderShortfallWindow(t *testing.T) {
	server, database := newTestServer(t, "status-user")
	defer database.Close()
	server.SetPoller(shortfallPoller{stats: poller.FinderShortfallStats{
		WindowMinutes: 180, Reviews: 50, ShortByFailure: 4, ShortByFailureShare: 0.08, ShortByCutoff: 5, ShortByCutoffShare: 0.1,
		Fallback: 1, FallbackShare: 0.02, AlertShare: 0.06, FailedFinders: map[string]int{"deadline_exceeded": 6},
	}})
	rec := httptest.NewRecorder()
	server.handleStatus(rec, httptest.NewRequest(http.MethodGet, "/api/status", nil))
	require.Equal(t, http.StatusOK, rec.Code)
	var payload struct {
		FinderShortfall map[string]any `json:"finder_shortfall"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &payload))
	assert.Equal(t, map[string]any{
		"window_minutes": float64(180), "reviews": float64(50), "alert_share": 0.06,
		"short_by_failure": float64(4), "short_by_failure_share": 0.08,
		"short_by_cutoff": float64(5), "short_by_cutoff_share": 0.1,
		"fallback": float64(1), "fallback_share": 0.02,
		"failed_finders": map[string]any{"deadline_exceeded": float64(6)},
	}, payload.FinderShortfall)
}
