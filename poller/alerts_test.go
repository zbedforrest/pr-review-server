package poller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"pr-review-server/config"
	"pr-review-server/db"
	"pr-review-server/github"
	"pr-review-server/pkg/alerts"
	"pr-review-server/pkg/reviewer/runconfig"
	"pr-review-server/pkg/reviewer/service"
	"pr-review-server/pkg/reviewer/types"
)

func TestFailureCauseNamesKnownFailures(t *testing.T) {
	cases := map[string]string{
		"agent review: agent: clone: git fetch pr (cache): exit status 128 (fatal: couldn't find remote ref pull/327/head\n)": "GitHub has no head ref for the PR",
		"agent review: agent: read stdout: read |0: file already closed (assistant_turns=36)":                                 "every agent run hit the wall clock",
		"error fetching PR diff: error fetching diff: status 406":                                                             "the diff is too large for GitHub to serve",
		"something new\nwith detail": "something new",
	}
	for msg, want := range cases {
		if got := failureCause(errors.New(msg)); got != want {
			t.Errorf("failureCause(%q) = %q, want %q", msg, got, want)
		}
	}
}

func TestAlertReviewFailurePostsOncePerHeadAndCause(t *testing.T) {
	var texts []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]string
		_ = json.Unmarshal(raw, &body)
		texts = append(texts, body["text"])
	}))
	defer srv.Close()
	p := &Poller{cfg: &config.Config{BaseURL: "https://prism.example"}, alerts: alerts.NewSlack(srv.URL)}
	missing := errors.New("git fetch pr (cache): exit status 128 (fatal: couldn't find remote ref pull/7/head\n)")

	p.alertReviewFailure("acme", "example", 7, "dev", "c77bfa67a572", "run-1", missing)
	p.alertReviewFailure("acme", "example", 7, "dev", "c77bfa67a572", "run-2", missing)
	p.alertReviewFailure("acme", "example", 7, "dev", "d88cab00", "run-3", missing)

	if len(texts) != 2 {
		t.Fatalf("want one alert per head, got %d: %q", len(texts), texts)
	}
	first := texts[0]
	for _, want := range []string{"acme/example#7", "`c77bfa6`", "author dev", "GitHub has no head ref for the PR", "https://prism.example/api/v1/review-runs/run-1"} {
		if !strings.Contains(first, want) {
			t.Errorf("alert lacks %q:\n%s", want, first)
		}
	}
}

func TestOversizedDiffAlertsOncePerPR(t *testing.T) {
	var posts atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { posts.Add(1) }))
	defer srv.Close()
	p := &Poller{cfg: &config.Config{}, alerts: alerts.NewSlack(srv.URL)}
	tooLarge := errors.New("error fetching PR diff: error fetching diff: status 406")

	p.alertReviewFailure("acme", "example", 7, "dev", "c77bfa67a572", "run-1", tooLarge)
	p.alertReviewFailure("acme", "example", 7, "dev", "d88cab00", "run-2", tooLarge)
	p.alertReviewFailure("acme", "example", 8, "dev", "d88cab00", "run-3", tooLarge)

	if got := posts.Load(); got != 2 {
		t.Fatalf("want one alert per PR, got %d", got)
	}
}

func TestAlertReviewFailureWithoutWebhookDoesNothing(t *testing.T) {
	p := &Poller{cfg: &config.Config{}}
	p.alertReviewFailure("acme", "example", 7, "", "abc", "run-1", errors.New("boom"))
}

type webhookRecorder struct {
	mu    sync.Mutex
	texts []string
}

func (w *webhookRecorder) posts() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]string(nil), w.texts...)
}

func recordAlerts(t *testing.T, p *Poller) *webhookRecorder {
	t.Helper()
	rec := &webhookRecorder{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]string
		_ = json.Unmarshal(raw, &body)
		rec.mu.Lock()
		rec.texts = append(rec.texts, body["text"])
		rec.mu.Unlock()
	}))
	t.Cleanup(srv.Close)
	p.alerts = alerts.NewSlack(srv.URL)
	return rec
}

func TestBudgetTimeoutAlertsOnce(t *testing.T) {
	database := NewMockDatabase()
	generator := NewMockReviewGenerator()
	generator.SimulateDelay = 100 * time.Millisecond
	p := newTestPollerFull(NewMockGitHubClient(), database, NewMockReviewStorage(), generator)
	p.reviewPipelineMargin = 20 * time.Millisecond
	rec := recordAlerts(t, p)
	job := reviewJobWithoutAgent(t, "run-29100000000000000000000000000001")
	require.NoError(t, database.UpsertPR(&db.PR{
		RepoOwner: job.PR.Owner, RepoName: job.PR.Repo, PRNumber: job.PR.Number,
		LastCommitSHA: job.PR.CommitSHA, Status: "generating",
	}))

	require.NoError(t, p.ProcessReviewJob(context.Background(), job))
	waitForReviewJob(t, p, job)

	posts := rec.posts()
	require.Len(t, posts, 1)
	assert.Contains(t, posts[0], "the review ran out of time")
}

