package db

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"pr-review-server/pkg/depwatch"
	"pr-review-server/pkg/health"
)

func TestGormDB_HealthMetrics_CountsTheWindow(t *testing.T) {
	db := newTestDB(t)
	now := time.Date(2026, 9, 10, 14, 0, 0, 0, time.UTC)
	start := now.Add(-24 * time.Hour)
	mk := func(id, status string, completedAgo time.Duration, durationMS int64, fallback bool, code string) {
		completed := now.Add(-completedAgo)
		started := completed.Add(-time.Duration(durationMS) * time.Millisecond)
		require.NoError(t, db.db.Create(&ReviewRunModel{
			RunID: id, RepoOwner: "acme", RepoName: "example", PRNumber: 1, CommitSHA: "abc", TriggerSource: "poller", Status: status,
			RequestedConfigJSON: "{}", EffectiveConfigJSON: "{}", ConfigSourcesJSON: "{}", ConfigHash: "h", ConfigSchemaVersion: 3,
			AcceptedAt: started, QueuedAt: started, StartedAt: &started, CompletedAt: &completed, DurationMS: durationMS,
			ModelFallback: fallback, Verdict: "approve", CriticalCount: 1, TerminalCode: code,
		}).Error)
	}
	mk("r1", ReviewRunStatusCompleted, time.Hour, 300000, false, "")
	mk("r2", ReviewRunStatusCompleted, 2*time.Hour, 500000, true, "")
	mk("r3", ReviewRunStatusFailed, 3*time.Hour, 100000, false, "agent_error")
	mk("r4", ReviewRunStatusCompleted, 30*time.Hour, 200000, false, "") // outside the window
	queuedAt := now.Add(-12 * time.Minute)
	staleStart := now.Add(-3 * time.Hour)
	require.NoError(t, db.db.Create(&ReviewRunModel{
		RunID: "q1", RepoOwner: "acme", RepoName: "example", PRNumber: 2, CommitSHA: "def", TriggerSource: "api_v1", Status: ReviewRunStatusQueued,
		RequestedConfigJSON: "{}", EffectiveConfigJSON: "{}", ConfigSourcesJSON: "{}", ConfigHash: "h", ConfigSchemaVersion: 3,
		AcceptedAt: queuedAt, QueuedAt: queuedAt, StartedAt: &staleStart,
	}).Error)
	attemptStart, attemptEnd := start.Add(-10*time.Minute), start.Add(5*time.Minute)
	require.NoError(t, db.db.Create(&ReviewStageAttemptModel{
		ReviewRunID: "r3", ExecutionAttempt: 1, Stage: "agent", InvocationNumber: 1, AttemptNumber: 1, Status: "failed", ErrorCode: "wall_clock_timeout", StartedAt: &attemptStart, CompletedAt: &attemptEnd,
	}).Error)
	require.NoError(t, db.db.Create(&PollerLeaseModel{ID: "poller", Holder: "prism-00047", ExpiresAt: now.Add(time.Minute), Generation: 1}).Error)
	for _, pr := range []*PR{
		{RepoOwner: "acme", RepoName: "example", PRNumber: 1, PRState: "open"},
		{RepoOwner: "acme", RepoName: "example", PRNumber: 3, PRState: "closed"},
	} {
		pr.LastCommitSHA, pr.Title, pr.Author, pr.Status = "abc", "t", "a", "completed"
		require.NoError(t, db.UpsertPR(pr))
	}

	require.NoError(t, db.UpsertPublishedFinding(testPublished(func(p *PublishedFinding) { p.PublishedAt = now.Add(-time.Hour) })))
	require.NoError(t, db.UpsertPublishedFinding(testPublished(func(p *PublishedFinding) {
		p.Fingerprint, p.Kind, p.CommentID, p.PublishedAt = "summary", PublishedKindSummary, 77, now.Add(-time.Hour)
	})))
	_, err := db.RecordPublishedReply(&PublishedReply{RepoOwner: "acme", RepoName: "example", PRNumber: 1, RootCommentID: 1, AuthorCommentID: 10,
		Fingerprint: "f", AuthorID: 42, Class: "pushback", Action: "reacted", Body: "b", CreatedAt: now.Add(-3 * time.Hour)})
	require.NoError(t, err)
	require.NoError(t, db.db.Model(&PublishedReplyModel{}).Where("author_comment_id = 10").UpdateColumns(map[string]interface{}{"processed_at": now.Add(-3 * time.Hour), "attempts": 1, "updated_at": now.Add(-2 * time.Hour)}).Error)
	_, err = db.RecordPublishedReply(&PublishedReply{RepoOwner: "acme", RepoName: "example", PRNumber: 1, RootCommentID: 1, AuthorCommentID: 11,
		Fingerprint: "f", AuthorID: 42, Class: "pushback", Action: "reacted", Body: "b", CreatedAt: now.Add(-3 * time.Hour)})
	require.NoError(t, err)
	require.NoError(t, db.db.Model(&PublishedReplyModel{}).Where("author_comment_id = 11").UpdateColumn("processed_at", now.Add(-3*time.Hour)).Error)
	_, err = db.RecordPublishedReply(&PublishedReply{RepoOwner: "acme", RepoName: "example", PRNumber: 1, RootCommentID: 1, AuthorCommentID: 12,
		Fingerprint: "f", AuthorID: 42, Class: "pushback", Action: "reacted", Body: "b", CreatedAt: now.Add(-3 * time.Hour)})
	require.NoError(t, err)
	require.NoError(t, db.db.Model(&PublishedReplyModel{}).Where("author_comment_id = 12").UpdateColumns(map[string]interface{}{"processed_at": now.Add(-3 * time.Hour), "attempts": 1, "updated_at": now.Add(-10 * time.Minute)}).Error)
	_, err = db.RecordPublishedReply(&PublishedReply{RepoOwner: "acme", RepoName: "example", PRNumber: 3, RootCommentID: 1, AuthorCommentID: 13,
		Fingerprint: "f", AuthorID: 42, Class: "pushback", Action: "reacted", Body: "b", CreatedAt: now.Add(-3 * time.Hour)})
	require.NoError(t, err)
	require.NoError(t, db.db.Model(&PublishedReplyModel{}).Where("author_comment_id = 13").UpdateColumns(map[string]interface{}{"processed_at": now.Add(-3 * time.Hour), "attempts": 1, "updated_at": now.Add(-3 * time.Hour)}).Error)

	user := &User{GitHubID: -1, GitHubUsername: "prism_system"}
	require.NoError(t, db.CreateUser(user))
	require.NoError(t, db.CreateTelemetryEvents([]TelemetryEvent{
		{UserID: user.ID, Action: health.ActionRepeatedPost, Label: "fp=a.go:1:x"},
		{UserID: user.ID, Action: health.ActionRepeatedPost, Label: "fp=b.go:2:y"},
		{UserID: user.ID, Action: health.ActionSameCommitResolve, Label: "fp=a.go:1:x"},
		{UserID: user.ID, Action: "reply_decision", Label: "x"},
		{UserID: user.ID, Action: "search", Label: "not a health action"},
	}))
	require.NoError(t, db.db.Model(&TelemetryEventModel{}).Where("user_id = ?", user.ID).UpdateColumn("created_at", now.Add(-time.Hour)).Error)

	m, err := db.HealthMetrics(start, now, now, nil)
	require.NoError(t, err)
	assert.Equal(t, map[string]int{health.ActionRepeatedPost: 2, health.ActionSameCommitResolve: 1, "reply_decision": 1}, m.Telemetry)
	assert.Equal(t, 3, m.Runs.Total)
	assert.Equal(t, map[string]int{"completed": 2, "failed": 1}, m.Runs.ByStatus)
	assert.Equal(t, 1, m.Runs.ModelFallbacks)
	assert.ElementsMatch(t, []int64{300000, 500000}, m.Runs.DurationsMS)
	assert.Equal(t, map[string]int{"agent_error": 1}, m.Runs.ByTerminalCode)
	assert.Equal(t, 3, m.Runs.Criticals)
	assert.Equal(t, 1, m.Attempts["agent/wall_clock_timeout"])
	assert.Equal(t, 1, m.Queue.Queued)
	assert.InDelta(t, (12 * time.Minute).Seconds(), m.Queue.OldestQueuedAge.Seconds(), 1, "a requeued run is aged from queued_at, not its old start")
	assert.True(t, m.Lease.Present)
	assert.Equal(t, "prism-00047", m.Lease.Holder)
	assert.Equal(t, 1, m.Publish.Summaries)
	assert.Equal(t, 1, m.Publish.Inline)
	assert.Equal(t, 4, m.Replies.Handled)
	assert.Equal(t, 1, m.Replies.StuckPending, "untouched rows, rows active in the last hour, and rows on PRs the scan no longer visits are not stuck")
	assert.Empty(t, m.AutoReview.RoundsPerPRDay, "no automatic runs in this window")
}

