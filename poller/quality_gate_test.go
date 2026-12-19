package poller

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"testing"
	"time"

	"pr-review-server/db"
	"pr-review-server/github"
	"pr-review-server/pkg/grader"
	"pr-review-server/pkg/reviewer/payload"
	"pr-review-server/pkg/reviewer/runconfig"
	"pr-review-server/pkg/reviewer/service"
	"pr-review-server/pkg/reviewer/types"
)

type gateFixture struct {
	p      *Poller
	exec   *reviewExecution
	review *service.AgentReview
	seen   []grader.Item
}

func newGateFixture(t *testing.T, mode, author string, grades map[string]string, runErr error) *gateFixture {
	t.Helper()
	cfg := testConfig()
	cfg.QualityGate = mode
	cfg.GraderModel, cfg.GraderWallClockSec, cfg.GraderMaxTurns = "judge", 60, 10
	db := NewMockDatabase()
	_ = db.SetSetting(SettingPublishEnabledAuthors, "alice")
	f := &gateFixture{
		p: &Poller{cfg: cfg, db: db, storage: &MockReviewStorage{}},
		exec: &reviewExecution{Job: ReviewJob{RunID: "run1", PR: github.PullRequest{
			Owner: "o", Repo: "r", Number: 7, CommitSHA: "abcdef1234567890", Author: author,
		}}},
		review: &service.AgentReview{
			Scope: &payload.ReviewScope{MergeBase: "base123"},
			Comments: []types.LineComment{
				{FilePath: "a.go", LineNumber: 3, Importance: "MEDIUM", CommentBody: "Restates the intended change"},
				{FilePath: "b.go", LineNumber: 9, Importance: "CRITICAL", CommentBody: "Fixture secret flagged"},
				{FilePath: "c.go", LineNumber: 1, Importance: "MEDIUM", CommentBody: "Real bug"},
				{FilePath: "d.go", LineNumber: 2, Importance: "LOW", CommentBody: "Held already", Verification: &types.Verification{Status: types.VerifyHold, Applied: true}},
				{FilePath: "SUMMARY", Summary: &types.SummaryBlock{Verdict: "approve"}},
			},
		},
	}
	orig := gateRunFn
	t.Cleanup(func() { gateRunFn = orig })
	gateRunFn = func(_ context.Context, _ service.AgentConfig, _ service.Spawner, in service.GradeAgentInput) (*service.GradeAgentResult, error) {
		f.seen = in.Items
		if runErr != nil {
			return &service.GradeAgentResult{CostUSD: 0.1}, runErr
		}
		res := &service.GradeAgentResult{CostUSD: 0.5}
		for _, it := range in.Items {
			if g, ok := grades[it.File]; ok {
				res.Grades = append(res.Grades, grader.Grade{ID: it.ID, Grade: g, Category: "deliberate-choice", Reason: "r"})
			}
		}
		return res, nil
	}
	return f
}

func (f *gateFixture) run() *GateReport {
	return f.p.qualityGateReview(context.Background(), f.exec, service.AgentConfig{CloneRootDir: "/tmp/clones"}, &service.ReviewResult{PRTitle: "t", PRBody: "b"}, f.review)
}

func TestGateOnDropsBadFindingsAndPostsABadCriticalAsALowNote(t *testing.T) {
	f := newGateFixture(t, gateModeOn, "alice", map[string]string{"a.go": "BAD", "b.go": "BAD", "c.go": "GOOD"}, nil)
	rep := f.run()
	if rep.Status != "applied" || rep.Dropped != 1 || rep.Demoted != 1 || rep.CostUSD != 0.5 {
		t.Fatalf("report = %+v", rep)
	}
	if len(f.seen) != 3 {
		t.Fatalf("graded %d items, want 3 (the held finding and the summary are skipped)", len(f.seen))
	}
	c := f.review.Comments
	if !c[0].Verification.Suppresses() {
		t.Error("a BAD MEDIUM still posts")
	}
	if c[1].Verification.Suppresses() || c[1].Importance != "LOW" || !c[1].Verification.GateDemoted {
		t.Errorf("BAD CRITICAL: importance %q verification %+v", c[1].Importance, c[1].Verification)
	}
	if c[2].Verification.Suppresses() || c[2].Verification.Gate != "GOOD" {
		t.Errorf("a GOOD finding was changed: %+v", c[2].Verification)
	}
}