func TestPublishFailureAlertsOnce(t *testing.T) {
	database := NewMockDatabase()
	storage := NewMockReviewStorage()
	storage.SaveSidecarFunc = func(_ context.Context, _ string, contentType string, _ []byte) error {
		if contentType == "text/html; charset=utf-8" {
			return errors.New("bucket unavailable")
		}
		return nil
	}
	p := newTestPollerFull(NewMockGitHubClient(), database, storage, NewMockReviewGenerator())
	rec := recordAlerts(t, p)
	job := customReviewJob(t, "run-29200000000000000000000000000001")
	require.NoError(t, database.UpsertPR(&db.PR{
		RepoOwner: job.PR.Owner, RepoName: job.PR.Repo, PRNumber: job.PR.Number,
		LastCommitSHA: job.PR.CommitSHA, Status: "generating",
	}))

	require.NoError(t, p.ProcessReviewJob(context.Background(), job))
	waitForReviewJob(t, p, job)

	run, err := database.GetReviewRun(job.RunID)
	require.NoError(t, err)
	require.Equal(t, db.ReviewRunStatusFailed, run.Status)
	posts := rec.posts()
	require.Len(t, posts, 1)
	assert.Contains(t, posts[0], "bucket unavailable")
}

func TestGenerationFailureAlertsOnce(t *testing.T) {
	database := NewMockDatabase()
	generator := NewMockReviewGenerator()
	job := customReviewJob(t, "run-29300000000000000000000000000001")
	generator.Results["acme/widgets/7"] = struct {
		Result *ReviewResult
		Err    error
	}{Err: errors.New("provider unavailable")}
	p := newTestPollerFull(NewMockGitHubClient(), database, NewMockReviewStorage(), generator)
	rec := recordAlerts(t, p)
	require.NoError(t, database.UpsertPR(&db.PR{
		RepoOwner: job.PR.Owner, RepoName: job.PR.Repo, PRNumber: job.PR.Number,
		LastCommitSHA: job.PR.CommitSHA, Status: "generating",
	}))

	require.NoError(t, p.ProcessReviewJob(context.Background(), job))
	waitForReviewJob(t, p, job)

	posts := rec.posts()
	require.Len(t, posts, 1)
	assert.Contains(t, posts[0], "provider unavailable")
}

func TestCancelledReviewDoesNotAlert(t *testing.T) {
	database := NewMockDatabase()
	storage := NewMockReviewStorage()
	saveStarted := make(chan struct{})
	storage.SaveSidecarFunc = func(ctx context.Context, _ string, contentType string, _ []byte) error {
		if contentType == "text/html; charset=utf-8" {
			close(saveStarted)
			<-ctx.Done()
			return ctx.Err()
		}
		return nil
	}
	job := customReviewJob(t, "run-29400000000000000000000000000001")
	p := newTestPollerFull(NewMockGitHubClient(), database, storage, NewMockReviewGenerator())
	rec := recordAlerts(t, p)
	require.NoError(t, database.UpsertPR(&db.PR{
		RepoOwner: job.PR.Owner, RepoName: job.PR.Repo, PRNumber: job.PR.Number,
		LastCommitSHA: job.PR.CommitSHA, Status: "generating",
	}))
	require.NoError(t, p.ProcessReviewJob(context.Background(), job))
	select {
	case <-saveStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("review did not reach artifact save")
	}
	require.NoError(t, database.UpdatePRStatus(job.PR.Owner, job.PR.Repo, job.PR.Number, "pending"))
	require.True(t, p.killReview(job.PR.Owner, job.PR.Repo, job.PR.Number))
	waitForReviewRunStatus(t, database, job.RunID, db.ReviewRunStatusCancelled)
	waitForReviewJob(t, p, job)

	assert.Empty(t, rec.posts())
}

func TestFailureCauseNamesBudgetTimeout(t *testing.T) {
	summary := errReviewRunBudgetExceeded.Error() + ": agent failed after 57 turns: read stdout: file already closed"
	assert.Equal(t, "the review ran out of time", failureCause(errors.New(summary)))
}

func TestRejectedQueuedRunAlertsOnlyWhenFailed(t *testing.T) {
	database := NewMockDatabase()
	p := newTestPoller(NewMockGitHubClient(), database)
	rec := recordAlerts(t, p)

	failed := customReviewJob(t, "run-29500000000000000000000000000001")
	require.True(t, p.rejectQueuedReviewJob(failed, db.ReviewRunStatusFailed, "admission_failed", "dispatch", errors.New("admission check failed")))
	cancelled := customReviewJob(t, "run-29500000000000000000000000000002")
	cancelled.PR.CommitSHA = "89abcdef0123456789abcdef0123456789abcdef"
	require.True(t, p.rejectQueuedReviewJob(cancelled, db.ReviewRunStatusCancelled, "cancelled", "dispatch", context.Canceled))

	posts := rec.posts()
	require.Len(t, posts, 1)
	assert.Contains(t, posts[0], "admission check failed")
}

