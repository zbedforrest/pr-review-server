package poller

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"pr-review-server/github"
	"pr-review-server/pkg/grader"
	"pr-review-server/pkg/reviewer/ensemble"
	"pr-review-server/pkg/reviewer/html"
	"pr-review-server/pkg/reviewer/llm"
	"pr-review-server/pkg/reviewer/payload"
	"pr-review-server/pkg/reviewer/runconfig"
	"pr-review-server/pkg/reviewer/service"
	"pr-review-server/pkg/reviewer/types"
)

func finishedFirstPassHandle(claims ...types.LineComment) *liteFirstPassHandle {
	h := &liteFirstPassHandle{cancel: func() {}, done: make(chan liteFirstPassSamplesOutcome, 1)}
	h.done <- liteFirstPassSamplesOutcome{samples: [][]types.LineComment{claims}, succeeded: 1, rawClaims: len(claims)}
	return h
}

func stubFirstPassChecker(t *testing.T, decisions ...service.FirstPassCheckDecision) *service.FirstPassCheckInput {
	t.Helper()
	orig := runFirstPassCheckFn
	t.Cleanup(func() { runFirstPassCheckFn = orig })
	seen := &service.FirstPassCheckInput{}
	runFirstPassCheckFn = func(_ context.Context, _ service.AgentConfig, _ service.Spawner, in service.FirstPassCheckInput) (*service.FirstPassCheckResult, error) {
		*seen = in
		return &service.FirstPassCheckResult{Decisions: decisions}, nil
	}
	return seen
}

func finishFirstPassForTest(t *testing.T, merge *ensemble.MergeResult, claims ...types.LineComment) *LiteFirstPassReport {
	t.Helper()
	cfg := testConfig()
	cfg.LiteFirstPass = true
	p := &Poller{cfg: cfg}
	rep, _ := p.finishLiteFirstPass(context.Background(), nil, finishedFirstPassHandle(claims...), service.AgentConfig{}, t.TempDir(),
		"acme", "example", "main", 7, "abc1234", "", merge)
	require.NotNil(t, rep)
	require.Equal(t, "completed", rep.CheckStatus, rep.CheckError)
	return rep
}

func TestLiteFirstPassFindingRecomputesTheVerdict(t *testing.T) {
	claim := types.LineComment{FilePath: "b.go", LineNumber: 3, CommentBody: "B returns the wrong constant"}
	accept := func(severity string) service.FirstPassCheckDecision {
		return service.FirstPassCheckDecision{ID: "FP-1", ClaimCorrect: "yes", ReachableToday: "yes", Severity: severity, Kind: "production_behavior", Impact: "B returns the wrong value."}
	}

	t.Run("approve becomes approve with suggestions", func(t *testing.T) {
		stubFirstPassChecker(t, accept("medium"))
		merge := &ensemble.MergeResult{}
		merge.Summary = &types.SummaryBlock{Verdict: "approve", Upshot: "Nothing to fix.", Notes: "kept"}
		rep := finishFirstPassForTest(t, merge, claim)
		assert.Equal(t, 1, rep.Added)
		assert.Equal(t, "approve_suggestions", merge.Summary.Verdict)
		assert.Empty(t, merge.Summary.Upshot)
		assert.Equal(t, "kept", merge.Summary.Notes)
	})

	t.Run("a critical asks for changes", func(t *testing.T) {
		stubFirstPassChecker(t, accept("critical"))
		merge := &ensemble.MergeResult{}
		merge.Findings = []types.LineComment{{ID: "E-1", FilePath: "a.go", LineNumber: 9, Importance: "LOW", CommentBody: "unrelated naming point"}}
		merge.Support = []int{1}
		merge.Summary = &types.SummaryBlock{Verdict: "approve_suggestions", Upshot: "One small point."}
		finishFirstPassForTest(t, merge, claim)
		assert.Equal(t, "request_changes", merge.Summary.Verdict)
		assert.Equal(t, "One small point.", merge.Summary.Upshot)
	})

	t.Run("an unchanged verdict keeps the summary", func(t *testing.T) {
		stubFirstPassChecker(t, accept("low"))
		merge := &ensemble.MergeResult{}
		merge.Findings = []types.LineComment{{ID: "E-1", FilePath: "a.go", LineNumber: 9, Importance: "MEDIUM", CommentBody: "unrelated naming point"}}
		merge.Support = []int{1}
		summary := &types.SummaryBlock{Verdict: "approve_suggestions", Upshot: "One point."}
		merge.Summary = summary
		finishFirstPassForTest(t, merge, claim)
		assert.Same(t, summary, merge.Summary)
	})
}

