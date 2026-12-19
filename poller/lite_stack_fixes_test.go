package poller

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"pr-review-server/pkg/reviewer/ensemble"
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