func TestAbandonedRunAlertsOnce(t *testing.T) {
	database := NewMockDatabase()
	p := newTestPoller(NewMockGitHubClient(), database)
	rec := recordAlerts(t, p)
	job := customReviewJob(t, "run-29600000000000000000000000000001")
	require.NoError(t, database.UpsertPR(&db.PR{
		RepoOwner: job.PR.Owner, RepoName: job.PR.Repo, PRNumber: job.PR.Number,
		LastCommitSHA: job.PR.CommitSHA, Status: "generating",
	}))
	require.NoError(t, p.ensureReviewRun(job))
	require.NoError(t, database.SetPRGeneratingForReviewRun(
		job.PR.Owner, job.PR.Repo, job.PR.Number, job.PR.CommitSHA, job.PR.Title, job.PR.Author, nil, false, job.RunID,
	))
	running := db.ReviewRunStatusRunning
	expired := time.Now().UTC().Add(-time.Minute)
	require.NoError(t, database.PatchReviewRun(job.RunID, db.ReviewRunPatch{Status: &running, LeaseExpiresAt: &expired}))

	abandoned, err := database.AbandonExpiredReviewRuns(time.Now().UTC(), 0, ReviewQueueAbandonAfter)
	require.NoError(t, err)
	require.Equal(t, []string{job.RunID}, abandoned)
	p.alertAbandonedRuns(abandoned)

	posts := rec.posts()
	require.Len(t, posts, 1)
	assert.Contains(t, posts[0], "the review worker crashed or hung")
}

func TestOutdatedPublishFailureDoesNotAlert(t *testing.T) {
	database := NewMockDatabase()
	storage := NewMockReviewStorage()
	job := customReviewJob(t, "run-29700000000000000000000000000001")
	storage.SaveSidecarFunc = func(_ context.Context, _ string, contentType string, _ []byte) error {
		if contentType == "text/html; charset=utf-8" {
			pr, _ := database.GetPR(job.PR.Owner, job.PR.Repo, job.PR.Number)
			pr.LastCommitSHA = "fedcba9876543210fedcba9876543210fedcba98"
			return errors.New("bucket unavailable")
		}
		return nil
	}
	p := newTestPollerFull(NewMockGitHubClient(), database, storage, NewMockReviewGenerator())
	rec := recordAlerts(t, p)
	require.NoError(t, database.UpsertPR(&db.PR{
		RepoOwner: job.PR.Owner, RepoName: job.PR.Repo, PRNumber: job.PR.Number,
		LastCommitSHA: job.PR.CommitSHA, Status: "generating",
	}))

	require.NoError(t, p.ProcessReviewJob(context.Background(), job))
	waitForReviewJob(t, p, job)

	assert.Empty(t, rec.posts())
}

func TestAbandonedRunOnMovedHeadDoesNotAlert(t *testing.T) {
	database := NewMockDatabase()
	p := newTestPoller(NewMockGitHubClient(), database)
	rec := recordAlerts(t, p)
	stale := customReviewJob(t, "run-29800000000000000000000000000001")
	require.NoError(t, database.UpsertPR(&db.PR{
		RepoOwner: stale.PR.Owner, RepoName: stale.PR.Repo, PRNumber: stale.PR.Number,
		LastCommitSHA: stale.PR.CommitSHA, Status: "generating",
	}))
	require.NoError(t, p.ensureReviewRun(stale))
	running := db.ReviewRunStatusRunning
	expired := time.Now().UTC().Add(-time.Minute)
	require.NoError(t, database.SetPRGeneratingForReviewRun(
		stale.PR.Owner, stale.PR.Repo, stale.PR.Number, stale.PR.CommitSHA, stale.PR.Title, stale.PR.Author, nil, false, stale.RunID,
	))
	require.NoError(t, database.PatchReviewRun(stale.RunID, db.ReviewRunPatch{Status: &running, LeaseExpiresAt: &expired}))
	pr, err := database.GetPR(stale.PR.Owner, stale.PR.Repo, stale.PR.Number)
	require.NoError(t, err)
	pr.LastCommitSHA = "fedcba9876543210fedcba9876543210fedcba98"

	abandoned, err := database.AbandonExpiredReviewRuns(time.Now().UTC(), 0, ReviewQueueAbandonAfter)
	require.NoError(t, err)
	require.Equal(t, []string{stale.RunID}, abandoned)
	p.alertAbandonedRuns(abandoned)

	assert.Empty(t, rec.posts())
}

func TestSameFailureOnTwoRunsOfOneHeadAlertsOnce(t *testing.T) {
	p := &Poller{cfg: &config.Config{}}
	rec := recordAlerts(t, p)
	for _, id := range []string{"run-a", "run-b"} {
		p.alertReviewFailure("acme", "example", 7, "", "c77bfa67a572", id, errors.New("save immutable review "+id+": bucket unavailable"))
	}
	assert.Len(t, rec.posts(), 1)
}