func TestLiteFirstPassCheckerNamesTheTwinOfARewordedClaim(t *testing.T) {
	finder := types.LineComment{ID: "E-1", FilePath: "a.go", LineNumber: 12, Importance: "MEDIUM", Support: 1,
		CommentBody: "Handle dereferences x before the nil guard, so a missing header panics the request."}
	other := types.LineComment{ID: "E-2", FilePath: "b.go", LineNumber: 4, Importance: "LOW", Support: 1, CommentBody: "Retry loop never backs off."}
	reworded := types.LineComment{FilePath: "a.go", LineNumber: 12, CommentBody: "A crash happens whenever callers omit the optional argument."}
	newMerge := func() *ensemble.MergeResult {
		merge := &ensemble.MergeResult{}
		merge.Findings = []types.LineComment{finder, other}
		merge.Support = []int{1, 1}
		merge.Summary = &types.SummaryBlock{Verdict: "approve_suggestions"}
		return merge
	}
	require.False(t, service.NearDuplicate(finder, reworded))
	decision := func(correct, twin string) service.FirstPassCheckDecision {
		return service.FirstPassCheckDecision{ID: "FP-1", ClaimCorrect: correct, ReachableToday: "yes", Severity: "medium", Kind: "production_behavior",
			DuplicateOfFinding: twin, Impact: "The request panics."}
	}

	t.Run("a named twin adds support and no finding", func(t *testing.T) {
		seen := stubFirstPassChecker(t, decision("yes", "E-1"))
		merge := newMerge()
		rep := finishFirstPassForTest(t, merge, reworded)
		assert.Equal(t, []service.FirstPassReportedFinding{
			{ID: "E-1", File: "a.go", Line: 12, Headline: "Handle dereferences x before the nil guard, so a missing header panics the request."},
			{ID: "E-2", File: "b.go", Line: 4, Headline: "Retry loop never backs off."},
		}, seen.Reported)
		assert.Equal(t, 1, rep.Twins)
		assert.Equal(t, 0, rep.Added)
		require.Len(t, merge.Findings, 2)
		assert.Equal(t, 2, merge.Findings[0].Support)
		assert.Equal(t, []int{2, 1}, merge.Support)
	})

	t.Run("a rejected claim adds no support", func(t *testing.T) {
		stubFirstPassChecker(t, decision("no", "E-1"))
		merge := newMerge()
		rep := finishFirstPassForTest(t, merge, reworded)
		assert.Equal(t, 0, rep.Twins)
		assert.Equal(t, 0, rep.Added)
		assert.Equal(t, []int{1, 1}, merge.Support)
	})

	t.Run("an id from another file or an unknown id is ignored", func(t *testing.T) {
		for _, id := range []string{"E-2", "E-9"} {
			stubFirstPassChecker(t, decision("yes", id))
			merge := newMerge()
			rep := finishFirstPassForTest(t, merge, reworded)
			assert.Equal(t, 0, rep.Twins, id)
			assert.Equal(t, 1, rep.Added, id)
			assert.Equal(t, []int{1, 1, 1}, merge.Support, id)
		}
	})

	t.Run("no answer falls back to the near duplicate match", func(t *testing.T) {
		stubFirstPassChecker(t, decision("yes", ""))
		merge := newMerge()
		near := types.LineComment{FilePath: "a.go", LineNumber: 13, CommentBody: "Handle dereferences x before the nil guard and panics the request."}
		require.True(t, service.NearDuplicate(finder, near))
		rep := finishFirstPassForTest(t, merge, near)
		assert.Equal(t, 1, rep.Twins)
		assert.Equal(t, []int{2, 1}, merge.Support)
	})
}

