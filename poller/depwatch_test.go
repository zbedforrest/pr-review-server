package poller

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"pr-review-server/pkg/depwatch"
	"pr-review-server/pkg/depwatch/depwatchtest"
	"pr-review-server/pkg/reviewer/runconfig"
	"pr-review-server/pkg/reviewer/service"
	"pr-review-server/pkg/reviewer/types"
)

func TestRecordFinderCallsSkipsCancelledAndCheckoutRuns(t *testing.T) {
	w := depwatchtest.Install(t)
	runs := []EnsembleRun{
		{Status: "valid"}, {Status: "valid"}, {Status: "valid_unmerged"},
		{Status: "failed", ErrorCode: "deadline_exceeded"},
		{Status: "failed", ErrorCode: "agent_failed"},
		{Status: "parse_fallback", ErrorCode: "parse_fallback"},
		{Status: "failed", ErrorCode: "clone_failed", ErrorClass: ensembleErrorClassCheckout},
		{Status: "cancelled"},
	}
	recordFinderCalls(runs, "claude")
	if s := depwatchtest.Stats(w, depwatch.OpenRouterFinder); s.Calls != 0 {
		t.Fatalf("claude backend finders counted as openrouter: %+v", s)
	}
	recordFinderCalls(runs, service.AgentBackendOpenRouter)
	s := depwatchtest.Stats(w, depwatch.OpenRouterFinder)
	if s.Calls != 6 || s.Failures != 3 || depwatchtest.Codes(w, depwatch.OpenRouterFinder) != "agent_failed 1, deadline_exceeded 1, parse_fallback 1" {
		t.Fatalf("openrouter_finder = %+v", s)
	}
	if s := depwatchtest.Stats(w, depwatch.GitClone); s.Calls != 0 {
		t.Fatalf("the ensemble counted a checkout failure itself: %+v", s)
	}
}

func TestRunEnsembleStageCountsEachFinderWithItsErrorCode(t *testing.T) {
	w := depwatchtest.Install(t)
	origAgent, origFallback, origCheckout := runEnsembleAgent, runFallbackAgent, prepareEnsembleCheckout
	runEnsembleAgent = func(_ context.Context, cfg service.AgentConfig, _ service.Spawner, _, _, _ string, _ int, _ string, _ []types.LineComment) (*service.AgentReview, error) {
		switch cfg.Invocation {
		case 1:
			return nil, fmt.Errorf("agent: %w (8m0s)", service.ErrAgentWallClockTimeout)
		case 2:
			return nil, fmt.Errorf("agent: %w: exit status 128", service.ErrCloneFailed)
		}
		return nil, errors.New("agent: lite run executed no tool, so it read nothing beyond the prompt")
	}
	runFallbackAgent = func(_ context.Context, _ service.AgentConfig, _ service.Spawner, _, _, _ string, _ int, _ string, _ []types.LineComment) (*service.AgentReview, error) {
		return nil, errors.New("agent crashed")
	}
	prepareEnsembleCheckout = func(_ context.Context, _ service.AgentConfig, _, _, _ string, _ int, _ string) (string, func() error, error) {
		return t.TempDir(), func() error { return nil }, nil
	}
	t.Cleanup(func() {
		runEnsembleAgent, runFallbackAgent, prepareEnsembleCheckout = origAgent, origFallback, origCheckout
	})

	p := newTestPoller(NewMockGitHubClient(), NewMockDatabase())
	execution := &reviewExecution{Job: liteReviewJob(t, "run-51000000000000000000000000000077", runconfig.ProfileLite)}
	base := p.agentConfigForExecution(execution, "tok")
	if _, err := p.runEnsembleStage(context.Background(), execution, base, &service.ReviewResult{}); err == nil {
		t.Fatal("expected the fallback to fail")
	}

	s := depwatchtest.Stats(w, depwatch.OpenRouterFinder)
	launched := execution.Ensemble.Launched
	if s.Failures != s.Calls || s.Calls != launched-1 {
		t.Fatalf("openrouter_finder = %+v with %d launched, want every run but the checkout failure", s, launched)
	}
	codes := map[string]int{}
	for _, c := range s.TopCodes {
		codes[c.Code] = c.Count
	}
	if codes["deadline_exceeded"] != 1 || codes["agent_failed"] != launched-2 || codes["clone_failed"] != 0 {
		t.Fatalf("codes = %v", codes)
	}
	for _, r := range execution.Ensemble.Runs {
		if r.Status == "failed" && r.ErrorCode == "" {
			t.Fatalf("run %d has no error code: %+v", r.Invocation, r)
		}
	}
}

func TestRecordLedgerWriteCountsExhaustedRetries(t *testing.T) {
	w := depwatchtest.Install(t)
	recordLedgerWrite("stage_attempt", time.Now(), nil)
	recordLedgerWrite("stage_attempt", time.Now(), errors.New("connection refused"))
	if s := depwatchtest.Stats(w, depwatch.Postgres); s.Calls != 2 || depwatchtest.Codes(w, depwatch.Postgres) != "retries_exhausted 1" {
		t.Fatalf("postgres = %+v", s)
	}
}
