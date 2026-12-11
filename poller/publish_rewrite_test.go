package poller

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"sync/atomic"
	"testing"
	"time"

	"pr-review-server/db"
	"pr-review-server/github"
	"pr-review-server/pkg/publisher"
	"pr-review-server/pkg/reviewer/payload"
	"pr-review-server/pkg/reviewer/runconfig"
	"pr-review-server/pkg/reviewer/service"
	"pr-review-server/pkg/reviewer/types"
	"pr-review-server/pkg/rewrite"
)

type rewriteFixture struct {
	p      *Poller
	exec   *reviewExecution
	review *service.AgentReview
	seen   []rewrite.Item
	calls  atomic.Int32
}

func newRewriteFixture(t *testing.T, mode string, runErr error) *rewriteFixture {
	t.Helper()
	cfg := testConfig()
	cfg.PublishRewrite, cfg.PublishRewriteModel, cfg.PublishRewriteWallClockSec = mode, "writer", 60
	db := NewMockDatabase()
	_ = db.SetSetting(SettingPublishEnabledAuthors, "alice")
	f := &rewriteFixture{
		p: &Poller{cfg: cfg, db: db, storage: &MockReviewStorage{}},
		exec: &reviewExecution{Job: ReviewJob{RunID: "run1", PR: github.PullRequest{
			Owner: "o", Repo: "r", Number: 7, CommitSHA: "abcdef1234567890", Author: "alice",
		}}},
		review: &service.AgentReview{Comments: []types.LineComment{
			{FilePath: "a.go", LineNumber: 3, Importance: "MEDIUM", CommentBody: "Real bug", FindingContract: &types.FindingContract{Headline: "A long headline", Uncertainty: "Unsure"}},
			{FilePath: "b.go", LineNumber: 9, Importance: "LOW", CommentBody: "A note"},
			{FilePath: "c.go", LineNumber: 1, Importance: "CRITICAL", CommentBody: "Dropped by the gate", Verification: &types.Verification{Status: types.VerifySkipped, Gate: "BAD", GateApplied: true}},
			{FilePath: "SUMMARY", Summary: &types.SummaryBlock{Verdict: "approve"}},
		}},
	}
	orig := rewriteRunFn
	t.Cleanup(func() { rewriteRunFn = orig })
	rewriteRunFn = func(_ context.Context, _ service.AgentConfig, _ service.Spawner, in service.RewriteInput) (*service.RewriteResult, error) {
		f.calls.Add(1)
		f.seen = in.Items
		if runErr != nil {
			return &service.RewriteResult{CostUSD: 0.01}, runErr
		}
		res := &service.RewriteResult{CostUSD: 0.02}
		for _, it := range in.Items {
			res.Rewrites = append(res.Rewrites, rewrite.Result{ID: it.ID, Title: "Short title", Body: "Trigger. Consequence. Fix it."})
		}
		return res, nil
	}
	return f
}

func (f *rewriteFixture) run() *RewriteReport {
	return f.p.rewriteReview(context.Background(), f.exec, service.AgentConfig{CloneRootDir: "/tmp/clones"}, f.review)
}

func TestRewriteOnSetsTheDisplayOfInlineBoundFindingsOnly(t *testing.T) {
	f := newRewriteFixture(t, gateModeOn, nil)
	rep := f.run()
	if rep.Status != "applied" || rep.Items != 1 || rep.Rewritten != 1 || rep.CostUSD != 0.02 {
		t.Fatalf("report = %+v", rep)
	}
	if len(f.seen) != 1 || f.seen[0].Headline != "A long headline" || f.seen[0].Caveat != "Unsure" || f.seen[0].Explanation != "Real bug" {
		t.Fatalf("items = %+v", f.seen)
	}
	c := f.review.Comments
	if c[0].Display == nil || c[0].Display.Title != "Short title" || c[0].CommentBody != "Real bug" {
		t.Errorf("inline finding: %+v", c[0])
	}
	if c[1].Display != nil || c[2].Display != nil {
		t.Error("a LOW note or a gated finding was rewritten")
	}
}

