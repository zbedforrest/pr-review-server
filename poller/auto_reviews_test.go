package poller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"pr-review-server/config"
	"pr-review-server/db"
	"pr-review-server/gcs"
	"pr-review-server/github"
	"pr-review-server/pkg/reviewer/service"
)

const (
	autoReviewOldHead = "1111111111111111111111111111111111111111"
	autoReviewNewHead = "2222222222222222222222222222222222222222"
)

type autoReviewFixture struct {
	p         *Poller
	db        *MockDatabase
	gh        *MockGitHubClient
	storage   *MockReviewStorage
	generator *MockReviewGenerator
}

func newAutoReviewFixture(t *testing.T, switchOn bool, authors string) autoReviewFixture {
	t.Helper()
	mockDB := NewMockDatabase()
	mockDB.AutoReviewEnabled = false
	require.NoError(t, mockDB.SetSetting(SettingPublishEnabledAuthors, authors))
	if switchOn {
		require.NoError(t, mockDB.SetSetting(settingAutoReviewReadyPRs, "true"))
	}
	mockGH := NewMockGitHubClient()
	mockGH.PRsRequestingReview = []github.PullRequest{}
	mockGH.MyOpenPRs = []github.PullRequest{}
	storage := NewMockReviewStorage()
	generator := NewMockReviewGenerator()
	p := newTestPollerFull(mockGH, mockDB, storage, generator)
	return autoReviewFixture{p: p, db: mockDB, gh: mockGH, storage: storage, generator: generator}
}

func readyDelivery(action, head string, draft bool) db.WebhookDelivery {
	return db.WebhookDelivery{
		DeliveryID: "delivery-" + action + "-" + head[:4], Event: "pull_request", Action: action,
		RepoOwner: "acme", RepoName: "example", PRNumber: 7, HeadSHA: head, Author: "Alice",
		Title: "Ready PR", Draft: draft, State: "open",
	}
}

func (f autoReviewFixture) intents(t *testing.T) []db.AutoReviewIntent {
	t.Helper()
	intents, err := f.db.ListAutoReviewIntents(db.AutoReviewIntentFilter{})
	require.NoError(t, err)
	return intents
}

func (f autoReviewFixture) runs() []*db.ReviewRun {
	f.db.mu.RLock()
	defer f.db.mu.RUnlock()
	runs := make([]*db.ReviewRun, 0, len(f.db.ReviewRuns))
	for _, run := range f.db.ReviewRuns {
		runs = append(runs, run)
	}
	return runs
}

func TestWebhookReadyForReviewQueuesOneForcedPublishedReview(t *testing.T) {
	f := newAutoReviewFixture(t, true, "alice,bob")
	require.NoError(t, f.p.HandleWebhookDelivery(context.Background(), readyDelivery("ready_for_review", autoReviewOldHead, false)))
	waitForDetachedReviews(t, f.p)

	intents := f.intents(t)
	require.Len(t, intents, 1)
	assert.Equal(t, "ready_for_review", intents[0].Trigger)
	assert.Equal(t, "delivery-ready_for_review-1111", intents[0].DeliveryID)
	runs := f.runs()
	require.Len(t, runs, 1)
	assert.Equal(t, intents[0].RunID, runs[0].RunID)
	assert.Equal(t, autoReviewTriggerSource, runs[0].TriggerSource)
	assert.Equal(t, autoReviewOldHead, runs[0].CommitSHA)
	waitForReviewRunStatus(t, f.db, runs[0].RunID, db.ReviewRunStatusCompleted)
	require.Len(t, f.generator.GenerateReviewCalls, 1)
	assert.Equal(t, publicationUnavailable, f.intents(t)[0].Publication, "the worker records how publication ended on the intent")

	require.NoError(t, f.db.SetAutoReviewIntentPublicationByRun(runs[0].RunID, publicationPosted))
	f.p.settleAutoReviewIntents()
	assert.Equal(t, db.AutoReviewIntentDone, f.intents(t)[0].Status)

	require.NoError(t, f.p.HandleWebhookDelivery(context.Background(), readyDelivery("ready_for_review", autoReviewOldHead, false)))
	assert.Len(t, f.intents(t), 1, "the same head is not reviewed twice")
	assert.Len(t, f.runs(), 1)
}

func TestSettlementFollowsThePublicationOutcome(t *testing.T) {
	cases := []struct {
		publication string
		want        string
	}{
		{publicationPosted, db.AutoReviewIntentDone},
		{publicationNotAllowed, db.AutoReviewIntentDone},
		{publicationSkippedPrefix + "pull request is a draft", db.AutoReviewIntentSuperseded},
		{publicationSkippedPrefix + "pull request head moved past the reviewed commit", db.AutoReviewIntentSuperseded},
		{publicationFailedPrefix + "publish", db.AutoReviewIntentFailed},
		{publicationUnavailable, db.AutoReviewIntentFailed},
	}
	for _, tc := range cases {
		t.Run(tc.publication, func(t *testing.T) {
			f := newAutoReviewFixture(t, true, "*")
			require.NoError(t, f.p.HandleWebhookDelivery(context.Background(), readyDelivery("ready_for_review", autoReviewOldHead, false)))
			waitForDetachedReviews(t, f.p)
			intent := f.intents(t)[0]
			waitForReviewRunStatus(t, f.db, intent.RunID, db.ReviewRunStatusCompleted)
			require.NoError(t, f.db.SetAutoReviewIntentPublicationByRun(intent.RunID, tc.publication))

			f.p.settleAutoReviewIntents()
			settled := f.intents(t)[0]
			assert.Equal(t, tc.want, settled.Status)
			assert.Equal(t, intent.RunID, settled.RunID, "settling keeps the run link")
		})
	}
}

func TestHeadFinishedWhileDraftIsReviewedAgainWhenReady(t *testing.T) {
	f := newAutoReviewFixture(t, true, "*")
	require.NoError(t, f.p.HandleWebhookDelivery(context.Background(), readyDelivery("opened", autoReviewOldHead, false)))
	waitForDetachedReviews(t, f.p)
	first := f.intents(t)[0]
	waitForReviewRunStatus(t, f.db, first.RunID, db.ReviewRunStatusCompleted)
	require.NoError(t, f.db.SetAutoReviewIntentPublicationByRun(first.RunID, publicationSkippedPrefix+"pull request is a draft"))
	f.p.settleAutoReviewIntents()
	require.Equal(t, db.AutoReviewIntentSuperseded, f.intents(t)[0].Status)

	require.NoError(t, f.p.HandleWebhookDelivery(context.Background(), readyDelivery("ready_for_review", autoReviewOldHead, false)))
	waitForDetachedReviews(t, f.p)
	intents := f.intents(t)
	require.Len(t, intents, 1, "the same head reuses its intent row")
	assert.NotEqual(t, first.RunID, intents[0].RunID, "the ready transition gets a fresh run")
	assert.Len(t, f.generator.GenerateReviewCalls, 2)
}