func TestGateFoldPointsAtTheSurvivorAddsSupportAndKeepsAHigherSeverity(t *testing.T) {
	f := newGateFixture(t, gateModeOn, "alice", nil, nil)
	f.review.Comments = []types.LineComment{
		{ID: "FP-1", FilePath: "a.go", LineNumber: 3, Importance: "MEDIUM", CommentBody: "First-pass repeat of the finder point", Provenance: payload.ProvenanceCheckedFirstPass, Support: 1},
		{ID: "E-1", FilePath: "a.go", LineNumber: 4, Importance: "MEDIUM", CommentBody: "The finder point", Support: 1},
		{ID: "FP-2", FilePath: "b.go", LineNumber: 5, Importance: "MEDIUM", CommentBody: "First-pass repeat of a low note", Provenance: payload.ProvenanceCheckedFirstPass, Support: 1},
		{FilePath: "b.go", LineNumber: 6, Importance: "LOW", CommentBody: "The low note", Support: 1},
		{ID: "FP-3", FilePath: "c.go", LineNumber: 7, Importance: "LOW", CommentBody: "First-pass repeat of an earlier round", Provenance: payload.ProvenanceCheckedFirstPass, Support: 1},
		{ID: "FP-4", FilePath: "d.go", LineNumber: 8, Importance: "LOW", CommentBody: "First-pass repeat of the unlabelled note", Provenance: payload.ProvenanceCheckedFirstPass, Support: 1},
		{ID: "FP-5", FilePath: "a.go", LineNumber: 5, Importance: "LOW", CommentBody: "Second first-pass repeat of the finder point", Provenance: payload.ProvenanceCheckedFirstPass, Support: 1},
	}
	gateRunFn = func(_ context.Context, _ service.AgentConfig, _ service.Spawner, in service.GradeAgentInput) (*service.GradeAgentResult, error) {
		dup := func(k int, of string) grader.Grade {
			return grader.Grade{ID: in.Items[k].ID, Grade: "BAD", Category: "duplicate", DuplicateOf: of, Reason: "r"}
		}
		return &service.GradeAgentResult{Grades: []grader.Grade{
			dup(0, in.Items[1].ID),
			{ID: in.Items[1].ID, Grade: "GOOD", Category: "real-defect", Reason: "r"},
			dup(2, in.Items[3].ID),
			{ID: in.Items[3].ID, Grade: "OK", Category: "marginal-value", Reason: "r"},
			dup(4, grader.DuplicateOfPrior),
			dup(5, in.Items[3].ID),
			dup(6, in.Items[1].ID),
		}}, nil
	}
	rep := f.run()
	c := f.review.Comments

	assert.True(t, c[0].Inactive)
	assert.Equal(t, service.StateMerged, c[0].State)
	assert.Equal(t, "E-1", c[0].MergedInto)
	assert.True(t, c[6].Inactive)
	assert.Equal(t, "E-1", c[6].MergedInto)
	assert.Equal(t, 2, c[1].Support)

	assert.False(t, c[2].Inactive)
	assert.Empty(t, c[2].State)
	assert.Empty(t, c[2].MergedInto)
	assert.Equal(t, "BAD", c[2].Verification.Gate)

	assert.True(t, c[4].Inactive)
	assert.Empty(t, c[4].MergedInto)

	assert.True(t, c[5].Inactive)
	assert.Equal(t, "b.go:6", c[5].MergedInto)
	assert.Equal(t, 2, c[3].Support)

	assert.Equal(t, 4, rep.Folded)
	assert.Equal(t, 5, rep.Grades["BAD"])
	stages := reportStages(&EnsembleReport{Gate: rep}, nil, "", stageModels{Gate: "grader"})
	assert.Equal(t, "1 good, 1 ok, 1 bad, 4 folded as duplicates", stages[len(stages)-1].Detail)
}