func TestRewriteFailsOpen(t *testing.T) {
	f := newRewriteFixture(t, gateModeOn, errors.New("timeout"))
	if rep := f.run(); rep.Status != "error" || f.review.Comments[0].Display != nil {
		t.Fatalf("report = %+v display = %+v", rep, f.review.Comments[0].Display)
	}
}

func TestRewriteShadowChangesNothing(t *testing.T) {
	f := newRewriteFixture(t, gateModeShadow, nil)
	if rep := f.run(); rep.Status != "pending" {
		t.Fatalf("report = %+v", rep)
	}
	deadline := time.Now().Add(2 * time.Second)
	for (f.calls.Load() == 0 || len(rewriteBackground) > 0) && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if f.calls.Load() != 1 || f.review.Comments[0].Display != nil {
		t.Fatalf("calls %d, display %+v", f.calls.Load(), f.review.Comments[0].Display)
	}
}

func TestRewriteSkipsWhenOffOrNothingPostsInline(t *testing.T) {
	if rep := newRewriteFixture(t, "off", nil).run(); rep != nil {
		t.Fatalf("off returned %+v", rep)
	}
	f := newRewriteFixture(t, gateModeOn, nil)
	f.review.Comments = f.review.Comments[1:]
	if rep := f.run(); rep.Skip != "no_inline_findings" || f.calls.Load() != 0 {
		t.Fatalf("report = %+v calls %d", rep, f.calls.Load())
	}
}

func TestRewriteSkipsOverBudgetAndLegacyTitles(t *testing.T) {
	f := newRewriteFixture(t, gateModeOn, nil)
	f.p.cfg.PublishRewriteBudgetUSD = 0.01
	day := time.Now().UTC().Format("2006-01-02")
	rewriteSpent(day, 0.02)
	t.Cleanup(func() { rewriteSpent(day, -0.02) })
	if rep := f.run(); rep.Skip != "over_budget" || f.calls.Load() != 0 {
		t.Fatalf("report = %+v calls %d", rep, f.calls.Load())
	}
	f = newRewriteFixture(t, gateModeOn, nil)
	f.p.cfg.PublishLegacyTitles = true
	if rep := f.run(); rep.Skip != "legacy_titles" || f.calls.Load() != 0 {
		t.Fatalf("report = %+v calls %d", rep, f.calls.Load())
	}
}

func TestRewriteIncludesLowsTheGateEndorsesForInlineOnlyWithTheSwitch(t *testing.T) {
	for _, on := range []bool{false, true} {
		if on {
			t.Setenv(publisher.GateEndorsedInlineEnv, "true")
		}
		f := newRewriteFixture(t, gateModeOn, nil)
		f.review.Comments[1].Verification = &types.Verification{Status: types.VerifySkipped, Gate: "GOOD", GateApplied: true}
		rep := f.run()
		if lowRewritten := f.review.Comments[1].Display != nil; lowRewritten != on || rep.Items != map[bool]int{false: 1, true: 2}[on] {
			t.Errorf("switch %v: report %+v, LOW rewritten %v", on, rep, lowRewritten)
		}
	}
}