func TestProviderInitOutageAlertsOncePerCause(t *testing.T) {
	database := NewMockDatabase()
	p := newTestPoller(NewMockGitHubClient(), database)
	rec := recordAlerts(t, p)
	jobs := []ReviewJob{customReviewJob(t, "run-29900000000000000000000000000001"), customReviewJob(t, "run-29900000000000000000000000000002")}
	for i := range jobs {
		jobs[i].TriggerSource = "poller"
	}

	p.rejectProviderInitJobs(jobs, errors.New("no provider key"))
	p.rejectProviderInitJobs(jobs, errors.New("no provider key"))

	posts := rec.posts()
	require.Len(t, posts, 1)
	assert.Contains(t, posts[0], "cannot start automatic reviews")
}

func TestQueueAbandonedBeforeClaimAlerts(t *testing.T) {
	database := NewMockDatabase()
	p := newTestPoller(NewMockGitHubClient(), database)
	rec := recordAlerts(t, p)
	job := customReviewJob(t, "run-30000000000000000000000000000001")
	require.NoError(t, database.UpsertPR(&db.PR{
		RepoOwner: job.PR.Owner, RepoName: job.PR.Repo, PRNumber: job.PR.Number,
		LastCommitSHA: job.PR.CommitSHA, Status: "pending",
	}))
	require.NoError(t, p.ensureReviewRun(job))

	abandoned, err := database.AbandonExpiredReviewRuns(time.Now().UTC().Add(2*ReviewQueueAbandonAfter), 0, ReviewQueueAbandonAfter)
	require.NoError(t, err)
	require.Equal(t, []string{job.RunID}, abandoned)
	p.alertAbandonedRuns(abandoned)

	posts := rec.posts()
	require.Len(t, posts, 1)
	assert.Contains(t, posts[0], "the review never left the queue")
}

func TestProviderInitOutageWithPersistedRunsAlertsOnce(t *testing.T) {
	database := NewMockDatabase()
	p := newTestPoller(NewMockGitHubClient(), database)
	rec := recordAlerts(t, p)
	job := customReviewJob(t, "run-30100000000000000000000000000001")

	p.rejectProviderInitJobs([]ReviewJob{job}, errors.New("no provider key"))

	posts := rec.posts()
	require.Len(t, posts, 1)
	assert.Contains(t, posts[0], "cannot start automatic reviews")
}

func TestQueueAbandonedWithLiveReplacementDoesNotAlert(t *testing.T) {
	database := NewMockDatabase()
	p := newTestPoller(NewMockGitHubClient(), database)
	rec := recordAlerts(t, p)
	stale := customReviewJob(t, "run-30200000000000000000000000000001")
	require.NoError(t, database.UpsertPR(&db.PR{
		RepoOwner: stale.PR.Owner, RepoName: stale.PR.Repo, PRNumber: stale.PR.Number,
		LastCommitSHA: stale.PR.CommitSHA, Status: "pending",
	}))
	require.NoError(t, p.ensureReviewRun(stale))
	abandoned, err := database.AbandonExpiredReviewRuns(time.Now().UTC().Add(2*ReviewQueueAbandonAfter), 0, ReviewQueueAbandonAfter)
	require.NoError(t, err)
	require.Equal(t, []string{stale.RunID}, abandoned)
	require.NoError(t, p.ensureReviewRun(customReviewJob(t, "run-30200000000000000000000000000002")))

	p.alertAbandonedRuns(abandoned)

	assert.Empty(t, rec.posts())
}

func TestInvalidDeploymentDefaultsAlertOnce(t *testing.T) {
	database := NewMockDatabase()
	p := newTestPollerFull(NewMockGitHubClient(), database, NewMockReviewStorage(), NewMockReviewGenerator())
	rec := recordAlerts(t, p)
	p.cfg.AgenticReviews = true
	p.cfg.AgentBackend = service.AgentBackendOpenRouter
	p.cfg.AgentModel = service.DefaultOpenRouterAgentModel
	p.cfg.AgentEffort = "high"
	p.cfg.AgentWallClockSec = 30
	p.cfg.AgentMaxTurns = 5
	p.cfg.OpenRouterAPIKey = ""
	prs := []github.PullRequest{
		{Owner: "acme", Repo: "widgets", Number: 7, CommitSHA: "0123456789abcdef0123456789abcdef01234567"},
		{Owner: "acme", Repo: "widgets", Number: 8, CommitSHA: "1123456789abcdef0123456789abcdef01234567"},
	}

	require.Error(t, p.generateReviewsBatch(context.Background(), prs, false))

	posts := rec.posts()
	require.Len(t, posts, 1)
	assert.Contains(t, posts[0], "invalid deployment review defaults")
}