func TestGateFailsOpenWhenTheGraderErrors(t *testing.T) {
	f := newGateFixture(t, gateModeOn, "alice", nil, errors.New("timeout"))
	rep := f.run()
	if rep.Status != "error" {
		t.Fatalf("report = %+v", rep)
	}
	for _, c := range f.review.Comments[:3] {
		if c.Verification.Suppresses() || c.Importance == "LOW" {
			t.Fatalf("a finding changed after a gate error: %+v", c)
		}
	}
}

func TestGateShadowChangesNothing(t *testing.T) {
	f := newGateFixture(t, gateModeShadow, "alice", map[string]string{"a.go": "BAD"}, nil)
	rep := f.run()
	if rep.Status != "pending" {
		t.Fatalf("report = %+v", rep)
	}
	deadline := time.Now().Add(2 * time.Second)
	for len(gateBackground) > 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if f.review.Comments[0].Verification != nil {
		t.Fatalf("shadow mode changed a finding: %+v", f.review.Comments[0].Verification)
	}
}

func TestGateSkipsOffDashboardOnlyAndOverBudgetReviews(t *testing.T) {
	if rep := newGateFixture(t, "off", "alice", nil, nil).run(); rep != nil {
		t.Fatalf("off returned %+v", rep)
	}
	if rep := newGateFixture(t, gateModeOn, "bob", nil, nil).run(); rep.Skip != "not_publish_bound" {
		t.Fatalf("dashboard-only review: %+v", rep)
	}
	f := newGateFixture(t, gateModeOn, "alice", nil, nil)
	f.p.cfg.QualityGateBudgetUSD = 1
	gateSpent(time.Now().UTC().Format("2006-01-02"), 5)
	t.Cleanup(func() { gateSpendDay = "" })
	if rep := f.run(); rep.Skip != "over_budget" {
		t.Fatalf("over budget: %+v", rep)
	}
}

func TestGateOnGradesADashboardOnlyReviewWhenDashboardRunsAreVerified(t *testing.T) {
	f := newGateFixture(t, gateModeOn, "bob", map[string]string{"a.go": "BAD", "c.go": "GOOD"}, nil)
	f.p.cfg.VerifyDashboardRuns = true
	rep := f.run()
	if rep.Status != "applied" || rep.Dropped != 1 || !f.review.Comments[0].Verification.GateDrops() {
		t.Fatalf("report=%+v finding=%+v", rep, f.review.Comments[0].Verification)
	}
}

func TestGateShadowStillSkipsDashboardOnlyReviewsWhenDashboardRunsAreVerified(t *testing.T) {
	f := newGateFixture(t, gateModeShadow, "bob", map[string]string{"a.go": "BAD"}, nil)
	f.p.cfg.VerifyDashboardRuns = true
	if rep := f.run(); rep.Skip != "not_publish_bound" || f.seen != nil {
		t.Fatalf("report=%+v graded=%d", rep, len(f.seen))
	}
}

func TestGatedDashboardOnlyReviewsStopBeforeTheWholeBudget(t *testing.T) {
	day := time.Now().UTC().Format("2006-01-02")
	gateSpendDay = ""
	gateSpent(day, 0.8)
	t.Cleanup(func() { gateSpendDay = "" })
	dashboard := newGateFixture(t, gateModeOn, "bob", map[string]string{"c.go": "GOOD"}, nil)
	dashboard.p.cfg.VerifyDashboardRuns = true
	dashboard.p.cfg.QualityGateBudgetUSD = 1
	if rep := dashboard.run(); rep.Skip != "over_budget" {
		t.Fatalf("dashboard-only report = %+v", rep)
	}
	bound := newGateFixture(t, gateModeOn, "alice", map[string]string{"c.go": "GOOD"}, nil)
	bound.p.cfg.QualityGateBudgetUSD = 1
	if rep := bound.run(); rep.Status != "applied" {
		t.Fatalf("publish-bound review was starved: %+v", rep)
	}
}