func TestRewriteRecordsStageAttemptSyncAndShadow(t *testing.T) {
	t.Run("sync", func(t *testing.T) {
		f := newRewriteFixture(t, gateModeOn, nil)
		now := time.Now().UTC()
		lease := now.Add(time.Hour)
		mockDB := f.p.db.(*MockDatabase)
		if err := mockDB.CreateReviewRun(&db.ReviewRun{
			RunID: "run1", RepoOwner: "acme", RepoName: "example", PRNumber: 7, CommitSHA: "abcdef1234567890",
			TriggerSource: "poller", Profile: runconfig.ProfileLite, Status: db.ReviewRunStatusRunning,
			RequestedConfigJSON: "{}", EffectiveConfigJSON: "{}", ConfigSourcesJSON: "{}",
			ExecutionAttempt: 1, LeaseHolder: "holder-1", LeaseExpiresAt: &lease, AcceptedAt: now, QueuedAt: now,
		}); err != nil {
			t.Fatal(err)
		}
		f.exec.ExecutionAttempt = 1
		f.exec.Holder = "holder-1"

		rep := f.run()
		if rep.Status != "applied" {
			t.Fatalf("report = %+v", rep)
		}
		attempts, err := mockDB.ListReviewStageAttempts("run1")
		if err != nil {
			t.Fatal(err)
		}
		if len(attempts) != 1 || attempts[0].Stage != "rewrite" || attempts[0].Status != "completed" || math.Abs(attempts[0].CostUSD-0.02) > 1e-9 {
			t.Fatalf("attempts = %+v", attempts)
		}
		models := f.exec.providerModelUses()
		if len(models) != 1 || models[0].Stage != "rewrite" || math.Abs(models[0].CostUSD-0.02) > 1e-9 {
			t.Fatalf("providerModelUses = %+v", models)
		}
	})

	t.Run("shadow updates run models after completion", func(t *testing.T) {
		f := newRewriteFixture(t, gateModeShadow, nil)
		f.exec.Job.PR.Owner, f.exec.Job.PR.Repo = "acme", "example"
		now := time.Now().UTC()
		completedAt := now
		mockDB := f.p.db.(*MockDatabase)
		baseModels := `[{"stage":"agent","provider":"openrouter","requested_model":"m1","cost_usd":0.10}]`
		if err := mockDB.CreateReviewRun(&db.ReviewRun{
			RunID: "run1", RepoOwner: "acme", RepoName: "example", PRNumber: 7, CommitSHA: "abcdef1234567890",
			TriggerSource: "poller", Profile: runconfig.ProfileLite, Status: db.ReviewRunStatusCompleted,
			RequestedConfigJSON: "{}", EffectiveConfigJSON: "{}", ConfigSourcesJSON: "{}",
			ActualModelsJSON: baseModels,
			ExecutionAttempt: 1, AcceptedAt: now, QueuedAt: now, CompletedAt: &completedAt,
		}); err != nil {
			t.Fatal(err)
		}
		if err := mockDB.UpsertPR(&db.PR{
			RepoOwner: "acme", RepoName: "example", PRNumber: 7, Title: "t", Author: "alice", Status: "completed",
			ReviewRunID: "run1", ReviewRunJSON: `{"run_id":"run1","models":` + baseModels + `}`,
		}); err != nil {
			t.Fatal(err)
		}
		f.exec.ExecutionAttempt = 1

		if rep := f.run(); rep.Status != "pending" {
			t.Fatalf("report = %+v", rep)
		}
		deadline := time.Now().Add(2 * time.Second)
		for (f.calls.Load() == 0 || len(rewriteBackground) > 0) && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
		}

		attempts, err := mockDB.ListReviewStageAttempts("run1")
		if err != nil {
			t.Fatal(err)
		}
		if len(attempts) != 1 || attempts[0].Stage != "rewrite" || math.Abs(attempts[0].CostUSD-0.02) > 1e-9 {
			t.Fatalf("attempts = %+v", attempts)
		}
		run, err := mockDB.GetReviewRun("run1")
		if err != nil {
			t.Fatal(err)
		}
		var runModels []payload.ModelUse
		if err := json.Unmarshal([]byte(run.ActualModelsJSON), &runModels); err != nil {
			t.Fatalf("unmarshal ActualModelsJSON: %v", err)
		}
		if len(runModels) != 2 || runModels[1].Stage != "rewrite" || math.Abs(runModels[1].CostUSD-0.02) > 1e-9 {
			t.Fatalf("run models = %+v", runModels)
		}
		pr, err := mockDB.GetPR("acme", "example", 7)
		if err != nil {
			t.Fatal(err)
		}
		var prInfo payload.ReviewRunInfo
		if err := json.Unmarshal([]byte(pr.ReviewRunJSON), &prInfo); err != nil {
			t.Fatalf("unmarshal ReviewRunJSON: %v", err)
		}
		if len(prInfo.Models) != 2 || prInfo.Models[1].Stage != "rewrite" || math.Abs(prInfo.Models[1].CostUSD-0.02) > 1e-9 {
			t.Fatalf("pr models = %+v", prInfo.Models)
		}
	})
}