func TestLeaseAbandonedWithLiveReplacementDoesNotAlert(t *testing.T) {
	database := NewMockDatabase()
	p := newTestPoller(NewMockGitHubClient(), database)
	rec := recordAlerts(t, p)
	stale := customReviewJob(t, "run-30300000000000000000000000000001")
	require.NoError(t, database.UpsertPR(&db.PR{
		RepoOwner: stale.PR.Owner, RepoName: stale.PR.Repo, PRNumber: stale.PR.Number,
		LastCommitSHA: stale.PR.CommitSHA, Status: "generating",
	}))
	require.NoError(t, p.ensureReviewRun(stale))
	require.NoError(t, database.SetPRGeneratingForReviewRun(
		stale.PR.Owner, stale.PR.Repo, stale.PR.Number, stale.PR.CommitSHA, stale.PR.Title, stale.PR.Author, nil, false, stale.RunID,
	))
	running := db.ReviewRunStatusRunning
	expired := time.Now().UTC().Add(-time.Minute)
	require.NoError(t, database.PatchReviewRun(stale.RunID, db.ReviewRunPatch{Status: &running, LeaseExpiresAt: &expired}))
	abandoned, err := database.AbandonExpiredReviewRuns(time.Now().UTC(), 0, ReviewQueueAbandonAfter)
	require.NoError(t, err)
	require.Equal(t, []string{stale.RunID}, abandoned)
	require.NoError(t, p.ensureReviewRun(customReviewJob(t, "run-30300000000000000000000000000002")))

	p.alertAbandonedRuns(abandoned)

	assert.Empty(t, rec.posts())
}

func TestEnsembleFinderFailureAlertsThroughSlackWithCooldown(t *testing.T) {
	orig := ensembleRelaunchWindow
	ensembleRelaunchWindow = time.Nanosecond
	t.Cleanup(func() { ensembleRelaunchWindow = orig })
	boom := fakeRun{delay: time.Millisecond, err: errors.New("provider rate limited")}
	withFakeRuns(t, map[int]fakeRun{1: boom, 2: boom, 3: boom, 4: boom, 5: boom})
	origFallback := runFallbackAgent
	runFallbackAgent = func(_ context.Context, _ service.AgentConfig, _ service.Spawner, _, _, _ string, _ int, _ string, _ []types.LineComment) (*service.AgentReview, error) {
		return &service.AgentReview{}, nil
	}
	t.Cleanup(func() { runFallbackAgent = origFallback })

	p := testPoller()
	rec := recordAlerts(t, p)

	runOne := func(runID string) {
		execution := &reviewExecution{Job: requestedLiteJob(t, runID, 1, 3)}
		base := p.agentConfigForExecution(execution, "tok")
		_, err := p.runEnsembleStage(context.Background(), execution, base, &service.ReviewResult{})
		require.NoError(t, err)
	}

	runOne("run-52000000000000000000000000000001")
	assert.Empty(t, rec.posts(), "below minimum sample count should not alert")

	runOne("run-52000000000000000000000000000002")
	require.Eventually(t, func() bool { return len(rec.posts()) == 1 }, 2*time.Second, 10*time.Millisecond)
	assert.Contains(t, rec.posts()[0], "finder success rate")

	runOne("run-52000000000000000000000000000003")
	assert.Len(t, rec.posts(), 1, "cooldown should suppress repeated alerts")
}

func TestFinderHealthTrackerWindowFloorCooldownAndCancelled(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	tracker := newFinderHealthTracker(0.5, 4, 30*time.Minute, 20*time.Minute)
	tracker.now = func() time.Time { return now }

	p := &Poller{cfg: &config.Config{}, finderHealth: tracker}
	rec := recordAlerts(t, p)

	p.recordEnsembleFinderOutcomes([]EnsembleRun{
		{Status: "failed"},
		{Status: "cancelled"},
		{Status: "cancelled"},
		{Status: "cancelled"},
		{Status: "cancelled"},
	}, "deepseek/test")
	assert.Empty(t, rec.posts(), "cancelled runs must not count toward minimum samples")

	now = now.Add(31 * time.Minute)
	p.recordEnsembleFinderOutcomes([]EnsembleRun{
		{Status: "failed"},
		{Status: "failed"},
		{Status: "failed"},
	}, "deepseek/test")
	assert.Empty(t, rec.posts(), "expired sample must drop out of the sliding window")

	now = now.Add(time.Minute)
	p.recordEnsembleFinderOutcomes([]EnsembleRun{
		{Status: "valid"},
		{Status: "valid_unmerged"},
		{Status: "valid"},
	}, "deepseek/test")
	assert.Empty(t, rec.posts(), "50%% rate equals floor and should not alert")

	now = now.Add(time.Minute)
	p.recordEnsembleFinderOutcomes([]EnsembleRun{
		{Status: "parse_fallback"},
	}, "deepseek/test")
	require.Eventually(t, func() bool { return len(rec.posts()) == 1 }, 2*time.Second, 10*time.Millisecond)
	posts := rec.posts()
	assert.Contains(t, posts[0], "43%: 3 of 7")
	assert.Contains(t, posts[0], "deepseek/test")

	now = now.Add(10 * time.Minute)
	p.recordEnsembleFinderOutcomes([]EnsembleRun{{Status: "failed"}}, "deepseek/test")
	assert.Len(t, rec.posts(), 1, "within cooldown")

	now = now.Add(15 * time.Minute)
	p.recordEnsembleFinderOutcomes([]EnsembleRun{{Status: "failed"}}, "deepseek/test")
	require.Eventually(t, func() bool { return len(rec.posts()) == 2 }, 2*time.Second, 10*time.Millisecond, "after cooldown elapses, alert should fire again")
}