func TestGateDetailCountsFoldedDuplicatesApartFromBad(t *testing.T) {
	assert.Equal(t, "2 good, 1 folded as a duplicate", gateDetail(&GateReport{Status: "applied", Grades: map[string]int{"GOOD": 2, "BAD": 1}, Folded: 1}))
	assert.Equal(t, "2 folded as duplicates", gateDetail(&GateReport{Status: "applied", Grades: map[string]int{"BAD": 2}, Folded: 2}))
	assert.Equal(t, "1 good, 1 bad", gateDetail(&GateReport{Status: "applied", Grades: map[string]int{"GOOD": 1, "BAD": 1}}))
}

func TestReportHeaderAndGateRowAgreeOnBadAfterAFold(t *testing.T) {
	bad := &types.Verification{Status: types.VerifySkipped, Gate: "BAD", GateCategory: "duplicate", GateReason: "r", GateApplied: true}
	good := &types.Verification{Status: types.VerifySkipped, Gate: "GOOD", GateApplied: true}
	comments := []types.LineComment{
		{ID: "E-1", FilePath: "a.go", LineNumber: 4, Importance: "MEDIUM", CommentBody: "The finder point", Verification: good},
		{ID: "FP-1", FilePath: "a.go", LineNumber: 3, Importance: "MEDIUM", CommentBody: "First-pass repeat", Provenance: payload.ProvenanceCheckedFirstPass,
			Verification: bad, State: service.StateMerged, Inactive: true, MergedInto: "E-1", MergeBasis: "quality_gate"},
		{FilePath: "SUMMARY", Summary: &types.SummaryBlock{Verdict: "approve_suggestions"}},
	}
	gate := &GateReport{Mode: gateModeOn, Status: "applied", Grades: map[string]int{"GOOD": 1, "BAD": 1}, Folded: 1}
	stages := reportStages(&EnsembleReport{Gate: gate}, nil, "", stageModels{})
	page, err := html.GenerateReportFrom(html.ReportInput{Comments: comments, PRNumber: 7, CommitSHA: "abc1234", Stages: stages})
	require.NoError(t, err)
	assert.Contains(t, page, "1 graded good")
	assert.NotContains(t, page, "graded bad")
	assert.NotContains(t, page, "1 bad")
	assert.Contains(t, page, "1 good, 1 folded as a duplicate")
}

func TestAgentStageEntryLogNamesTheLiteFirstPassWhenItRuns(t *testing.T) {
	lite := runconfig.Effective{Profile: runconfig.ProfileLite, Ensemble: &runconfig.Ensemble{Runs: 3}}
	classic := runconfig.Effective{Profile: runconfig.ProfileLiteClassic}
	full := runconfig.Effective{Profile: runconfig.ProfileFull, FirstPass: runconfig.FirstPass{Enabled: true, Samples: 1}}

	assert.Equal(t, "[REVIEWER] PR 7: lite profile, entering agent stage with the Lite first pass beside it", agentStageEntryLog(7, lite, true, 0))
	assert.Equal(t, "[REVIEWER] PR 7: lite profile, entering agent stage without a first pass", agentStageEntryLog(7, lite, false, 0))
	assert.Equal(t, "[REVIEWER] PR 7: lite_classic profile, entering agent stage without a first pass", agentStageEntryLog(7, classic, true, 0))
	assert.Equal(t, "[REVIEWER] PR 7: first pass done (comments=4), entering agent stage", agentStageEntryLog(7, full, true, 4))
}