func TestSettlementWaitsForThePublicationOutcomeThenConsultsTheLedger(t *testing.T) {
	f := newAutoReviewFixture(t, true, "*")
	require.NoError(t, f.p.HandleWebhookDelivery(context.Background(), readyDelivery("ready_for_review", autoReviewOldHead, false)))
	waitForDetachedReviews(t, f.p)
	intent := f.intents(t)[0]
	waitForReviewRunStatus(t, f.db, intent.RunID, db.ReviewRunStatusCompleted)
	require.NoError(t, f.db.SetAutoReviewIntentPublicationByRun(intent.RunID, ""))

	f.p.settleAutoReviewIntents()
	assert.Equal(t, db.AutoReviewIntentRunning, f.intents(t)[0].Status, "a just-completed run may still be publishing")

	stale := time.Now().Add(-autoReviewPublicationGrace - time.Minute)
	require.NoError(t, f.db.PatchReviewRun(intent.RunID, db.ReviewRunPatch{CompletedAt: &stale}))
	f.p.settleAutoReviewIntents()
	settled := f.intents(t)[0]
	assert.Equal(t, db.AutoReviewIntentFailed, settled.Status, "the comments may have reached GitHub before the ledger, so the head is not reviewed again automatically")
	assert.Equal(t, intent.RunID, settled.RunID)
}

func TestAdmissionFailureLeavesTheIntentQueued(t *testing.T) {
	f := newAutoReviewFixture(t, true, "*")
	f.p.cfg.AgenticReviews = true
	f.p.cfg.AgentBackend = service.AgentBackendOpenRouter
	f.p.cfg.AgentModel = service.DefaultOpenRouterAgentModel
	f.p.cfg.AgentEffort = "high"
	f.p.cfg.AgentWallClockSec = 30
	f.p.cfg.AgentMaxTurns = 5
	f.p.cfg.OpenRouterAPIKey = ""

	require.NoError(t, f.p.HandleWebhookDelivery(context.Background(), readyDelivery("ready_for_review", autoReviewOldHead, false)))
	intents := f.intents(t)
	require.Len(t, intents, 1)
	assert.Equal(t, db.AutoReviewIntentQueued, intents[0].Status, "an operator-fixable admission failure keeps the head owed")
	assert.Equal(t, "", intents[0].RunID)
	assert.Empty(t, f.runs())
}

func TestDispatchAdmitsWithinThePollBudgetAndLeavesTheRestQueued(t *testing.T) {
	f := newAutoReviewFixture(t, true, "*")
	f.p.firstPassSlots = make(chan struct{}, 1)
	f.gh.BatchGetPRStateResults = map[string]*github.PRState{}
	var prs []db.PR
	for n := 1; n <= 6; n++ {
		pr := db.PR{RepoOwner: "acme", RepoName: "example", PRNumber: n, LastCommitSHA: autoReviewOldHead, Status: "completed", Author: "alice", PRState: "open"}
		f.db.PRs[fmt.Sprintf("acme/example/%d", n)] = &pr
		prs = append(prs, pr)
		f.gh.BatchGetPRStateResults[fmt.Sprintf("acme/example/%d", n)] = &github.PRState{Owner: "acme", Repo: "example", Number: n, State: "OPEN", HeadRefOid: autoReviewOldHead}
		intent := db.AutoReviewIntent{RepoOwner: "acme", RepoName: "example", PRNumber: n, HeadSHA: autoReviewOldHead, Trigger: "opened"}
		_, err := f.db.EnsureAutoReviewIntent(&intent, nil)
		require.NoError(t, err)
	}

	f.p.dispatchAutoReviewIntents(context.Background(), prs, f.gh.BatchGetPRStateResults)
	queued, err := f.db.ListAutoReviewIntents(db.AutoReviewIntentFilter{Statuses: []string{db.AutoReviewIntentQueued}})
	require.NoError(t, err)
	assert.Len(t, queued, 6-f.p.pollAdmissionLimit(), "intents beyond the budget wait for the next cycle")
	waitForDetachedReviews(t, f.p)
}

func TestSettlementGivesAClaimedIntentTimeForItsRunRowThenRequeuesIt(t *testing.T) {
	f := newAutoReviewFixture(t, true, "*")
	claimed := db.AutoReviewIntent{RepoOwner: "acme", RepoName: "example", PRNumber: 7, HeadSHA: autoReviewOldHead, Trigger: "opened"}
	_, err := f.db.EnsureAutoReviewIntent(&claimed, nil)
	require.NoError(t, err)
	_, err = f.db.UpdateAutoReviewIntentStatus(claimed.ID, nil, db.AutoReviewIntentRunning, "run-not-yet-written")
	require.NoError(t, err)

	f.p.settleAutoReviewIntents()
	assert.Equal(t, db.AutoReviewIntentRunning, f.intents(t)[0].Status, "the run row may still be on its way")

	f.db.mu.Lock()
	f.db.AutoReviewIntents[0].UpdatedAt = time.Now().Add(-autoReviewClaimGrace - time.Minute)
	f.db.mu.Unlock()
	f.p.settleAutoReviewIntents()
	requeued := f.intents(t)[0]
	assert.Equal(t, db.AutoReviewIntentQueued, requeued.Status, "nothing executed, so the head is owed again")
	assert.Equal(t, "", requeued.RunID)
}

func TestWebhookLeavesTheIntentQueuedWhenTheResidentQueueIsFull(t *testing.T) {
	f := newAutoReviewFixture(t, true, "*")
	f.p.firstPassSlots = make(chan struct{}, 1)
	for n := 1; n <= f.p.pollAdmissionLimit(); n++ {
		f.p.activeReviews[prKey("acme", "busy", n)] = ProcessInfo{RunID: fmt.Sprintf("run-busy-%d", n)}
	}

	require.NoError(t, f.p.HandleWebhookDelivery(context.Background(), readyDelivery("ready_for_review", autoReviewOldHead, false)))
	intents := f.intents(t)
	require.Len(t, intents, 1)
	assert.Equal(t, db.AutoReviewIntentQueued, intents[0].Status)
	assert.Empty(t, f.runs(), "the dispatcher admits it once capacity frees up")
}

func TestIntentIsClaimedBeforeTheRunLaunches(t *testing.T) {
	f := newAutoReviewFixture(t, true, "*")
	intent := db.AutoReviewIntent{RepoOwner: "acme", RepoName: "example", PRNumber: 7, HeadSHA: autoReviewOldHead, Trigger: "opened"}
	_, err := f.db.EnsureAutoReviewIntent(&intent, nil)
	require.NoError(t, err)
	_, err = f.db.UpdateAutoReviewIntentStatus(intent.ID, nil, db.AutoReviewIntentSuperseded, "")
	require.NoError(t, err)

	f.p.admitAutoReviewIntent(context.Background(), intent, github.PullRequest{Owner: "acme", Repo: "example", Number: 7, CommitSHA: autoReviewOldHead, Author: "alice"})
	assert.Empty(t, f.runs(), "an intent that is no longer queued must not launch a review")
	assert.Equal(t, db.AutoReviewIntentSuperseded, f.intents(t)[0].Status)
}

func TestIntentTargetsAreCaseInsensitive(t *testing.T) {
	f := newAutoReviewFixture(t, true, "*")
	upper := readyDelivery("ready_for_review", autoReviewOldHead, false)
	upper.RepoOwner, upper.RepoName = "ACME", "Example"
	require.NoError(t, f.p.HandleWebhookDelivery(context.Background(), upper))
	waitForDetachedReviews(t, f.p)
	require.NoError(t, f.p.HandleWebhookDelivery(context.Background(), readyDelivery("ready_for_review", autoReviewOldHead, false)))
	assert.Len(t, f.intents(t), 1, "casing variants of the same PR share one intent")
	assert.Len(t, f.runs(), 1)
}

func TestWebhookIgnoresAuthorsOutsideTheAllowlist(t *testing.T) {
	f := newAutoReviewFixture(t, true, "bob")
	require.NoError(t, f.p.HandleWebhookDelivery(context.Background(), readyDelivery("ready_for_review", autoReviewOldHead, false)))
	assert.Empty(t, f.intents(t))
	assert.Empty(t, f.runs())
	assert.Empty(t, f.generator.GenerateReviewCalls)
}