func TestGormDB_HealthMetrics_RoundsPerPRDay(t *testing.T) {
	db := newTestDB(t)
	now := time.Date(2026, 9, 10, 14, 0, 0, 0, time.UTC)
	start := now.Add(-24 * time.Hour)
	auto := func(id string, number int, acceptedAgo time.Duration, status string) {
		accepted := now.Add(-acceptedAgo)
		require.NoError(t, db.db.Create(&ReviewRunModel{
			RunID: id, RepoOwner: "acme", RepoName: "example", PRNumber: number, CommitSHA: "abc", TriggerSource: ReviewTriggerAutoReady, Status: status,
			RequestedConfigJSON: "{}", EffectiveConfigJSON: "{}", ConfigSourcesJSON: "{}", ConfigHash: "h", ConfigSchemaVersion: 3,
			AcceptedAt: accepted, QueuedAt: accepted, CompletedAt: &accepted,
		}).Error)
	}
	auto("d1", 5, time.Hour, ReviewRunStatusCompleted)
	auto("d2", 5, 2*time.Hour, ReviewRunStatusCompleted)
	auto("d3", 5, 3*time.Hour, ReviewRunStatusFailed)
	auto("d4", 5, 15*time.Hour, ReviewRunStatusCompleted)
	auto("d5", 5, 25*time.Hour, ReviewRunStatusCompleted)
	auto("d6", 6, 4*time.Hour, ReviewRunStatusCompleted)
	auto("d7", 6, 5*time.Hour, ReviewRunStatusCancelled)
	auto("d8", 6, 6*time.Hour, ReviewRunStatusTimedOut)
	auto("d9", 6, 7*time.Hour, ReviewRunStatusQueued)

	m, err := db.HealthMetrics(start, now, now, nil)
	require.NoError(t, err)
	assert.Equal(t, []int{1, 2, 1}, m.AutoReview.RoundsPerPRDay, "automatic rounds per PR per UTC day inside the window, oldest day first; cancelled, failed, timed-out and queued runs do not count")
}