func TestGatePriorsMarksLedgerRowsPostedAndLabelsSettledPoints(t *testing.T) {
	priors := []service.PriorFinding{
		{ID: "a.go:1:abc", State: "contested", File: "a.go", LineFrom: 10, LineTo: 19, Headline: "Old rows win", Verdicts: []string{"author: intentional"}},
		{ID: "b.go:0:def", SettledOnPR: 41, File: "b.go", Headline: "Cache key ignores locale", Reason: "won't fix"},
	}
	got, posted := gatePriors(priors)

	if !posted["a.go:1:abc"] || posted["b.go:0:def"] {
		t.Fatalf("posted = %v, want only the ledger row", posted)
	}
	if got[0].Lines != "10-19" || got[0].State != "contested" {
		t.Fatalf("ledger prior = %+v", got[0])
	}
	if got[1].State != "settled on #41" || got[1].Lines != "" || len(got[1].Verdicts) != 1 || got[1].Verdicts[0] != "author: won't fix" {
		t.Fatalf("settled prior = %+v", got[1])
	}
}

func TestGateReasonNamesBatchIDsByLocation(t *testing.T) {
	items := []grader.Item{{ID: "F1", File: "a.go", Line: 12}, {ID: "F2", File: "b.go"}}
	want := "Duplicate of a.go:12; b.go covers it, F3 and F12 do not, nor does RFC1."
	if got := gateReason("Duplicate of F1; F2 covers it, F3 and F12 do not, nor does RFC1.", items); got != want {
		t.Fatalf("gateReason = %q, want %q", got, want)
	}
}

func overstatedGateFixture(t *testing.T) *gateFixture {
	t.Helper()
	f := newGateFixture(t, gateModeOn, "alice", nil, nil)
	gateRunFn = func(_ context.Context, _ service.AgentConfig, _ service.Spawner, in service.GradeAgentInput) (*service.GradeAgentResult, error) {
		res := &service.GradeAgentResult{}
		for _, it := range in.Items {
			category := "overstated-severity"
			if it.File == "c.go" {
				category = "marginal-value"
			}
			res.Grades = append(res.Grades, grader.Grade{ID: it.ID, Grade: grader.GradeOK, Category: category, Reason: "r"})
		}
		return res, nil
	}
	return f
}

func TestGateLowersAFindingItCallsOverstatedOneStep(t *testing.T) {
	t.Setenv(GateSeverityAdjustEnv, "on")
	f := overstatedGateFixture(t)
	rep := f.run()
	if rep.Lowered != 2 || rep.Dropped != 0 || rep.Demoted != 0 {
		t.Fatalf("report = %+v", rep)
	}
	c := f.review.Comments
	for i, want := range []struct{ importance, from string }{{"LOW", "MEDIUM"}, {"MEDIUM", "CRITICAL"}, {"MEDIUM", ""}} {
		if c[i].Importance != want.importance || c[i].Verification.GateLoweredFrom != want.from || c[i].Verification.Suppresses() {
			t.Errorf("%s: importance %q lowered from %q, want %q from %q", c[i].FilePath, c[i].Importance, c[i].Verification.GateLoweredFrom, want.importance, want.from)
		}
	}
}

func TestGateKeepsSeverityWhenAdjustingIsOff(t *testing.T) {
	f := overstatedGateFixture(t)
	rep := f.run()
	if rep.Lowered != 0 {
		t.Fatalf("report = %+v", rep)
	}
	for _, c := range f.review.Comments[:3] {
		if c.Verification.GateLoweredFrom != "" {
			t.Errorf("%s lowered with the toggle off", c.FilePath)
		}
	}
	if f.review.Comments[1].Importance != "CRITICAL" {
		t.Errorf("CRITICAL became %q", f.review.Comments[1].Importance)
	}
}

func TestGateRetriesOnceAfterAGraderError(t *testing.T) {
	f := newGateFixture(t, gateModeOn, "alice", map[string]string{"a.go": "BAD"}, nil)
	grade := gateRunFn
	calls := 0
	gateRunFn = func(ctx context.Context, cfg service.AgentConfig, s service.Spawner, in service.GradeAgentInput) (*service.GradeAgentResult, error) {
		calls++
		if calls == 1 {
			return &service.GradeAgentResult{CostUSD: 0.1}, errors.New("read stdout: file already closed")
		}
		return grade(ctx, cfg, s, in)
	}
	rep := f.run()
	if calls != 2 || rep.Status != "applied" || !rep.Retried || rep.Dropped != 1 || rep.CostUSD != 0.6 {
		t.Fatalf("calls = %d, report = %+v", calls, rep)
	}
}