func TestWebhookDoesNothingWhileTheSwitchIsOff(t *testing.T) {
	f := newAutoReviewFixture(t, false, "*")
	require.NoError(t, f.p.HandleWebhookDelivery(context.Background(), readyDelivery("opened", autoReviewOldHead, false)))
	assert.Empty(t, f.intents(t))
	assert.Empty(t, f.runs())
}

func TestWebhookOpenedDraftIsIgnoredAndOpenedReadyIsReviewed(t *testing.T) {
	f := newAutoReviewFixture(t, true, "*")
	require.NoError(t, f.p.HandleWebhookDelivery(context.Background(), readyDelivery("opened", autoReviewOldHead, true)))
	assert.Empty(t, f.intents(t))
	assert.Empty(t, f.runs())

	require.NoError(t, f.p.HandleWebhookDelivery(context.Background(), readyDelivery("opened", autoReviewNewHead, false)))
	waitForDetachedReviews(t, f.p)
	intents := f.intents(t)
	require.Len(t, intents, 1)
	assert.Equal(t, autoReviewNewHead, intents[0].HeadSHA)
	assert.Equal(t, "opened", intents[0].Trigger)
	require.Len(t, f.generator.GenerateReviewCalls, 1)
	assert.Equal(t, autoReviewNewHead, f.generator.GenerateReviewCalls[0].CommitSHA)
}

func TestWebhookSynchronizeSupersedesQueuedOlderHead(t *testing.T) {
	f := newAutoReviewFixture(t, true, "*")
	older := db.AutoReviewIntent{RepoOwner: "acme", RepoName: "example", PRNumber: 7, HeadSHA: autoReviewOldHead, Trigger: "ready_for_review"}
	_, err := f.db.EnsureAutoReviewIntent(&older, nil)
	require.NoError(t, err)

	require.NoError(t, f.p.HandleWebhookDelivery(context.Background(), readyDelivery("synchronize", autoReviewNewHead, false)))
	waitForDetachedReviews(t, f.p)

	byHead := map[string]db.AutoReviewIntent{}
	for _, intent := range f.intents(t) {
		byHead[intent.HeadSHA] = intent
	}
	require.Len(t, byHead, 2)
	assert.Equal(t, db.AutoReviewIntentSuperseded, byHead[autoReviewOldHead].Status)
	assert.Equal(t, db.AutoReviewIntentRunning, byHead[autoReviewNewHead].Status)
	require.Len(t, f.generator.GenerateReviewCalls, 1)
	assert.Equal(t, autoReviewNewHead, f.generator.GenerateReviewCalls[0].CommitSHA)
}

func TestWebhookConvertedToDraftAndClosedSupersedeQueuedIntents(t *testing.T) {
	for _, action := range []string{"converted_to_draft", "closed"} {
		t.Run(action, func(t *testing.T) {
			f := newAutoReviewFixture(t, true, "*")
			queued := db.AutoReviewIntent{RepoOwner: "acme", RepoName: "example", PRNumber: 7, HeadSHA: autoReviewOldHead, Trigger: "ready_for_review"}
			_, err := f.db.EnsureAutoReviewIntent(&queued, nil)
			require.NoError(t, err)

			d := readyDelivery(action, autoReviewOldHead, action == "converted_to_draft")
			require.NoError(t, f.p.HandleWebhookDelivery(context.Background(), d))

			intents := f.intents(t)
			require.Len(t, intents, 1)
			assert.Equal(t, db.AutoReviewIntentSuperseded, intents[0].Status)
			assert.Empty(t, f.runs())
		})
	}
}

func TestWebhookClosedMergedMarksPRMergedImmediately(t *testing.T) {
	for _, tc := range []struct {
		name      string
		merged    bool
		wantState string
	}{
		{name: "merged", merged: true, wantState: "merged"},
		{name: "closed without merge", merged: false, wantState: "closed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newAutoReviewFixture(t, true, "*")
			f.db.PRs["acme/example/7"] = &db.PR{
				ID: 7, RepoOwner: "acme", RepoName: "example", PRNumber: 7,
				LastCommitSHA: autoReviewOldHead, Status: "completed",
				Title: "Ready PR", Author: "alice", PRState: "open",
			}
			var events []string
			f.p.EventFunc = func(eventType string, payload interface{}) {
				events = append(events, eventType)
			}

			d := readyDelivery("closed", autoReviewOldHead, false)
			d.State = "closed"
			d.Merged = tc.merged
			require.NoError(t, f.p.HandleWebhookDelivery(context.Background(), d))

			assert.Equal(t, tc.wantState, f.db.PRs["acme/example/7"].PRState)
			assert.Equal(t, []string{"pr_updated"}, events)
		})
	}

	t.Run("untracked PR does not broadcast", func(t *testing.T) {
		f := newAutoReviewFixture(t, true, "*")
		var events []string
		f.p.EventFunc = func(eventType string, payload interface{}) {
			events = append(events, eventType)
		}

		d := readyDelivery("closed", autoReviewOldHead, false)
		d.State = "closed"
		d.Merged = true
		require.NoError(t, f.p.HandleWebhookDelivery(context.Background(), d))

		assert.Empty(t, events)
	})
}

func TestWebhookReopenedRestoresOpenStateImmediately(t *testing.T) {
	f := newAutoReviewFixture(t, true, "*")
	f.db.PRs["acme/example/7"] = &db.PR{
		ID: 7, RepoOwner: "acme", RepoName: "example", PRNumber: 7,
		LastCommitSHA: autoReviewOldHead, Status: "completed",
		Title: "Ready PR", Author: "alice", PRState: "closed",
	}
	var events []string
	f.p.EventFunc = func(eventType string, payload interface{}) {
		events = append(events, eventType)
	}

	d := readyDelivery("reopened", autoReviewOldHead, false)
	require.NoError(t, f.p.HandleWebhookDelivery(context.Background(), d))

	assert.Equal(t, "open", f.db.PRs["acme/example/7"].PRState)
	assert.Equal(t, []string{"pr_updated"}, events)
	assert.Empty(t, f.intents(t))
	assert.Empty(t, f.runs())
}

type failingPRStateDB struct {
	*MockDatabase
	getErr error
	setErr error
}

func (f *failingPRStateDB) GetPR(owner, repo string, prNumber int) (*db.PR, error) {
	if f.getErr != nil {
		return nil, f.getErr
	}
	return f.MockDatabase.GetPR(owner, repo, prNumber)
}

func (f *failingPRStateDB) SetPRState(owner, repo string, prNumber int, state string) error {
	if f.setErr != nil {
		return f.setErr
	}
	return f.MockDatabase.SetPRState(owner, repo, prNumber, state)
}

