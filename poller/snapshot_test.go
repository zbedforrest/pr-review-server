package poller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"pr-review-server/config"
	"pr-review-server/db"
	"pr-review-server/github"
	"pr-review-server/pkg/publisher"
	"pr-review-server/pkg/reviewer/payload"
	"pr-review-server/pkg/reviewer/service"
	"pr-review-server/pkg/reviewer/types"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func snapshotReviewJob(t *testing.T, runID string) ReviewJob {
	t.Helper()
	job := customReviewJob(t, runID)
	job.SkipPublish = true
	job.Snapshot = &service.Snapshot{
		HeadSHA: job.PR.CommitSHA, BaseSHA: strings.Repeat("b", 40), BaseRef: "main", Title: "then", Body: "body then",
	}
	return job
}

func TestReviewJobValidate_SnapshotNeedsItsHeadABaseAndNoPublishing(t *testing.T) {
	job := snapshotReviewJob(t, "run-26000000000000000000000000000101")
	require.NoError(t, job.Validate())

	publishing := job
	publishing.SkipPublish = false
	assert.Error(t, publishing.Validate())

	otherHead := job
	otherHead.PR.CommitSHA = strings.Repeat("c", 40)
	assert.Error(t, otherHead.Validate())

	noBase := job
	noBase.Snapshot = &service.Snapshot{HeadSHA: job.PR.CommitSHA, BaseSHA: "main"}
	assert.Error(t, noBase.Validate())
}

func TestBasePinFor_SnapshotPinsItsBaseWithoutAskingGitHub(t *testing.T) {
	p := newTestPoller(NewMockGitHubClient(), NewMockDatabase())
	job := snapshotReviewJob(t, "run-26000000000000000000000000000102")

	pin, err := p.basePinFor(context.Background(), job, true)
	require.NoError(t, err)
	require.NotNil(t, pin)
	assert.Equal(t, job.Snapshot.BaseSHA, pin.BaseSHA)
	assert.Empty(t, pin.MergeCommitSHA, "the live merge state must not move the snapshot's base")
	assert.NotEmpty(t, pin.CacheTag)
}

func TestSnapshotInputs_LiveJobReadsFromGitHub(t *testing.T) {
	p := newTestPoller(NewMockGitHubClient(), NewMockDatabase())
	inputs, err := p.snapshotInputs(context.Background(), customReviewJob(t, "run-26000000000000000000000000000103"))
	require.NoError(t, err)
	assert.Nil(t, inputs)
}

func TestAgentConfigForExecution_SnapshotGetsNoPriorFindings(t *testing.T) {
	mockDB := NewMockDatabase()
	p := newTestPoller(NewMockGitHubClient(), mockDB)
	p.cfg.AgentPriorFindings = true
	job := snapshotReviewJob(t, "run-26000000000000000000000000000104")

	cfg := p.agentConfigForExecution(&reviewExecution{Job: job}, "")
	assert.Empty(t, cfg.PriorFindings)
}

func TestEnsureReviewRun_PersistsTheSnapshotBase(t *testing.T) {
	mockDB := NewMockDatabase()
	p := newTestPoller(NewMockGitHubClient(), mockDB)
	job := snapshotReviewJob(t, "run-26000000000000000000000000000105")

	require.NoError(t, p.ensureReviewRun(job))
	run, err := mockDB.GetReviewRun(job.RunID)
	require.NoError(t, err)
	require.NotNil(t, run)
	assert.Equal(t, job.Snapshot.BaseSHA, run.SnapshotBaseSHA)
	assert.Equal(t, job.Snapshot.HeadSHA, run.CommitSHA)

	info := p.reviewRunArtifactInfo(&reviewExecution{Job: job})
	assert.Equal(t, job.Snapshot.BaseSHA, info.SnapshotBaseSHA)
}

func TestCleanupAndDetectOutdated_LeavesARunningSnapshotReviewAlone(t *testing.T) {
	mockGH := NewMockGitHubClient()
	mockDB := NewMockDatabase()
	job := snapshotReviewJob(t, "run-26000000000000000000000000000106")
	job.PR = github.PullRequest{Owner: "acme", Repo: "example", Number: 1, CommitSHA: job.PR.CommitSHA, Author: "alice"}
	mockDB.PRs["acme/example/1"] = &db.PR{
		ID: 13, RepoOwner: "acme", RepoName: "example", PRNumber: 1,
		Status: "generating", LastCommitSHA: job.PR.CommitSHA, PRState: "open",
	}
	mockGH.BatchGetPRStateResults = map[string]*github.PRState{
		"acme/example/1": {Owner: "acme", Repo: "example", Number: 1, State: "OPEN", HeadRefOid: strings.Repeat("d", 40)},
	}
	p := newTestPoller(mockGH, mockDB)
	ctx, tracked := p.tryTrackReviewJob(context.Background(), job)
	require.True(t, tracked)

	_, outdated, err := p.cleanupAndDetectOutdated(context.Background())
	require.NoError(t, err)
	assert.Zero(t, outdated)
	assert.NoError(t, ctx.Err(), "the snapshot review must keep running")
	assert.Equal(t, job.PR.CommitSHA, mockDB.PRs["acme/example/1"].LastCommitSHA)

	p.untrackReviewRun("acme", "example", 1, job.RunID)
	_, outdated, err = p.cleanupAndDetectOutdated(context.Background())
	require.NoError(t, err)
	assert.Equal(t, 1, outdated, "once the snapshot run ends the row follows the live head again")
}