func TestGormDB_HealthReports_RoundTrip(t *testing.T) {
	db := newTestDB(t)
	now := time.Date(2026, 9, 10, 14, 0, 0, 0, time.UTC)
	require.NoError(t, db.SaveHealthReport(&HealthReport{WindowStart: now.Add(-24 * time.Hour), WindowEnd: now, Overall: "ok", Headline: "fine", ReportJSON: `{"a":1}`, Markdown: "# ok", CreatedAt: now}))
	require.NoError(t, db.SaveHealthReport(&HealthReport{WindowStart: now, WindowEnd: now.Add(24 * time.Hour), Overall: "warn", Headline: "meh", ReportJSON: `{}`, Markdown: "# warn", CreatedAt: now.Add(24 * time.Hour)}))
	rows, err := db.ListHealthReports(1)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	assert.Equal(t, "warn", rows[0].Overall)
	assert.Equal(t, "# warn", rows[0].Markdown)

	require.NoError(t, db.SaveHealthReport(&HealthReport{WindowStart: now.Add(time.Hour), WindowEnd: now.Add(25 * time.Hour), Overall: "ok", Headline: "retry", ReportJSON: `{}`, Markdown: "# ok again", CreatedAt: now.Add(25 * time.Hour)}))
	rows, err = db.ListHealthReports(10)
	require.NoError(t, err)
	require.Len(t, rows, 2, "a rerun for the same UTC day replaces that day's report")
	assert.Equal(t, "# ok again", rows[0].Markdown)
}

