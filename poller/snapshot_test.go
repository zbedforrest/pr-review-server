package poller

import (
	"context"
	"strings"
	"testing"

	"pr-review-server/db"
	"pr-review-server/github"
	"pr-review-server/pkg/reviewer/service"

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
