package poller

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"pr-review-server/github"
	"pr-review-server/pkg/reviewer/service"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBasePinFor_MergedPRIsPinnedAtItsMergeCommit(t *testing.T) {
	gh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"number":7,"state":"closed","merged":true,"merge_commit_sha":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","commits":2,"base":{"ref":"main","sha":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"}}`)
	}))
	defer gh.Close()
	p := newTestPoller(NewMockGitHubClient(), NewMockDatabase())
	p.ghClientConcrete = github.NewTestClient(gh.URL, "bot")
	job := customReviewJob(t, "run-26000000000000000000000000000001")
	require.False(t, job.Config.Effective.Agent.PinBase)

	pin, err := p.basePinFor(context.Background(), job, true)
	require.NoError(t, err)
	assert.Equal(t, &service.BasePin{
		MergeCommitSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		BaseSHA:        "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
		Commits:        2,
	}, pin)

	late, err := p.basePinFor(context.Background(), job, false)
	require.NoError(t, err)
	assert.Equal(t, pin, late, "a PR that merged after its inputs were fetched is pinned too")
}

func TestBasePinFor_OpenPRDiffsAgainstTheLiveBase(t *testing.T) {
	status := http.StatusOK
	gh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		fmt.Fprint(w, `{"number":7,"state":"open","merged":false,"merge_commit_sha":"cccccccccccccccccccccccccccccccccccccccc","base":{"ref":"main","sha":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"}}`)
	}))
	defer gh.Close()
	p := newTestPoller(NewMockGitHubClient(), NewMockDatabase())
	p.ghClientConcrete = github.NewTestClient(gh.URL, "bot")
	job := customReviewJob(t, "run-26000000000000000000000000000003")

	pin, err := p.basePinFor(context.Background(), job, false)
	require.NoError(t, err)
	assert.Nil(t, pin, "an open PR's merge_commit_sha is a test merge, not a pin")

	status = http.StatusBadGateway
	pin, err = p.basePinFor(context.Background(), job, false)
	require.NoError(t, err, "a failed state lookup must not fail an open PR's review")
	assert.Nil(t, pin)
}

func TestBasePinFor_RetriesAFailedLookupSoALateMergeIsStillPinned(t *testing.T) {
	calls := 0
	gh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		calls++
		if calls == 1 {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		fmt.Fprint(w, `{"number":7,"state":"closed","merged":true,"merge_commit_sha":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","commits":1,"base":{"ref":"main","sha":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"}}`)
	}))
	defer gh.Close()
	p := newTestPoller(NewMockGitHubClient(), NewMockDatabase())
	p.ghClientConcrete = github.NewTestClient(gh.URL, "bot")

	pin, err := p.basePinFor(context.Background(), customReviewJob(t, "run-26000000000000000000000000000004"), false)
	require.NoError(t, err)
	require.NotNil(t, pin, "one failed lookup must not send a merged PR to the live base")
	assert.Equal(t, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", pin.MergeCommitSHA)
}

func TestBasePinFor_MergedPRWithoutAMergeCommitFailsTheRun(t *testing.T) {
	gh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"number":7,"state":"closed","merged":true,"base":{"ref":"main"}}`)
	}))
	defer gh.Close()
	p := newTestPoller(NewMockGitHubClient(), NewMockDatabase())
	p.ghClientConcrete = github.NewTestClient(gh.URL, "bot")

	for _, mergedAtFetch := range []bool{true, false} {
		pin, err := p.basePinFor(context.Background(), customReviewJob(t, "run-26000000000000000000000000000002"), mergedAtFetch)
		require.ErrorIs(t, err, github.ErrMergedWithoutMergeCommit)
		assert.Nil(t, pin)
	}
}

func TestBasePinFor_MergedPRWithNoCommitsOfItsOwnIsNotPinned(t *testing.T) {
	job := customReviewJob(t, "run-26000000000000000000000000000005")
	gh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"number":7,"state":"closed","merged":true,"merge_commit_sha":%q,"commits":0,"base":{"ref":"main","sha":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"}}`, job.PR.CommitSHA)
	}))
	defer gh.Close()
	p := newTestPoller(NewMockGitHubClient(), NewMockDatabase())
	p.ghClientConcrete = github.NewTestClient(gh.URL, "bot")

	pin, err := p.basePinFor(context.Background(), job, true)
	require.NoError(t, err)
	assert.Nil(t, pin)

	job.Config.Effective.Agent.PinBase = true
	pin, err = p.basePinFor(context.Background(), job, true)
	require.NoError(t, err)
	assert.NotNil(t, pin, "a requested pin is still attempted")
}