func TestGormDB_HealthMetrics_BudgetsEachRunByItsProfile(t *testing.T) {
	db := newTestDB(t)
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	started := now.Add(-30 * time.Minute)
	for i, profile := range []string{"lite", "full"} {
		require.NoError(t, db.db.Create(&ReviewRunModel{
			RunID: fmt.Sprintf("r%d", i), RepoOwner: "acme", RepoName: "example", PRNumber: i + 1, CommitSHA: "abc",
			TriggerSource: ReviewTriggerAutoReady, Status: ReviewRunStatusRunning, Profile: profile, AgentWallClockSec: 360,
			RequestedConfigJSON: "{}", EffectiveConfigJSON: "{}", ConfigSourcesJSON: "{}", ConfigHash: "h", ConfigSchemaVersion: 3,
			AcceptedAt: started, QueuedAt: started, StartedAt: &started,
		}).Error)
	}
	var seen []string
	budget := func(profile string, wall int) time.Duration {
		seen = append(seen, profile)
		if profile == "lite" {
			return 42 * time.Minute
		}
		return 18 * time.Minute
	}

	m, err := db.HealthMetrics(now.Add(-24*time.Hour), now, now, budget)
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"lite", "full"}, seen, "the budget sees each run's profile")
	assert.Equal(t, 1, m.Queue.RunningOverBudget, "the 30-minute lite run is inside its size-scaled budget, the full run is not")
}

func TestGormDB_HealthMetrics_NamesErrorsAndRedactsSecrets(t *testing.T) {
	db := newTestDB(t)
	now := time.Date(2026, 9, 10, 14, 0, 0, 0, time.UTC)
	for n, message := range map[int]string{
		1: "review run abandoned after lease expiry",
		2: "clone failed: fatal: unable to access 'https://x-access-token:ghs_abcdefgh12345678@github.com/acme/example.git/'",
		3: "review run abandoned after lease expiry",
		4: "",
	} {
		require.NoError(t, db.UpsertPR(&PR{RepoOwner: "acme", RepoName: "example", PRNumber: n, PRState: "open", LastCommitSHA: "abc", Title: "t", Author: "a", Status: "completed"}))
		if message != "" {
			require.NoError(t, db.SetPRError("acme", "example", n, message))
		}
	}
	user := &User{GitHubID: -1, GitHubUsername: "prism_system"}
	require.NoError(t, db.CreateUser(user))
	require.NoError(t, db.CreateTelemetryEvents([]TelemetryEvent{
		{UserID: user.ID, Action: "reply_scan_error", Label: "acme/example#1: list review comments: 502 Bad Gateway", PROwner: "acme", PRRepo: "example", PRNumber: 1},
		{UserID: user.ID, Action: "reply_link_error", Label: "acme/example#2: list review comments: 502 Bad Gateway", PROwner: "acme", PRRepo: "example", PRNumber: 2},
		{UserID: user.ID, Action: "reply_scan_error", Label: "list open PRs: token=ghp_abcdefgh12345678 rejected"},
		{UserID: user.ID, Action: "reply_decision", Label: "not an error"},
	}))
	require.NoError(t, db.db.Model(&TelemetryEventModel{}).Where("user_id = ?", user.ID).UpdateColumn("created_at", now.Add(-time.Hour)).Error)
	require.NoError(t, db.CreateTelemetryEvents([]TelemetryEvent{{UserID: user.ID, Action: "reply_scan_error", Label: "outside the window"}}))
	require.NoError(t, db.db.Model(&TelemetryEventModel{}).Where("label = ?", "outside the window").UpdateColumn("created_at", now.Add(-30*time.Hour)).Error)

	m, err := db.HealthMetrics(now.Add(-24*time.Hour), now, now, nil)
	require.NoError(t, err)
	assert.Equal(t, 3, m.PRErrors)
	assert.Equal(t, []health.ErrorDetail{
		{Text: "review run abandoned after lease expiry", Count: 2, PRs: []string{"acme/example#1", "acme/example#3"}},
		{Text: "clone failed: fatal: unable to access 'https://x-access-token:[redacted]'", Count: 1, PRs: []string{"acme/example#2"}},
	}, m.PRErrorDetails)
	assert.Equal(t, []health.ErrorDetail{
		{Text: "list review comments: 502 Bad Gateway", Count: 2, PRs: []string{"acme/example#1", "acme/example#2"}},
		{Text: "list open PRs: token=[redacted] rejected", Count: 1, PRs: []string{}},
	}, m.ReplyErrors)
	body, err := json.Marshal(health.Evaluate(m))
	require.NoError(t, err)
	assert.NotContains(t, string(body), "abcdefgh12345678")
}