func TestWebhookStateSyncPropagatesDBErrors(t *testing.T) {
	for _, tc := range []struct {
		name   string
		action string
		merged bool
		getErr error
		setErr error
	}{
		{name: "closed GetPR error", action: "closed", merged: true, getErr: errors.New("db read failed")},
		{name: "closed SetPRState error", action: "closed", merged: true, setErr: errors.New("db write failed")},
		{name: "reopened SetPRState error", action: "reopened", setErr: errors.New("db write failed")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newAutoReviewFixture(t, true, "*")
			initialState := "open"
			if tc.action == "reopened" {
				initialState = "closed"
			}
			f.db.PRs["acme/example/7"] = &db.PR{
				ID: 7, RepoOwner: "acme", RepoName: "example", PRNumber: 7,
				LastCommitSHA: autoReviewOldHead, Status: "completed",
				Title: "Ready PR", Author: "alice", PRState: initialState,
			}
			f.p.db = &failingPRStateDB{MockDatabase: f.db, getErr: tc.getErr, setErr: tc.setErr}
			var events []string
			f.p.EventFunc = func(eventType string, payload interface{}) {
				events = append(events, eventType)
			}

			d := readyDelivery(tc.action, autoReviewOldHead, false)
			d.Merged = tc.merged
			if tc.action == "closed" {
				d.State = "closed"
			}
			err := f.p.HandleWebhookDelivery(context.Background(), d)
			require.Error(t, err)
			assert.Empty(t, events)
		})
	}
}

func TestWebhookLeavesIntentQueuedWhileAnotherReviewIsActive(t *testing.T) {
	f := newAutoReviewFixture(t, true, "*")
	rival := customReviewJob(t, "run-77700000000000000000000000000001")
	rival.PR = github.PullRequest{Owner: "acme", Repo: "example", Number: 7, CommitSHA: autoReviewOldHead}
	_, tracked := f.p.tryTrackReviewJob(context.Background(), rival)
	require.True(t, tracked)
	defer f.p.untrackReviewRun("acme", "example", 7, rival.RunID)

	require.NoError(t, f.p.HandleWebhookDelivery(context.Background(), readyDelivery("ready_for_review", autoReviewNewHead, false)))
	intents := f.intents(t)
	require.Len(t, intents, 1)
	assert.Equal(t, db.AutoReviewIntentQueued, intents[0].Status)
	assert.Equal(t, "", intents[0].RunID)
	assert.Empty(t, f.generator.GenerateReviewCalls)
}

func TestReadyReviewIsForcedPastAReviewCachedWhileDraft(t *testing.T) {
	f := newAutoReviewFixture(t, true, "*")
	f.db.PRs["acme/example/7"] = &db.PR{
		RepoOwner: "acme", RepoName: "example", PRNumber: 7, LastCommitSHA: autoReviewOldHead,
		Status: "completed", Draft: false, Title: "Ready PR", Author: "alice",
		ReviewHTMLPath: "review-acme-example-7-1111111.html",
	}
	f.storage.ExistingReviews["acme/example/7/"+autoReviewOldHead] = true

	require.NoError(t, f.p.HandleWebhookDelivery(context.Background(), readyDelivery("ready_for_review", autoReviewOldHead, false)))
	waitForDetachedReviews(t, f.p)

	require.Len(t, f.generator.GenerateReviewCalls, 1, "the cached draft-time review must not satisfy the ready review")
	runs := f.runs()
	require.Len(t, runs, 1)
	waitForReviewRunStatus(t, f.db, runs[0].RunID, db.ReviewRunStatusCompleted)
}

func trackedReadyPR(f autoReviewFixture, head string, draft bool) {
	f.db.PRs["acme/example/7"] = &db.PR{
		RepoOwner: "acme", RepoName: "example", PRNumber: 7, LastCommitSHA: head,
		Status: "completed", Draft: draft, Title: "Ready PR", Author: "alice", PRState: "open",
	}
	f.gh.BatchGetPRStateResults = map[string]*github.PRState{
		"acme/example/7": {Owner: "acme", Repo: "example", Number: 7, State: "OPEN", HeadRefOid: head, IsDraft: draft},
	}
}

func TestPollFallbackQueuesAndRunsMissingIntent(t *testing.T) {
	f := newAutoReviewFixture(t, true, "alice")
	trackedReadyPR(f, autoReviewOldHead, false)

	_, _, err := f.p.cleanupAndDetectOutdated(context.Background())
	require.NoError(t, err)
	waitForDetachedReviews(t, f.p)

	intents := f.intents(t)
	require.Len(t, intents, 1)
	assert.Equal(t, db.AutoReviewTriggerPollFallback, intents[0].Trigger)
	assert.Equal(t, autoReviewOldHead, intents[0].HeadSHA)
	assert.Equal(t, db.AutoReviewIntentRunning, intents[0].Status)
	assert.NotEmpty(t, intents[0].RunID)
	require.Len(t, f.generator.GenerateReviewCalls, 1)

	waitForReviewRunStatus(t, f.db, intents[0].RunID, db.ReviewRunStatusCompleted)
	require.NoError(t, f.db.SetAutoReviewIntentPublicationByRun(intents[0].RunID, publicationPosted))
	_, _, err = f.p.cleanupAndDetectOutdated(context.Background())
	require.NoError(t, err)
	assert.Equal(t, db.AutoReviewIntentDone, f.intents(t)[0].Status, "the next poll settles the finished run")
	assert.Len(t, f.generator.GenerateReviewCalls, 1)
}

func TestPollFallbackMarksAQueuedIntentDoneOnceAnotherRunPublishedTheHead(t *testing.T) {
	database, err := db.NewGormSQLite(":memory:")
	require.NoError(t, err)
	defer database.Close()
	require.NoError(t, database.SetSetting(SettingPublishEnabledAuthors, "alice"))
	require.NoError(t, database.SetSetting(settingAutoReviewReadyPRs, "true"))
	require.NoError(t, database.UpsertPR(&db.PR{
		RepoOwner: "acme", RepoName: "example", PRNumber: 7, LastCommitSHA: autoReviewOldHead,
		Status: "completed", Title: "Ready PR", Author: "alice", PRState: "open",
	}))
	waiting := db.AutoReviewIntent{RepoOwner: "acme", RepoName: "example", PRNumber: 7, HeadSHA: autoReviewOldHead, Trigger: "ready_for_review"}
	_, err = database.EnsureAutoReviewIntent(&waiting, nil)
	require.NoError(t, err)
	require.NoError(t, database.UpsertPublishedFinding(&db.PublishedFinding{
		RepoOwner: "acme", RepoName: "example", PRNumber: 7, Kind: db.PublishedKindSummary, Fingerprint: db.PublishedKindSummary,
		ReviewedSHA: autoReviewOldHead, LastSeenSHA: autoReviewOldHead, State: db.PublishedStateOpen, Rounds: 1,
	}))
	mockGH := NewMockGitHubClient()
	mockGH.BatchGetPRStateResults = map[string]*github.PRState{
		"acme/example/7": {Owner: "acme", Repo: "example", Number: 7, State: "OPEN", HeadRefOid: autoReviewOldHead},
	}
	generator := NewMockReviewGenerator()
	p := newTestPollerFull(mockGH, database, NewMockReviewStorage(), generator)

	_, _, err = p.cleanupAndDetectOutdated(context.Background())
	require.NoError(t, err)
	intents, err := database.ListAutoReviewIntents(db.AutoReviewIntentFilter{})
	require.NoError(t, err)
	require.Len(t, intents, 1)
	assert.Equal(t, db.AutoReviewIntentDone, intents[0].Status)
	assert.Empty(t, generator.GenerateReviewCalls, "a head another run already commented on is not reviewed again")
}

