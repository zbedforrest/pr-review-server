package poller

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"pr-review-server/github"
	"pr-review-server/pkg/reviewer/service"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBasePinFor_MergedPRIsPinnedAtItsMergeCommit(t *testing.T) {
	var lookups atomic.Int32
	gh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lookups.Add(1)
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

	open, err := p.basePinFor(context.Background(), job, false)
	require.NoError(t, err)
	assert.Nil(t, open, "an open PR still diffs against the live base")
	assert.EqualValues(t, 1, lookups.Load(), "an open PR costs no extra GitHub call")
}

func TestBasePinFor_MergedPRWithoutAMergeCommitFailsTheRun(t *testing.T) {
	gh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"number":7,"state":"closed","merged":true,"base":{"ref":"main"}}`)
	}))
	defer gh.Close()
	p := newTestPoller(NewMockGitHubClient(), NewMockDatabase())
	p.ghClientConcrete = github.NewTestClient(gh.URL, "bot")

	pin, err := p.basePinFor(context.Background(), customReviewJob(t, "run-26000000000000000000000000000002"), true)
	require.ErrorContains(t, err, "merged but the API reports no merge commit")
	assert.Nil(t, pin)
}