func TestLiteEffectiveConfigRecordsTheLiteFirstPassOnlyWhenItIsOn(t *testing.T) {
	f := liteAutoReviewFixture(t)
	f.p.cfg.OpenRouterAPIKey = "configured"
	pr := github.PullRequest{Owner: "acme", Repo: "example", Number: 7, CommitSHA: "0123456789abcdef0123456789abcdef01234567"}
	lite := runconfig.ProfileLite
	prepare := func(requested runconfig.Overrides) (ReviewJob, error) {
		return f.p.PrepareReviewJob(pr, requested, true, "api_v1", nil)
	}

	off, err := prepare(runconfig.Overrides{Profile: &lite})
	require.NoError(t, err)
	require.NotNil(t, off.Config.Effective.Ensemble)
	assert.Nil(t, off.Config.Effective.Ensemble.FirstPass)
	offJSON, err := json.Marshal(off.Config.Effective)
	require.NoError(t, err)
	assert.Equal(t, 1, strings.Count(string(offJSON), `"first_pass"`))

	defaults, _, err := f.p.ReviewConfigDefaultsAndPolicy()
	require.NoError(t, err)
	f.p.cfg.LiteFirstPass = true
	f.p.cfg.LiteFirstPassSamples = 3
	on, err := prepare(runconfig.Overrides{Profile: &lite})
	require.NoError(t, err)
	require.NoError(t, on.Validate())
	assert.Equal(t, &runconfig.FirstPass{Enabled: true, Samples: 3, Provider: defaults.FirstPass.Provider, Model: defaults.FirstPass.Model}, on.Config.Effective.Ensemble.FirstPass)
	assert.Equal(t, runconfig.FirstPass{}, on.Config.Effective.FirstPass)
	assert.NotEqual(t, off.Config.Hash, on.Config.Hash)

	f.p.cfg.LiteFirstPassModel = "acme/lite-first-pass"
	own, err := prepare(runconfig.Overrides{Profile: &lite})
	require.NoError(t, err)
	assert.Equal(t, "acme/lite-first-pass", own.Config.Effective.Ensemble.FirstPass.Model)

	samples := 2
	_, err = prepare(runconfig.Overrides{Profile: &lite, FirstPass: &runconfig.FirstPassOverrides{Samples: &samples}})
	require.ErrorContains(t, err, "first_pass overrides are not allowed")

	full := runconfig.ProfileFull
	fullOn, err := prepare(runconfig.Overrides{Profile: &full})
	require.NoError(t, err)
	f.p.cfg.LiteFirstPass = false
	fullOff, err := prepare(runconfig.Overrides{Profile: &full})
	require.NoError(t, err)
	assert.Equal(t, fullOff.Config.Hash, fullOn.Config.Hash)
	classic := runconfig.ProfileLiteClassic
	f.p.cfg.LiteFirstPass = true
	classicOn, err := prepare(runconfig.Overrides{Profile: &classic})
	require.NoError(t, err)
	assert.Nil(t, classicOn.Config.Effective.Ensemble)
}

func TestCancelledLiteFirstPassSampleIsRecordedAsCancelled(t *testing.T) {
	orig := newLiteFirstPassClient
	t.Cleanup(func() { newLiteFirstPassClient = orig })
	newLiteFirstPassClient = func(*Poller) (llm.IClient, service.FirstPassInfo, error) {
		return &stubFirstPassClient{fn: func(ctx context.Context, _ int, _ string) (llm.ReviewCall, error) {
			<-ctx.Done()
			return llm.ReviewCall{}, ctx.Err()
		}}, service.FirstPassInfo{Provider: "openrouter", Backend: "openrouter_api", Model: "acme/first-pass"}, nil
	}
	cfg := testConfig()
	cfg.LiteFirstPass = true
	p := &Poller{cfg: cfg}
	exec := &reviewExecution{Job: ReviewJob{RunID: "run-acme-cancel-1"}}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	out := p.runLiteFirstPassSamples(ctx, exec, "", "body", "", nil, 1)
	require.ErrorIs(t, out.err, context.Canceled)

	ev, ok := exec.providerAttempt("first_pass", 1, 1)
	require.True(t, ok)
	assert.Equal(t, "failed", ev.Status)
	assert.Equal(t, "cancelled", ev.StopReason)
	assert.Equal(t, "context_canceled", ev.ErrorCode)
	assert.Equal(t, "cancelled", spanStatusFromAttemptEvent(ev))

	ev.StopReason, ev.ErrorCode = "error", "first_pass_failed"
	assert.Equal(t, "failed", spanStatusFromAttemptEvent(ev))
}