func TestWebhookRecordsAnAlreadyPublishedHeadAsDone(t *testing.T) {
	database, err := db.NewGormSQLite(":memory:")
	require.NoError(t, err)
	defer database.Close()
	require.NoError(t, database.SetSetting(SettingPublishEnabledAuthors, "alice"))
	require.NoError(t, database.SetSetting(settingAutoReviewReadyPRs, "true"))
	waiting := db.AutoReviewIntent{RepoOwner: "acme", RepoName: "example", PRNumber: 7, HeadSHA: autoReviewOldHead, Trigger: db.AutoReviewTriggerPollFallback}
	_, err = database.EnsureAutoReviewIntent(&waiting, nil)
	require.NoError(t, err)
	require.NoError(t, database.UpsertPublishedFinding(&db.PublishedFinding{
		RepoOwner: "acme", RepoName: "example", PRNumber: 7, Kind: db.PublishedKindSummary, Fingerprint: db.PublishedKindSummary,
		ReviewedSHA: autoReviewOldHead, LastSeenSHA: autoReviewOldHead, State: db.PublishedStateOpen, Rounds: 1,
	}))
	generator := NewMockReviewGenerator()
	p := newTestPollerFull(NewMockGitHubClient(), database, NewMockReviewStorage(), generator)

	require.NoError(t, p.HandleWebhookDelivery(context.Background(), readyDelivery("opened", autoReviewOldHead, false)))
	intents, err := database.ListAutoReviewIntents(db.AutoReviewIntentFilter{})
	require.NoError(t, err)
	require.Len(t, intents, 1)
	assert.Equal(t, db.AutoReviewIntentDone, intents[0].Status)
	assert.Equal(t, publicationPosted, intents[0].Publication)
	assert.Empty(t, generator.GenerateReviewCalls, "a delivery that arrives after another run commented on the head starts nothing")

	require.NoError(t, p.HandleWebhookDelivery(context.Background(), readyDelivery("synchronize", autoReviewNewHead, false)))
	intents, err = database.ListAutoReviewIntents(db.AutoReviewIntentFilter{HeadSHA: autoReviewNewHead})
	require.NoError(t, err)
	require.Len(t, intents, 1)
	assert.NotEqual(t, db.AutoReviewIntentDone, intents[0].Status, "a new head is still owed a review")
	waitForDetachedReviews(t, p)
}

func TestPollFallbackRecordsAnAlreadyPublishedHeadAsDone(t *testing.T) {
	database, err := db.NewGormSQLite(":memory:")
	require.NoError(t, err)
	defer database.Close()
	require.NoError(t, database.SetSetting(SettingPublishEnabledAuthors, "alice"))
	require.NoError(t, database.SetSetting(settingAutoReviewReadyPRs, "true"))
	require.NoError(t, database.UpsertPR(&db.PR{
		RepoOwner: "acme", RepoName: "example", PRNumber: 7, LastCommitSHA: autoReviewOldHead,
		Status: "completed", Title: "Ready PR", Author: "alice", PRState: "open",
	}))
	require.NoError(t, database.UpsertPublishedFinding(&db.PublishedFinding{
		RepoOwner: "acme", RepoName: "example", PRNumber: 7, Kind: db.PublishedKindSummary, Fingerprint: db.PublishedKindSummary,
		ReviewedSHA: autoReviewOldHead, LastSeenSHA: autoReviewOldHead, State: db.PublishedStateOpen, Rounds: 1,
	}))
	mockGH := NewMockGitHubClient()
	mockGH.BatchGetPRStateResults = map[string]*github.PRState{
		"acme/example/7": {Owner: "acme", Repo: "example", Number: 7, State: "OPEN", HeadRefOid: autoReviewOldHead},
	}
	generator := NewMockReviewGenerator()
	p := newTestPollerFull(mockGH, database, NewMockReviewStorage(), generator)

	_, _, err = p.cleanupAndDetectOutdated(context.Background())
	require.NoError(t, err)
	intents, err := database.ListAutoReviewIntents(db.AutoReviewIntentFilter{})
	require.NoError(t, err)
	require.Len(t, intents, 1)
	assert.Equal(t, db.AutoReviewIntentDone, intents[0].Status)
	assert.Equal(t, publicationPosted, intents[0].Publication)
	assert.Empty(t, generator.GenerateReviewCalls, "a head PRism already commented on is not reviewed again on enablement")
}

func TestPollFallbackSkipsHeadsWithADoneIntentDraftsAndOtherAuthors(t *testing.T) {
	f := newAutoReviewFixture(t, true, "alice")
	trackedReadyPR(f, autoReviewOldHead, false)
	done := db.AutoReviewIntent{RepoOwner: "acme", RepoName: "example", PRNumber: 7, HeadSHA: autoReviewOldHead, Trigger: "ready_for_review"}
	_, err := f.db.EnsureAutoReviewIntent(&done, nil)
	require.NoError(t, err)
	_, err = f.db.UpdateAutoReviewIntentStatus(done.ID, nil, db.AutoReviewIntentDone, "run-done")
	require.NoError(t, err)

	_, _, err = f.p.cleanupAndDetectOutdated(context.Background())
	require.NoError(t, err)
	intents := f.intents(t)
	require.Len(t, intents, 1)
	assert.Equal(t, db.AutoReviewIntentDone, intents[0].Status)
	assert.Empty(t, f.generator.GenerateReviewCalls)

	f.db.AutoReviewIntents = nil
	trackedReadyPR(f, autoReviewOldHead, true)
	_, _, err = f.p.cleanupAndDetectOutdated(context.Background())
	require.NoError(t, err)
	assert.Empty(t, f.intents(t), "a draft never gets a fallback intent")

	trackedReadyPR(f, autoReviewOldHead, false)
	f.db.PRs["acme/example/7"].Author = "mallory"
	_, _, err = f.p.cleanupAndDetectOutdated(context.Background())
	require.NoError(t, err)
	assert.Empty(t, f.intents(t), "an author outside the allowlist never gets a fallback intent")
}

func TestPollFallbackNewHeadSupersedesQueuedOlderHead(t *testing.T) {
	f := newAutoReviewFixture(t, true, "alice")
	trackedReadyPR(f, autoReviewNewHead, false)
	older := db.AutoReviewIntent{RepoOwner: "acme", RepoName: "example", PRNumber: 7, HeadSHA: autoReviewOldHead, Trigger: "synchronize"}
	_, err := f.db.EnsureAutoReviewIntent(&older, nil)
	require.NoError(t, err)

	_, _, err = f.p.cleanupAndDetectOutdated(context.Background())
	require.NoError(t, err)
	waitForDetachedReviews(t, f.p)

	byHead := map[string]db.AutoReviewIntent{}
	for _, intent := range f.intents(t) {
		byHead[intent.HeadSHA] = intent
	}
	require.Len(t, byHead, 2)
	assert.Equal(t, db.AutoReviewIntentSuperseded, byHead[autoReviewOldHead].Status)
	assert.Equal(t, db.AutoReviewIntentRunning, byHead[autoReviewNewHead].Status)
}

func TestPollFallbackDoesNothingWhileTheSwitchIsOff(t *testing.T) {
	f := newAutoReviewFixture(t, false, "*")
	trackedReadyPR(f, autoReviewOldHead, false)
	_, _, err := f.p.cleanupAndDetectOutdated(context.Background())
	require.NoError(t, err)
	assert.Empty(t, f.intents(t))
	assert.Empty(t, f.runs())
}

func TestPublishGateStillDeniesWhenTheAllowlistIsEmpty(t *testing.T) {
	f := newAutoReviewFixture(t, true, "")
	allowed, err := f.p.publishAllowedFor("alice")
	require.NoError(t, err)
	assert.False(t, allowed)
	eligible, err := f.p.autoReviewEligible("alice")
	require.NoError(t, err)
	assert.False(t, eligible)

	require.NoError(t, f.db.SetSetting(SettingPublishEnabledAuthors, "ALICE"))
	eligible, err = f.p.autoReviewEligible("alice")
	require.NoError(t, err)
	assert.True(t, eligible)
}