func TestFinderHealthTrackerIgnoresCheckoutFailures(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	tracker := newFinderHealthTracker(0.5, 2, time.Hour, time.Hour)
	tracker.now = func() time.Time { return now }
	p := &Poller{cfg: &config.Config{}, finderHealth: tracker}
	rec := recordAlerts(t, p)

	cloneFailed := EnsembleRun{Status: "failed", ErrorClass: ensembleErrorClassCheckout}
	for i := 0; i < 2; i++ {
		p.recordEnsembleFinderOutcomes([]EnsembleRun{cloneFailed, cloneFailed, cloneFailed, cloneFailed, cloneFailed}, "deepseek/test")
	}
	fire, okCount, total, _, _ := tracker.record([]EnsembleRun{cloneFailed})
	assert.False(t, fire)
	assert.Zero(t, okCount)
	assert.Zero(t, total, "checkout failures must stay out of the success-rate window")
	assert.Never(t, func() bool { return len(rec.posts()) > 0 }, 50*time.Millisecond, 5*time.Millisecond)

	p.recordEnsembleFinderOutcomes([]EnsembleRun{cloneFailed, {Status: "failed"}, {Status: "valid"}, {Status: "failed"}}, "deepseek/test")
	require.Eventually(t, func() bool { return len(rec.posts()) == 1 }, 2*time.Second, 10*time.Millisecond)
	assert.Contains(t, rec.posts()[0], "33%: 1 of 3")
}

func TestRunEnsembleStageCheckoutFailureIsNotAFinderFailure(t *testing.T) {
	cloneErr := fmt.Errorf("agent: %w: git clone (cache init) after 1s: exit status 128 (fatal: Remote branch gone not found in upstream origin)", service.ErrCloneFailed)
	origAgent := runEnsembleAgent
	origFallback := runFallbackAgent
	origCheckout := prepareEnsembleCheckout
	failClone := func(_ context.Context, _ service.AgentConfig, _ service.Spawner, _, _, _ string, _ int, _ string, _ []types.LineComment) (*service.AgentReview, error) {
		return nil, cloneErr
	}
	runEnsembleAgent = failClone
	runFallbackAgent = failClone
	prepareEnsembleCheckout = func(_ context.Context, _ service.AgentConfig, _, _, _ string, _ int, _ string) (string, func() error, error) {
		return "", nil, fmt.Errorf("agent: shared checkout: %w", cloneErr)
	}
	t.Cleanup(func() {
		runEnsembleAgent = origAgent
		runFallbackAgent = origFallback
		prepareEnsembleCheckout = origCheckout
	})

	p := newTestPoller(NewMockGitHubClient(), NewMockDatabase())
	p.finderHealth = newFinderHealthTracker(0.5, 2, time.Hour, time.Hour)
	rec := recordAlerts(t, p)
	for _, runID := range []string{"run-51000000000000000000000000000021", "run-51000000000000000000000000000022"} {
		execution := &reviewExecution{Job: liteReviewJob(t, runID, runconfig.ProfileLite)}
		base := p.agentConfigForExecution(execution, "tok")
		_, err := p.runEnsembleStage(context.Background(), execution, base, &service.ReviewResult{})
		require.ErrorIs(t, err, errEnsembleTooFewValid)
		code, stage := classifyReviewFailure(fmt.Errorf("agent review: %w", err), "agent")
		assert.Equal(t, "checkout_failed", code)
		assert.Equal(t, "checkout", stage)
		require.NotNil(t, execution.Ensemble)
		require.NotEmpty(t, execution.Ensemble.Runs)
		for _, r := range execution.Ensemble.Runs {
			assert.Equal(t, "failed", r.Status)
			assert.Equal(t, ensembleErrorClassCheckout, r.ErrorClass)
		}
	}
	assert.Empty(t, p.finderHealth.samples)
	assert.Never(t, func() bool { return len(rec.posts()) > 0 }, 50*time.Millisecond, 5*time.Millisecond)
}