func TestGateRecordsStageAttemptsIncludingRetryAndProfileStats(t *testing.T) {
	f := newGateFixture(t, gateModeOn, "alice", map[string]string{"a.go": "BAD"}, nil)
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

	grade := gateRunFn
	calls := 0
	gateRunFn = func(ctx context.Context, cfg service.AgentConfig, s service.Spawner, in service.GradeAgentInput) (*service.GradeAgentResult, error) {
		calls++
		if calls == 1 {
			return &service.GradeAgentResult{Model: "judge", CostUSD: 0.10, DurationMS: 100}, errors.New("stream closed")
		}
		return grade(ctx, cfg, s, in)
	}

	rep := f.run()
	if rep.Status != "applied" || !rep.Retried {
		t.Fatalf("report = %+v", rep)
	}

	attempts, err := mockDB.ListReviewStageAttempts("run1")
	if err != nil {
		t.Fatal(err)
	}
	if len(attempts) != 2 {
		t.Fatalf("got %d attempts, want 2: %+v", len(attempts), attempts)
	}
	if attempts[0].Stage != "quality_gate" || attempts[0].AttemptNumber != 1 || attempts[0].Status != "failed" || math.Abs(attempts[0].CostUSD-0.10) > 1e-9 {
		t.Fatalf("attempt 1 = %+v", attempts[0])
	}
	if attempts[1].Stage != "quality_gate" || attempts[1].AttemptNumber != 2 || attempts[1].Status != "completed" || math.Abs(attempts[1].CostUSD-0.50) > 1e-9 {
		t.Fatalf("attempt 2 = %+v", attempts[1])
	}
	models := f.exec.providerModelUses()
	if len(models) != 1 || models[0].Stage != "quality_gate" || math.Abs(models[0].CostUSD-0.60) > 1e-9 {
		t.Fatalf("providerModelUses = %+v", models)
	}
}

func TestGateShadowUpdatesRunModelsAfterCompletion(t *testing.T) {
	f := newGateFixture(t, gateModeShadow, "alice", map[string]string{"a.go": "BAD"}, nil)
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

	done := make(chan struct{})
	grade := gateRunFn
	gateRunFn = func(ctx context.Context, cfg service.AgentConfig, s service.Spawner, in service.GradeAgentInput) (*service.GradeAgentResult, error) {
		defer close(done)
		return grade(ctx, cfg, s, in)
	}

	rep := f.run()
	if rep.Status != "pending" {
		t.Fatalf("report = %+v", rep)
	}
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("shadow gate did not finish")
	}
	deadline := time.Now().Add(2 * time.Second)
	for len(gateBackground) > 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}

	attempts, err := mockDB.ListReviewStageAttempts("run1")
	if err != nil {
		t.Fatal(err)
	}
	if len(attempts) != 1 || attempts[0].Stage != "quality_gate" || math.Abs(attempts[0].CostUSD-0.50) > 1e-9 {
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
	if len(runModels) != 2 || runModels[0].Stage != "agent" || runModels[1].Stage != "quality_gate" || math.Abs(runModels[0].CostUSD+runModels[1].CostUSD-0.60) > 1e-9 {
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
	if len(prInfo.Models) != 2 || prInfo.Models[1].Stage != "quality_gate" || math.Abs(prInfo.Models[0].CostUSD+prInfo.Models[1].CostUSD-0.60) > 1e-9 {
		t.Fatalf("pr models = %+v", prInfo.Models)
	}
}

func TestGateShadowSkipsStaleExecutionAttempt(t *testing.T) {
	f := newGateFixture(t, gateModeShadow, "alice", map[string]string{"a.go": "BAD"}, nil)
	f.exec.Job.PR.Owner, f.exec.Job.PR.Repo = "acme", "example"
	now := time.Now().UTC()
	completedAt := now
	mockDB := f.p.db.(*MockDatabase)
	baseModels := `[{"stage":"agent","provider":"openrouter","requested_model":"m2","cost_usd":0.15},{"stage":"quality_gate","provider":"anthropic","requested_model":"judge-v2","cost_usd":0.40}]`
	if err := mockDB.CreateReviewRun(&db.ReviewRun{
		RunID: "run1", RepoOwner: "acme", RepoName: "example", PRNumber: 7, CommitSHA: "abcdef1234567890",
		TriggerSource: "poller", Profile: runconfig.ProfileLite, Status: db.ReviewRunStatusCompleted,
		RequestedConfigJSON: "{}", EffectiveConfigJSON: "{}", ConfigSourcesJSON: "{}",
		ActualModelsJSON: baseModels,
		ExecutionAttempt: 2, AcceptedAt: now, QueuedAt: now, CompletedAt: &completedAt,
	}); err != nil {
		t.Fatal(err)
	}
	basePRJSON := `{"run_id":"run1","models":` + baseModels + `}`
	if err := mockDB.UpsertPR(&db.PR{
		RepoOwner: "acme", RepoName: "example", PRNumber: 7, Title: "t", Author: "alice", Status: "completed",
		ReviewRunID: "run1", ReviewRunJSON: basePRJSON,
	}); err != nil {
		t.Fatal(err)
	}
	f.exec.ExecutionAttempt = 1

	done := make(chan struct{})
	grade := gateRunFn
	gateRunFn = func(ctx context.Context, cfg service.AgentConfig, s service.Spawner, in service.GradeAgentInput) (*service.GradeAgentResult, error) {
		defer close(done)
		return grade(ctx, cfg, s, in)
	}

	rep := f.run()
	if rep.Status != "pending" {
		t.Fatalf("report = %+v", rep)
	}
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("shadow gate did not finish")
	}
	deadline := time.Now().Add(2 * time.Second)
	for len(gateBackground) > 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}

	run, err := mockDB.GetReviewRun("run1")
	if err != nil {
		t.Fatal(err)
	}
	if run.ActualModelsJSON != baseModels {
		t.Fatalf("stale execution attempt overwrote ActualModelsJSON: got %s, want %s", run.ActualModelsJSON, baseModels)
	}
	pr, err := mockDB.GetPR("acme", "example", 7)
	if err != nil {
		t.Fatal(err)
	}
	if pr.ReviewRunJSON != basePRJSON {
		t.Fatalf("stale execution attempt overwrote PR.ReviewRunJSON: got %s, want %s", pr.ReviewRunJSON, basePRJSON)
	}
}