const (
	autoReviewThirdHead = "3333333333333333333333333333333333333333"
	diffOne             = "diff --git a/a.go b/a.go\n--- a/a.go\n+++ b/a.go\n@@ -1,2 +1,3 @@\n a\n+b\n c\n"
	diffTwo             = "diff --git a/a.go b/a.go\n--- a/a.go\n+++ b/a.go\n@@ -1,2 +1,3 @@\n a\n+changed\n c\n"
)

func stubDiff(diffs map[string]string, current *string) func(context.Context, string, string, int) (string, error) {
	return func(context.Context, string, string, int) (string, error) {
		return diffs[*current], nil
	}
}

func (f autoReviewFixture) intentFor(t *testing.T, head string) db.AutoReviewIntent {
	t.Helper()
	for _, intent := range f.intents(t) {
		if intent.HeadSHA == head {
			return intent
		}
	}
	t.Fatalf("no intent for %s", head[:7])
	return db.AutoReviewIntent{}
}

func TestWebhookSynchronizeWaitsForTheDebounceWindowThenThePollAdmitsIt(t *testing.T) {
	f := newAutoReviewFixture(t, true, "*")
	f.p.cfg.AutoReviewSyncDebounceSec = 90
	trackedReadyPR(f, autoReviewNewHead, false)

	require.NoError(t, f.p.HandleWebhookDelivery(context.Background(), readyDelivery("synchronize", autoReviewNewHead, false)))
	intent := f.intentFor(t, autoReviewNewHead)
	assert.Equal(t, db.AutoReviewIntentQueued, intent.Status, "a push is held, not admitted at once")
	assert.Empty(t, f.generator.GenerateReviewCalls)

	_, _, err := f.p.cleanupAndDetectOutdated(context.Background())
	require.NoError(t, err)
	assert.Equal(t, db.AutoReviewIntentQueued, f.intentFor(t, autoReviewNewHead).Status, "the poll leaves it queued inside the window")
	assert.Empty(t, f.generator.GenerateReviewCalls)

	f.db.mu.Lock()
	for _, row := range f.db.AutoReviewIntents {
		row.CreatedAt = row.CreatedAt.Add(-2 * time.Minute)
	}
	f.db.mu.Unlock()
	_, _, err = f.p.cleanupAndDetectOutdated(context.Background())
	require.NoError(t, err)
	waitForDetachedReviews(t, f.p)
	assert.Equal(t, db.AutoReviewIntentRunning, f.intentFor(t, autoReviewNewHead).Status, "past the window the poll admits it")
	require.Len(t, f.generator.GenerateReviewCalls, 1)
	assert.Equal(t, autoReviewNewHead, f.generator.GenerateReviewCalls[0].CommitSHA)
}

func TestWebhookReadyForReviewIsNotDebounced(t *testing.T) {
	f := newAutoReviewFixture(t, true, "*")
	f.p.cfg.AutoReviewSyncDebounceSec = 90
	require.NoError(t, f.p.HandleWebhookDelivery(context.Background(), readyDelivery("ready_for_review", autoReviewOldHead, false)))
	waitForDetachedReviews(t, f.p)
	assert.Equal(t, db.AutoReviewIntentRunning, f.intentFor(t, autoReviewOldHead).Status)
	require.Len(t, f.generator.GenerateReviewCalls, 1)
}

func TestPushWithAnUnchangedDiffIsSettledWithoutAReview(t *testing.T) {
	f := newAutoReviewFixture(t, true, "*")
	f.p.cfg.AutoReviewSkipUnchangedDiff = true
	head := autoReviewOldHead
	f.p.prDiffFn = stubDiff(map[string]string{autoReviewOldHead: diffOne, autoReviewNewHead: diffOne, autoReviewThirdHead: diffTwo}, &head)

	require.NoError(t, f.p.HandleWebhookDelivery(context.Background(), readyDelivery("ready_for_review", autoReviewOldHead, false)))
	waitForDetachedReviews(t, f.p)
	first := f.intentFor(t, autoReviewOldHead)
	assert.Equal(t, github.PatchID(diffOne), first.PatchID, "every admitted intent records its patch id")
	waitForReviewRunStatus(t, f.db, first.RunID, db.ReviewRunStatusCompleted)
	require.NoError(t, f.db.SetAutoReviewIntentPublicationByRun(first.RunID, publicationPosted))
	f.p.settleAutoReviewIntents()

	head = autoReviewNewHead
	require.NoError(t, f.p.HandleWebhookDelivery(context.Background(), readyDelivery("synchronize", autoReviewNewHead, false)))
	waitForDetachedReviews(t, f.p)
	merge := f.intentFor(t, autoReviewNewHead)
	assert.Equal(t, db.AutoReviewIntentDone, merge.Status, "a merge-only push is settled, not reviewed")
	assert.Equal(t, publicationSkippedUnchangedPrefix+"1111111", merge.Publication)
	assert.Equal(t, github.PatchID(diffOne), merge.PatchID)
	require.Len(t, f.generator.GenerateReviewCalls, 1)

	head = autoReviewThirdHead
	require.NoError(t, f.p.HandleWebhookDelivery(context.Background(), readyDelivery("synchronize", autoReviewThirdHead, false)))
	waitForDetachedReviews(t, f.p)
	assert.Equal(t, db.AutoReviewIntentRunning, f.intentFor(t, autoReviewThirdHead).Status, "a push that changes the diff is reviewed")
	require.Len(t, f.generator.GenerateReviewCalls, 2)
	assert.Equal(t, autoReviewThirdHead, f.generator.GenerateReviewCalls[1].CommitSHA)
}

func TestUnchangedDiffSkipNeedsACompletedEarlierReview(t *testing.T) {
	f := newAutoReviewFixture(t, true, "*")
	f.p.cfg.AutoReviewSkipUnchangedDiff = true
	head := autoReviewOldHead
	f.p.prDiffFn = stubDiff(map[string]string{autoReviewOldHead: diffOne, autoReviewNewHead: diffOne}, &head)

	superseded := db.AutoReviewIntent{RepoOwner: "acme", RepoName: "example", PRNumber: 7, HeadSHA: autoReviewOldHead, Trigger: "synchronize", PatchID: github.PatchID(diffOne)}
	_, err := f.db.EnsureAutoReviewIntent(&superseded, nil)
	require.NoError(t, err)
	_, err = f.db.UpdateAutoReviewIntentStatus(superseded.ID, nil, db.AutoReviewIntentSuperseded, "")
	require.NoError(t, err)

	head = autoReviewNewHead
	require.NoError(t, f.p.HandleWebhookDelivery(context.Background(), readyDelivery("synchronize", autoReviewNewHead, false)))
	waitForDetachedReviews(t, f.p)
	assert.Equal(t, db.AutoReviewIntentRunning, f.intentFor(t, autoReviewNewHead).Status, "a head whose earlier twin never completed a review is reviewed")
	require.Len(t, f.generator.GenerateReviewCalls, 1)
}