func TestFinderHealthAlertRetriesAfterWebhookFailure(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if calls.Add(1) == 1 {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	tracker := newFinderHealthTracker(0.5, 2, time.Hour, time.Hour)
	tracker.now = func() time.Time { return now }
	slack := alerts.NewSlack(srv.URL)
	slack.Backoff = time.Millisecond
	p := &Poller{cfg: &config.Config{}, alerts: slack, finderHealth: tracker}

	p.recordEnsembleFinderOutcomes([]EnsembleRun{{Status: "failed"}, {Status: "failed"}}, "")
	require.Eventually(t, func() bool {
		tracker.mu.Lock()
		defer tracker.mu.Unlock()
		return calls.Load() == 1 && tracker.lastAlert.Equal(now.Add(finderAlertRetryAfter-time.Hour))
	}, 2*time.Second, 10*time.Millisecond)

	now = now.Add(30 * time.Second)
	p.recordEnsembleFinderOutcomes([]EnsembleRun{{Status: "failed"}}, "")
	time.Sleep(50 * time.Millisecond)
	require.EqualValues(t, 1, calls.Load(), "a failed post must not be retried on every review")

	now = now.Add(31 * time.Second)
	p.recordEnsembleFinderOutcomes([]EnsembleRun{{Status: "failed"}}, "")
	require.Eventually(t, func() bool { return calls.Load() == 2 }, 2*time.Second, 10*time.Millisecond, "a failed post is retried after one minute, not the full cooldown")
}

func TestEnsembleFinderBudgetTimeoutCountsAsFailureAndAlerts(t *testing.T) {
	hang := fakeRun{delay: time.Hour}
	withFakeRuns(t, map[int]fakeRun{1: hang, 2: hang, 3: hang, 4: hang, 5: hang})

	p := testPoller()
	p.finderHealth = newFinderHealthTracker(0.5, 5, time.Hour, time.Hour)
	rec := recordAlerts(t, p)

	cancelCtx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(15*time.Millisecond, cancel)
	supersededExec := &reviewExecution{Job: requestedLiteJob(t, "run-52000000000000000000000000000011", 1, 3)}
	_, err := p.runEnsembleStage(cancelCtx, supersededExec, p.agentConfigForExecution(supersededExec, "tok"), &service.ReviewResult{})
	require.ErrorIs(t, err, context.Canceled)
	for _, r := range supersededExec.Ensemble.Runs {
		assert.Equal(t, "cancelled", r.Status)
	}
	assert.Empty(t, rec.posts(), "superseded review must not alert")

	budgetCtx, budgetCancel := context.WithTimeoutCause(context.Background(), 15*time.Millisecond, errReviewRunBudgetExceeded)
	defer budgetCancel()
	budgetExec := &reviewExecution{Job: requestedLiteJob(t, "run-52000000000000000000000000000012", 1, 3)}
	_, err = p.runEnsembleStage(budgetCtx, budgetExec, p.agentConfigForExecution(budgetExec, "tok"), &service.ReviewResult{})
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Len(t, budgetExec.Ensemble.Runs, 5)
	for _, r := range budgetExec.Ensemble.Runs {
		assert.Equal(t, "failed", r.Status)
	}
	require.Eventually(t, func() bool { return len(rec.posts()) == 1 }, 2*time.Second, 10*time.Millisecond)
	assert.Contains(t, rec.posts()[0], "0%: 0 of 5")
}

func TestEnsembleFinderAlertDoesNotBlockReviewFallback(t *testing.T) {
	orig := ensembleRelaunchWindow
	ensembleRelaunchWindow = time.Nanosecond
	t.Cleanup(func() { ensembleRelaunchWindow = orig })
	boom := fakeRun{delay: time.Millisecond, err: errors.New("provider rate limited")}
	withFakeRuns(t, map[int]fakeRun{1: boom, 2: boom, 3: boom, 4: boom, 5: boom})
	origFallback := runFallbackAgent
	runFallbackAgent = func(_ context.Context, _ service.AgentConfig, _ service.Spawner, _, _, _ string, _ int, _ string, _ []types.LineComment) (*service.AgentReview, error) {
		return &service.AgentReview{}, nil
	}
	t.Cleanup(func() { runFallbackAgent = origFallback })

	started := make(chan struct{}, 1)
	release := make(chan struct{})
	var closeRelease sync.Once
	unlock := func() { closeRelease.Do(func() { close(release) }) }
	var delivered atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		select {
		case started <- struct{}{}:
		default:
		}
		<-release
		delivered.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(func() {
		unlock()
		srv.Close()
	})

	p := testPoller()
	p.finderHealth = newFinderHealthTracker(0.5, 5, time.Hour, time.Hour)
	p.alerts = alerts.NewSlack(srv.URL)

	execution := &reviewExecution{Job: requestedLiteJob(t, "run-52000000000000000000000000000021", 1, 3)}
	base := p.agentConfigForExecution(execution, "tok")
	done := make(chan error, 1)
	go func() {
		_, err := p.runEnsembleStage(context.Background(), execution, base, &service.ReviewResult{})
		done <- err
	}()

	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(500 * time.Millisecond):
		t.Fatal("runEnsembleStage blocked waiting on slow Slack webhook")
	}

	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("alert webhook was never called")
	}
	unlock()
	require.Eventually(t, func() bool { return delivered.Load() == 1 }, 2*time.Second, 10*time.Millisecond)
}