func TestGormDB_HealthMetrics_AttemptTotalsBaselineAndDependencies(t *testing.T) {
	g := newTestDB(t)
	now := time.Date(2026, 9, 10, 14, 0, 0, 0, time.UTC)
	start := now.Add(-24 * time.Hour)
	n := 0
	attempts := func(count int, stage, status, code string, ago time.Duration) {
		for i := 0; i < count; i++ {
			n++
			at := now.Add(-ago)
			require.NoError(t, g.db.Create(&ReviewStageAttemptModel{
				ReviewRunID: "run", ExecutionAttempt: 1, Stage: stage, InvocationNumber: n, AttemptNumber: 1,
				Status: status, ErrorCode: code, StartedAt: &at, CompletedAt: &at,
			}).Error)
		}
	}
	attempts(6, "agent", "completed", "", time.Hour)
	attempts(2, "agent", "failed", "deadline_exceeded", 2*time.Hour)
	attempts(3, "agent", "failed", "context_canceled", 2*time.Hour)
	attempts(1, "agent", "started", "", time.Hour)
	attempts(1, "ensemble_merge", "completed", "", time.Hour)
	attempts(10, "agent", "completed", "", 3*24*time.Hour)
	attempts(1, "agent", "failed", "deadline_exceeded", 3*24*time.Hour)
	attempts(1, "agent", "failed", "agent_failed", 6*24*time.Hour)
	attempts(4, "agent", "failed", "deadline_exceeded", 9*24*time.Hour)
	require.NoError(t, g.AddDependencyCalls([]depwatch.Rollup{
		{Hour: now.Add(-2 * time.Hour), Dependency: depwatch.Jev, Calls: 9},
		{Hour: now.Add(-2 * time.Hour), Dependency: depwatch.Jev, Code: depwatch.CodeHTTP429, Calls: 1, Failures: 1},
		{Hour: now.Add(-40 * time.Hour), Dependency: depwatch.Jev, Calls: 50},
	}))

	m, err := g.HealthMetrics(start, now, now, nil)
	require.NoError(t, err)
	require.Equal(t, map[string]int{"agent/deadline_exceeded": 2, "agent/context_canceled": 3}, m.Attempts)
	require.Equal(t, map[string]int{"agent": 8, "ensemble_merge": 1}, m.AttemptTotals, "started and cancelled attempts are not finished attempts")
	require.Equal(t, map[string]int{"agent": 12}, m.AttemptBaseline.Totals, "the baseline is the 7 days before the window")
	require.Equal(t, map[string]int{"agent/deadline_exceeded": 1, "agent/agent_failed": 1}, m.AttemptBaseline.Failed)
	require.Equal(t, []depwatch.Stats{{Dependency: depwatch.Jev, Calls: 10, Failures: 1, FailureRate: 0.1,
		TopCodes: []depwatch.CodeCount{{Code: depwatch.CodeHTTP429, Count: 1}}}}, m.Dependencies)
}