func TestUnchangedDiffSkipIsOffWhenTheFlagIsOffOrTheDiffFails(t *testing.T) {
	for name, arrange := range map[string]func(f autoReviewFixture){
		"flag off": func(f autoReviewFixture) {
			f.p.cfg.AutoReviewSkipUnchangedDiff = false
			f.p.prDiffFn = func(context.Context, string, string, int) (string, error) { return diffOne, nil }
		},
		"diff unavailable": func(f autoReviewFixture) {
			f.p.cfg.AutoReviewSkipUnchangedDiff = true
			f.p.prDiffFn = func(context.Context, string, string, int) (string, error) { return "", fmt.Errorf("HTTP 502") }
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newAutoReviewFixture(t, true, "*")
			arrange(f)
			done := db.AutoReviewIntent{RepoOwner: "acme", RepoName: "example", PRNumber: 7, HeadSHA: autoReviewOldHead, Trigger: "ready_for_review", PatchID: github.PatchID(diffOne)}
			_, err := f.db.EnsureAutoReviewIntent(&done, nil)
			require.NoError(t, err)
			_, err = f.db.UpdateAutoReviewIntentStatus(done.ID, nil, db.AutoReviewIntentDone, "run-1")
			require.NoError(t, err)

			require.NoError(t, f.p.HandleWebhookDelivery(context.Background(), readyDelivery("synchronize", autoReviewNewHead, false)))
			waitForDetachedReviews(t, f.p)
			assert.Equal(t, db.AutoReviewIntentRunning, f.intentFor(t, autoReviewNewHead).Status)
			require.Len(t, f.generator.GenerateReviewCalls, 1)
		})
	}
}

func TestDebouncedAdmitsAtOnceWhenPollingIsDisabled(t *testing.T) {
	now := time.Now().UTC()
	intent := db.AutoReviewIntent{Trigger: autoReviewTriggerSync, CreatedAt: now}
	p := &Poller{cfg: &config.Config{AutoReviewSyncDebounceSec: 90}}
	assert.True(t, p.debounced(intent, now))
	p.cfg.DisablePolling = true
	assert.False(t, p.debounced(intent, now), "without a poll nothing would admit the head later")
}

func TestPushWithUnchangedDiffCarriesEarlierReviewForward(t *testing.T) {
	f := newAutoReviewFixture(t, true, "*")
	f.p.cfg.AutoReviewSkipUnchangedDiff = true
	expectedReport := gcs.ReviewFileName("acme", "example", 7, autoReviewOldHead)
	expectedSidecar := gcs.ReviewJSONFileName(expectedReport)
	f.p.reviewDir = t.TempDir()
	f.storage.SaveSidecarFunc = func(_ context.Context, filename, _ string, content []byte) error {
		for _, name := range []string{filename, expectedSidecar} {
			path := filepath.Join(f.p.reviewDir, name)
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				return err
			}
			if err := os.WriteFile(path, content, 0o644); err != nil {
				return err
			}
		}
		return nil
	}
	head := autoReviewOldHead
	f.p.prDiffFn = stubDiff(map[string]string{
		autoReviewOldHead:   diffOne,
		autoReviewNewHead:   diffOne,
		autoReviewThirdHead: diffOne,
	}, &head)
	require.NoError(t, f.db.UpsertPR(&db.PR{
		RepoOwner: "acme", RepoName: "example", PRNumber: 7,
		LastCommitSHA: autoReviewOldHead, Status: "pending", Author: "alice",
	}))

	require.NoError(t, f.p.HandleWebhookDelivery(context.Background(), readyDelivery("ready_for_review", autoReviewOldHead, false)))
	waitForDetachedReviews(t, f.p)
	first := f.intentFor(t, autoReviewOldHead)
	waitForReviewRunStatus(t, f.db, first.RunID, db.ReviewRunStatusCompleted)
	require.NoError(t, f.db.SetAutoReviewIntentPublicationByRun(first.RunID, publicationPosted))
	f.p.settleAutoReviewIntents()

	prBefore, err := f.db.GetPR("acme", "example", 7)
	require.NoError(t, err)
	require.Equal(t, "completed", prBefore.Status)
	require.Equal(t, expectedReport, prBefore.ReviewHTMLPath)
	require.NotNil(t, prBefore.MergeConfidence)
	expectedConfidence := *prBefore.MergeConfidence

	head = autoReviewNewHead
	require.NoError(t, f.p.HandleWebhookDelivery(context.Background(), readyDelivery("synchronize", autoReviewNewHead, false)))
	waitForDetachedReviews(t, f.p)
	require.Len(t, f.generator.GenerateReviewCalls, 1)

	prAfterWebhook, err := f.db.GetPR("acme", "example", 7)
	require.NoError(t, err)
	assert.Equal(t, "completed", prAfterWebhook.Status)
	assert.Equal(t, autoReviewNewHead, prAfterWebhook.LastCommitSHA)
	assert.Equal(t, expectedReport, prAfterWebhook.ReviewHTMLPath)
	assert.Equal(t, first.RunID, prAfterWebhook.ReviewRunID)
	require.NotNil(t, prAfterWebhook.MergeConfidence)
	assert.Equal(t, expectedConfidence, *prAfterWebhook.MergeConfidence)
	var runInfo map[string]any
	require.NoError(t, json.Unmarshal([]byte(prAfterWebhook.ReviewRunJSON), &runInfo))
	assert.Equal(t, autoReviewOldHead, runInfo["carried_from_sha"])

	reset, err := f.db.ResetPRToOutdated("acme", "example", 7, autoReviewNewHead, autoReviewThirdHead)
	require.NoError(t, err)
	require.True(t, reset)
	head = autoReviewThirdHead
	require.NoError(t, f.p.HandleWebhookDelivery(context.Background(), readyDelivery("synchronize", autoReviewThirdHead, false)))
	waitForDetachedReviews(t, f.p)
	require.Len(t, f.generator.GenerateReviewCalls, 1)

	prAfterOutdated, err := f.db.GetPR("acme", "example", 7)
	require.NoError(t, err)
	assert.Equal(t, "completed", prAfterOutdated.Status)
	assert.Equal(t, autoReviewThirdHead, prAfterOutdated.LastCommitSHA)
	assert.Equal(t, expectedReport, prAfterOutdated.ReviewHTMLPath)
	assert.Equal(t, first.RunID, prAfterOutdated.ReviewRunID)
	require.NotNil(t, prAfterOutdated.MergeConfidence)
	assert.Equal(t, expectedConfidence, *prAfterOutdated.MergeConfidence)
	runInfo = nil
	require.NoError(t, json.Unmarshal([]byte(prAfterOutdated.ReviewRunJSON), &runInfo))
	assert.Equal(t, autoReviewOldHead, runInfo["carried_from_sha"])
}

func TestUnchangedDiffCarryForwardDoesNotOverwriteDirectReview(t *testing.T) {
	f := newAutoReviewFixture(t, true, "*")
	f.p.cfg.AutoReviewSkipUnchangedDiff = true
	head := autoReviewOldHead
	f.p.prDiffFn = stubDiff(map[string]string{
		autoReviewOldHead: diffOne,
		autoReviewNewHead: diffOne,
	}, &head)
	require.NoError(t, f.db.UpsertPR(&db.PR{
		RepoOwner: "acme", RepoName: "example", PRNumber: 7,
		LastCommitSHA: autoReviewOldHead, Status: "pending", Author: "alice",
	}))

	require.NoError(t, f.p.HandleWebhookDelivery(context.Background(), readyDelivery("ready_for_review", autoReviewOldHead, false)))
	waitForDetachedReviews(t, f.p)
	first := f.intentFor(t, autoReviewOldHead)
	waitForReviewRunStatus(t, f.db, first.RunID, db.ReviewRunStatusCompleted)
	require.NoError(t, f.db.SetAutoReviewIntentPublicationByRun(first.RunID, publicationPosted))
	f.p.settleAutoReviewIntents()

	directReport := gcs.ReviewFileName("acme", "example", 7, autoReviewNewHead)
	require.NoError(t, f.db.MarkPRCompleted(
		"acme", "example", 7, autoReviewNewHead, directReport,
		2, 1, 0, "request_changes", false, "run-direct-head-b", `{"run_id":"run-direct-head-b"}`,
	))

	head = autoReviewNewHead
	require.NoError(t, f.p.HandleWebhookDelivery(context.Background(), readyDelivery("synchronize", autoReviewNewHead, false)))
	waitForDetachedReviews(t, f.p)
	require.Len(t, f.generator.GenerateReviewCalls, 1)

	got, err := f.db.GetPR("acme", "example", 7)
	require.NoError(t, err)
	assert.Equal(t, "completed", got.Status)
	assert.Equal(t, autoReviewNewHead, got.LastCommitSHA)
	assert.Equal(t, directReport, got.ReviewHTMLPath)
	assert.Equal(t, "run-direct-head-b", got.ReviewRunID)
	assert.Equal(t, 2, got.CriticalCount)
	assert.Equal(t, "request_changes", got.ReviewVerdict)
	assert.NotContains(t, got.ReviewRunJSON, "carried_from_sha")
}