func TestEnsembleFinderSlotWaitersOnBudgetTimeoutStayCancelled(t *testing.T) {
	hang := fakeRun{delay: time.Hour}
	withFakeRuns(t, map[int]fakeRun{1: hang, 2: hang, 3: hang, 4: hang, 5: hang})

	p := testPoller()
	p.ensembleSlots = make(chan struct{}, 2)
	p.finderHealth = newFinderHealthTracker(0.5, 5, time.Hour, time.Hour)
	rec := recordAlerts(t, p)

	budgetCtx, budgetCancel := context.WithTimeoutCause(context.Background(), 20*time.Millisecond, errReviewRunBudgetExceeded)
	defer budgetCancel()
	exec := &reviewExecution{Job: requestedLiteJob(t, "run-52000000000000000000000000000031", 1, 3)}
	_, err := p.runEnsembleStage(budgetCtx, exec, p.agentConfigForExecution(exec, "tok"), &service.ReviewResult{})
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Len(t, exec.Ensemble.Runs, 5)

	counts := map[string]int{}
	for _, r := range exec.Ensemble.Runs {
		counts[r.Status]++
	}
	assert.Equal(t, 2, counts["failed"], "only runs that invoked the finder should count as failed")
	assert.Equal(t, 3, counts["cancelled"], "slot waiters that never started should stay cancelled")
	assert.Empty(t, rec.posts(), "never-started slot waiters must not push failures over minSamples")
}

func TestEnsembleQuorumStragglersStayCancelledOnBudgetRace(t *testing.T) {
	origCheckout := prepareEnsembleCheckout
	prepareEnsembleCheckout = func(context.Context, service.AgentConfig, string, string, string, int, string) (string, func() error, error) {
		return "/tmp/fake-shared", func() error { return nil }, nil
	}
	t.Cleanup(func() { prepareEnsembleCheckout = origCheckout })

	origAgent := runEnsembleAgent
	t.Cleanup(func() { runEnsembleAgent = origAgent })

	ens := ensembleCfg()
	ens.Quorum = 1
	ens.MinValid = 1

	hitQuorum := false
	for i := 0; i < 500 && !hitQuorum; i++ {
		ctx, cancel := context.WithCancelCause(context.Background())
		cancel(errReviewRunBudgetExceeded)
		runEnsembleAgent = func(runCtx context.Context, cfg service.AgentConfig, _ service.Spawner, _, _, _ string, _ int, _ string, _ []types.LineComment) (*service.AgentReview, error) {
			if cfg.Invocation == 1 {
				return &service.AgentReview{Comments: finding("a.go", 10), RequestedModel: cfg.Model}, nil
			}
			time.Sleep(time.Millisecond)
			return nil, runCtx.Err()
		}
		p := &Poller{cfg: testConfig()}
		_, report, err := p.runEnsembleAgents(ctx, ens, service.AgentConfig{}, "acme", "example", "main", 1, "sha")
		if report.StopReason != "quorum" {
			continue
		}
		hitQuorum = true
		require.NoError(t, err)
		require.Len(t, report.Runs, 5)
		for _, r := range report.Runs {
			if r.Invocation == 1 {
				assert.Equal(t, "valid", r.Status)
			} else {
				assert.Equal(t, "cancelled", r.Status, "straggler cancelled by quorum must not be labeled failed")
			}
		}
	}
	require.True(t, hitQuorum, "expected at least one quorum stop during budget race")
}

func TestEnsembleSlotWonAfterBudgetExpiryNeverInvokesFinder(t *testing.T) {
	origCheckout := prepareEnsembleCheckout
	prepareEnsembleCheckout = func(context.Context, service.AgentConfig, string, string, string, int, string) (string, func() error, error) {
		return "/tmp/fake-shared", func() error { return nil }, nil
	}
	t.Cleanup(func() { prepareEnsembleCheckout = origCheckout })

	var invoked atomic.Int32
	origAgent := runEnsembleAgent
	runEnsembleAgent = func(runCtx context.Context, _ service.AgentConfig, _ service.Spawner, _, _, _ string, _ int, _ string, _ []types.LineComment) (*service.AgentReview, error) {
		invoked.Add(1)
		return nil, runCtx.Err()
	}
	t.Cleanup(func() { runEnsembleAgent = origAgent })

	for i := 0; i < 50; i++ {
		ctx, cancel := context.WithCancelCause(context.Background())
		cancel(errReviewRunBudgetExceeded)
		p := &Poller{cfg: testConfig(), ensembleSlots: make(chan struct{}, 5)}
		_, report, err := p.runEnsembleAgents(ctx, ensembleCfg(), service.AgentConfig{}, "acme", "example", "main", 1, "sha")
		require.ErrorIs(t, err, context.Canceled)
		require.Len(t, report.Runs, 5)
		for _, r := range report.Runs {
			require.Equal(t, "cancelled", r.Status, "a run that never reached the finder must not be a failure sample")
		}
	}
	assert.Zero(t, invoked.Load())
}

func TestFinderTrackerZeroFloorDisablesAlerts(t *testing.T) {
	p := &Poller{cfg: &config.Config{EnsembleFinderAlertFloor: 0}}
	rec := recordAlerts(t, p)

	runs := make([]EnsembleRun, 10)
	for i := range runs {
		runs[i] = EnsembleRun{Status: "failed"}
	}
	p.recordEnsembleFinderOutcomes(runs, "deepseek/test")

	assert.Equal(t, float64(0), p.finderTracker().floor)
	assert.Never(t, func() bool { return len(rec.posts()) > 0 }, 50*time.Millisecond, 5*time.Millisecond)
}