func TestRunReviewJob_DropsTheSnapshotCloneWhenTheRunFailsBeforeTheAgentStage(t *testing.T) {
	database := NewMockDatabase()
	generator := NewMockReviewGenerator()
	p := newTestPollerFull(NewMockGitHubClient(), database, NewMockReviewStorage(), generator)
	p.cfg.AgentCloneRootDir = t.TempDir()
	job := snapshotReviewJob(t, "run-26000000000000000000000000000107")
	generator.Results[fmt.Sprintf("%s/%s/%d", job.PR.Owner, job.PR.Repo, job.PR.Number)] = struct {
		Result *ReviewResult
		Err    error
	}{Err: errors.New("first pass failed")}
	clone := filepath.Join(p.cfg.AgentCloneRootDir, ".cache",
		fmt.Sprintf("%s__%s__pr%d__pinned__%s", job.PR.Owner, job.PR.Repo, job.PR.Number, job.Snapshot.Pin().CacheTag))
	require.NoError(t, os.MkdirAll(filepath.Join(clone, ".git"), 0o755))

	require.NoError(t, p.generateReviewJobs(context.Background(), []ReviewJob{job}))

	run, err := database.GetReviewRun(job.RunID)
	require.NoError(t, err)
	require.NotNil(t, run)
	assert.Equal(t, db.ReviewRunStatusFailed, run.Status)
	assert.NoDirExists(t, clone)
}

func TestBuildReviewSidecar_StampsWouldPostOnlyWithAPreviewPolicy(t *testing.T) {
	comments := []types.LineComment{{FilePath: "api/handler.go", LineNumber: 11, CommentBody: "The cache map is never bounded.", Importance: "LOW"}}
	diff := "diff --git a/api/handler.go b/api/handler.go\n--- a/api/handler.go\n+++ b/api/handler.go\n@@ -10,2 +10,3 @@\n a\n+b\n c\n"

	plain, err := buildReviewSidecar("acme", "example", 1, strings.Repeat("a", 40), &ReviewResult{Comments: comments, Diff: diff})
	require.NoError(t, err)
	assert.NotContains(t, string(plain), "would_post")

	policy := publisher.DefaultPolicy()
	body, err := buildReviewSidecar("acme", "example", 1, strings.Repeat("a", 40), &ReviewResult{Comments: comments, Diff: diff, InlinePreviewPolicy: &policy})
	require.NoError(t, err)
	var got payload.Payload
	require.NoError(t, json.Unmarshal(body, &got))
	require.Len(t, got.Findings, 1)
	require.NotNil(t, got.Findings[0].WouldPost)
	want := publisher.PreviewInline(got.Findings, diff, policy)[got.Findings[0].ID]
	assert.Equal(t, want.WouldPost, *got.Findings[0].WouldPost)
	assert.False(t, *got.Findings[0].WouldPost)
	assert.Equal(t, want.Reason, got.Findings[0].WouldPostReason)
	assert.NotEmpty(t, got.Findings[0].WouldPostReason)
	assert.Equal(t, publisher.SuggestionNone, got.Findings[0].SuggestionPost)
	require.NotNil(t, got.InlinePreview)
	assert.Equal(t, publisher.PreviewSettingsOf(policy), *got.InlinePreview)
}

func TestSnapshotConfidence_IgnoresTheLiveLedger(t *testing.T) {
	database, err := db.NewGormSQLite(":memory:")
	require.NoError(t, err)
	defer database.Close()
	require.NoError(t, database.UpsertPublishedFinding(dismissedRow("acme", "example", 1, "f.go:0:abc123def456")))
	p := &Poller{cfg: &config.Config{}, db: database}
	pr := github.PullRequest{Owner: "acme", Repo: "example", Number: 1, CommitSHA: "abc", Author: "alice"}

	live, err := p.mergeConfidence(pr, nil, []byte(scoredSidecar))
	require.NoError(t, err)
	require.Equal(t, 4, live)

	frozen, err := p.snapshotConfidence([]byte(scoredSidecar))
	require.NoError(t, err)
	assert.Equal(t, 2, frozen)

	_, err = p.snapshotConfidence([]byte("not json"))
	assert.Error(t, err)
}