func TestUnchangedDiffCarryForwardSkipsOnRunLookupError(t *testing.T) {
	f := newAutoReviewFixture(t, true, "*")
	f.p.cfg.AutoReviewSkipUnchangedDiff = true
	head := autoReviewOldHead
	f.p.prDiffFn = stubDiff(map[string]string{
		autoReviewOldHead: diffOne,
		autoReviewNewHead: diffOne,
	}, &head)
	require.NoError(t, f.db.UpsertPR(&db.PR{
		RepoOwner: "acme", RepoName: "example", PRNumber: 7,
		LastCommitSHA: autoReviewOldHead, Status: "pending", Author: "alice",
	}))

	require.NoError(t, f.p.HandleWebhookDelivery(context.Background(), readyDelivery("ready_for_review", autoReviewOldHead, false)))
	waitForDetachedReviews(t, f.p)
	first := f.intentFor(t, autoReviewOldHead)
	waitForReviewRunStatus(t, f.db, first.RunID, db.ReviewRunStatusCompleted)
	require.NoError(t, f.db.SetAutoReviewIntentPublicationByRun(first.RunID, publicationPosted))
	f.p.settleAutoReviewIntents()

	reset, err := f.db.ResetPRToOutdated("acme", "example", 7, autoReviewOldHead, autoReviewNewHead)
	require.NoError(t, err)
	require.True(t, reset)

	f.db.GetReviewRunFunc = func(string) (*db.ReviewRun, error) {
		return nil, fmt.Errorf("db timeout")
	}
	f.db.ListReviewRunsFunc = func(db.ReviewRunFilter) ([]db.ReviewRun, error) {
		return nil, fmt.Errorf("db timeout")
	}

	head = autoReviewNewHead
	require.NoError(t, f.p.HandleWebhookDelivery(context.Background(), readyDelivery("synchronize", autoReviewNewHead, false)))
	waitForDetachedReviews(t, f.p)
	require.Len(t, f.generator.GenerateReviewCalls, 1)

	got, err := f.db.GetPR("acme", "example", 7)
	require.NoError(t, err)
	assert.Equal(t, "pending", got.Status)
	assert.Empty(t, got.ReviewHTMLPath)
}

func reviewedUnchangedDiffFixture(t *testing.T) (autoReviewFixture, *string, db.AutoReviewIntent) {
	t.Helper()
	f := newAutoReviewFixture(t, true, "*")
	f.p.cfg.AutoReviewSkipUnchangedDiff = true
	head := autoReviewOldHead
	f.p.prDiffFn = stubDiff(map[string]string{
		autoReviewOldHead: diffOne,
		autoReviewNewHead: diffOne,
	}, &head)
	require.NoError(t, f.db.UpsertPR(&db.PR{
		RepoOwner: "acme", RepoName: "example", PRNumber: 7,
		LastCommitSHA: autoReviewOldHead, Status: "pending", Author: "alice",
	}))
	require.NoError(t, f.p.HandleWebhookDelivery(context.Background(), readyDelivery("ready_for_review", autoReviewOldHead, false)))
	waitForDetachedReviews(t, f.p)
	first := f.intentFor(t, autoReviewOldHead)
	waitForReviewRunStatus(t, f.db, first.RunID, db.ReviewRunStatusCompleted)
	require.NoError(t, f.db.SetAutoReviewIntentPublicationByRun(first.RunID, publicationPosted))
	f.p.settleAutoReviewIntents()
	return f, &head, first
}

func TestUnchangedDiffCarryForwardUsesTheReviewShownOnTheRow(t *testing.T) {
	f, head, first := reviewedUnchangedDiffFixture(t)

	const manualRunID = "run-54000000000000000000000000000002"
	autoRun, err := f.db.GetReviewRun(first.RunID)
	require.NoError(t, err)
	manualRun := *autoRun
	manualRun.RunID = manualRunID
	manualRun.CriticalCount, manualRun.Verdict = 3, "request_changes"
	f.db.mu.Lock()
	f.db.ReviewRuns[manualRunID] = &manualRun
	f.db.mu.Unlock()
	report := gcs.ReviewFileName("acme", "example", 7, autoReviewOldHead)
	require.NoError(t, f.db.MarkPRCompleted(
		"acme", "example", 7, autoReviewOldHead, report,
		3, 0, 0, "request_changes", false, manualRunID, `{"run_id":"`+manualRunID+`"}`,
	))

	*head = autoReviewNewHead
	require.NoError(t, f.p.HandleWebhookDelivery(context.Background(), readyDelivery("synchronize", autoReviewNewHead, false)))
	waitForDetachedReviews(t, f.p)
	require.Len(t, f.generator.GenerateReviewCalls, 1)

	got, err := f.db.GetPR("acme", "example", 7)
	require.NoError(t, err)
	assert.Equal(t, "completed", got.Status)
	assert.Equal(t, autoReviewNewHead, got.LastCommitSHA)
	assert.Equal(t, manualRunID, got.ReviewRunID)
	assert.Equal(t, 3, got.CriticalCount)
	assert.Equal(t, "request_changes", got.ReviewVerdict)
	assert.Contains(t, got.ReviewRunJSON, `"carried_from_sha":"`+autoReviewOldHead+`"`)
}

func TestUnchangedDiffCarryForwardLeavesAConcurrentClaimAlone(t *testing.T) {
	f, head, _ := reviewedUnchangedDiffFixture(t)

	const claimRunID = "run-54000000000000000000000000000003"
	claimed := false
	f.db.GetReviewRunFunc = func(runID string) (*db.ReviewRun, error) {
		if !claimed {
			claimed = true
			require.NoError(t, f.db.SetPRGeneratingForReviewRun("acme", "example", 7, autoReviewNewHead, "Title", "alice", nil, false, claimRunID))
		}
		f.db.mu.RLock()
		defer f.db.mu.RUnlock()
		run := *f.db.ReviewRuns[runID]
		return &run, nil
	}

	*head = autoReviewNewHead
	require.NoError(t, f.p.HandleWebhookDelivery(context.Background(), readyDelivery("synchronize", autoReviewNewHead, false)))
	waitForDetachedReviews(t, f.p)
	require.True(t, claimed)

	got, err := f.db.GetPR("acme", "example", 7)
	require.NoError(t, err)
	assert.Equal(t, "generating", got.Status)
	assert.Equal(t, claimRunID, f.db.ProjectionRunIDs[prDBKey("acme", "example", 7)])
}