func TestGateFoldsAwayAFirstPassFindingItCallsADuplicate(t *testing.T) {
	f := newGateFixture(t, gateModeOn, "alice", nil, nil)
	f.review.Comments = []types.LineComment{
		{FilePath: "a.go", LineNumber: 3, Importance: "MEDIUM", CommentBody: "First-pass repeat", Provenance: payload.ProvenanceCheckedFirstPass},
		{FilePath: "b.go", LineNumber: 4, Importance: "MEDIUM", CommentBody: "Finder repeat"},
		{FilePath: "c.go", LineNumber: 5, Importance: "MEDIUM", CommentBody: "First-pass speculation", Provenance: payload.ProvenanceCheckedFirstPass},
		{FilePath: "d.go", LineNumber: 6, Importance: "MEDIUM", CommentBody: "The point the others repeat"},
	}
	gateRunFn = func(_ context.Context, _ service.AgentConfig, _ service.Spawner, in service.GradeAgentInput) (*service.GradeAgentResult, error) {
		kept := in.Items[3].ID
		return &service.GradeAgentResult{Grades: []grader.Grade{
			{ID: in.Items[0].ID, Grade: "BAD", Category: "duplicate", DuplicateOf: kept, Reason: "r"},
			{ID: in.Items[1].ID, Grade: "BAD", Category: "duplicate", DuplicateOf: kept, Reason: "r"},
			{ID: in.Items[2].ID, Grade: "BAD", Category: "speculative", Reason: "r"},
			{ID: kept, Grade: "GOOD", Category: "real-defect", Reason: "r"},
		}}, nil
	}
	f.run()
	c := f.review.Comments
	if !c[0].Inactive || c[0].State != service.StateMerged {
		t.Errorf("first-pass duplicate stays listed: inactive=%v state=%q", c[0].Inactive, c[0].State)
	}
	if c[1].Inactive || c[2].Inactive || c[3].Inactive {
		t.Errorf("only a first-pass duplicate is folded away: finder=%v speculative=%v kept=%v", c[1].Inactive, c[2].Inactive, c[3].Inactive)
	}
}
