package poller

import (
	"context"
	"encoding/json"
	"errors"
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
	"pr-review-server/pkg/reviewer/service"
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
