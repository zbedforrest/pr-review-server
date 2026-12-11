package poller

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"pr-review-server/pkg/reviewer/runconfig"
	"pr-review-server/pkg/reviewer/service"
	"pr-review-server/pkg/reviewer/types"
)

type fakeRun struct {
	delay     time.Duration
	err       error
	fallback  bool
	findings  []types.LineComment
	cancelled *int32
}

func withFakeRuns(t *testing.T, runs map[int]fakeRun) {
	t.Helper()
	origPrepare := prepareEnsembleCheckout
	prepareEnsembleCheckout = func(context.Context, service.AgentConfig, string, string, string, int, string) (string, func() error, error) {
		return "/shared/checkout", func() error { return nil }, nil
	}
	t.Cleanup(func() { prepareEnsembleCheckout = origPrepare })
	orig := runEnsembleAgent
	runEnsembleAgent = func(ctx context.Context, cfg service.AgentConfig, _ service.Spawner, _, _, _ string, _ int, _ string, _ []types.LineComment) (*service.AgentReview, error) {
		r := runs[cfg.Invocation]
		select {
		case <-time.After(r.delay):
		case <-ctx.Done():
			if r.cancelled != nil {
				atomic.AddInt32(r.cancelled, 1)
			}
			return nil, ctx.Err()
		}
		if r.err != nil {
			return nil, r.err
		}
		return &service.AgentReview{Comments: r.findings, ParseFallback: r.fallback, CostUSD: 0.03, RequestedModel: cfg.Model}, nil
	}
	t.Cleanup(func() { runEnsembleAgent = orig })
}

func finding(file string, line int) []types.LineComment {
	return []types.LineComment{{ID: "A-1", FilePath: file, LineNumber: line, Importance: "MEDIUM", CommentBody: "issue in " + file}}
}

func ensembleCfg() *runconfig.Ensemble {
	return &runconfig.Ensemble{Runs: 5, Quorum: 4, MinValid: 2, MinSupportCritical: 2, FallbackProfile: runconfig.ProfileLite}
}

func testPoller() *Poller {
	return &Poller{cfg: testConfig(), ensembleSlots: make(chan struct{}, 25)}
}

func TestEnsembleMergesTheFirstQuorumAndCancelsTheStraggler(t *testing.T) {
	var cancelled int32
	withFakeRuns(t, map[int]fakeRun{
		1: {delay: 10 * time.Millisecond, findings: finding("a.go", 10)},
		2: {delay: 20 * time.Millisecond, findings: finding("a.go", 12)},
		3: {delay: 30 * time.Millisecond, findings: finding("b.go", 5)},
		4: {delay: 40 * time.Millisecond, findings: finding("a.go", 11)},
		5: {delay: time.Hour, cancelled: &cancelled},
	})
	review, report, err := testPoller().runEnsembleAgents(context.Background(), ensembleCfg(), service.AgentConfig{}, "o", "r", "main", 1, "sha")
	if err != nil {
		t.Fatal(err)
	}
	if report.StopReason != "quorum" || report.Valid != 4 || report.Merged != 4 || atomic.LoadInt32(&cancelled) != 1 {
		t.Fatalf("report = %+v cancelled=%d", report, cancelled)
	}
	if len(review.Comments) != 3 || review.Comments[2].FilePath != "SUMMARY" {
		t.Fatalf("want two merged findings plus SUMMARY, got %+v", review.Comments)
	}
	if report.TotalCostUSD < 0.12 {
		t.Fatalf("cost of the merged runs not counted: %v", report.TotalCostUSD)
	}
}

func TestEnsembleRelaunchesAFastFailureOnce(t *testing.T) {
	withFakeRuns(t, map[int]fakeRun{
		1: {delay: time.Millisecond, err: errors.New("provider down")},
		2: {delay: 10 * time.Millisecond, findings: finding("a.go", 1)},
		3: {delay: 10 * time.Millisecond, findings: finding("a.go", 1)},
		4: {delay: 10 * time.Millisecond, findings: finding("a.go", 1)},
		5: {delay: 2 * time.Millisecond, err: errors.New("provider down")},
		6: {delay: 10 * time.Millisecond, findings: finding("a.go", 1)},
		7: {delay: 10 * time.Millisecond, findings: finding("a.go", 1)},
	})
	_, report, err := testPoller().runEnsembleAgents(context.Background(), ensembleCfg(), service.AgentConfig{}, "o", "r", "main", 1, "sha")
	if err != nil || report.Relaunches != 2 || report.Valid < 4 {
		t.Fatalf("err=%v report=%+v", err, report)
	}
}

func TestEnsembleReportsTooFewValidRunsForTheFallback(t *testing.T) {
	orig := ensembleRelaunchWindow
	ensembleRelaunchWindow = 10 * time.Millisecond
	t.Cleanup(func() { ensembleRelaunchWindow = orig })
	withFakeRuns(t, map[int]fakeRun{
		1: {delay: 70 * time.Millisecond, findings: finding("a.go", 1)},
		2: {delay: 70 * time.Millisecond, fallback: true},
		3: {delay: 70 * time.Millisecond, err: errors.New("timeout")},
		4: {delay: 70 * time.Millisecond, err: errors.New("timeout")},
		5: {delay: 70 * time.Millisecond, fallback: true},
	})
	_, report, err := testPoller().runEnsembleAgents(context.Background(), ensembleCfg(), service.AgentConfig{}, "o", "r", "main", 1, "sha")
	if !errors.Is(err, errEnsembleTooFewValid) || report.Valid != 1 {
		t.Fatalf("err=%v report=%+v", err, report)
	}
}

func TestEnsembleSidecarIsCompactAndAbsentWithoutAnEnsemble(t *testing.T) {
	var none *EnsembleReport
	if none.sidecar() != nil {
		t.Fatal("a run without an ensemble must add no sidecar field")
	}
	withFakeRuns(t, map[int]fakeRun{
		1: {delay: time.Millisecond, findings: finding("a.go", 1)}, 2: {delay: time.Millisecond, findings: finding("a.go", 2)},
		3: {delay: time.Millisecond, findings: finding("a.go", 3)}, 4: {delay: time.Millisecond, findings: finding("b.go", 1)},
		5: {delay: time.Hour},
	})
	_, report, err := testPoller().runEnsembleAgents(context.Background(), ensembleCfg(), service.AgentConfig{}, "o", "r", "main", 1, "sha")
	if err != nil {
		t.Fatal(err)
	}
	s, ok := report.sidecar().(ensembleSidecar)
	if !ok || s.StopReason != "quorum" || s.Merged != 4 || s.MergeMethod != "deterministic" || len(s.Support) != 2 {
		t.Fatalf("sidecar = %+v", report.sidecar())
	}
}

func TestEnsembleLabelsEveryRunAndKeepsTheirFindings(t *testing.T) {
	withFakeRuns(t, map[int]fakeRun{
		1: {delay: time.Millisecond, findings: finding("a.go", 1)}, 2: {delay: time.Millisecond, findings: finding("a.go", 2)},
		3: {delay: time.Millisecond, findings: finding("a.go", 3)}, 4: {delay: 2 * time.Millisecond, findings: finding("b.go", 1)},
		5: {delay: time.Hour},
	})
	_, report, err := testPoller().runEnsembleAgents(context.Background(), ensembleCfg(), service.AgentConfig{}, "o", "r", "main", 1, "sha")
	if err != nil {
		t.Fatal(err)
	}
	status := map[int]string{}
	for _, r := range report.Runs {
		status[r.Invocation] = r.Status
		if r.Status == "valid" && (len(r.Comments) != 1 || r.Comments[0].File == "") {
			t.Fatalf("run %d findings not kept: %+v", r.Invocation, r)
		}
	}
	if status[5] != "cancelled" || status[1] != "valid" || status[4] != "valid" {
		t.Fatalf("statuses = %v", status)
	}
}

func TestEnsembleReportsRunsEvenWhenFallingBack(t *testing.T) {
	orig := ensembleRelaunchWindow
	ensembleRelaunchWindow = time.Nanosecond
	t.Cleanup(func() { ensembleRelaunchWindow = orig })
	withFakeRuns(t, map[int]fakeRun{
		1: {delay: time.Millisecond, findings: finding("a.go", 1)}, 2: {delay: time.Millisecond, err: errors.New("boom")},
		3: {delay: time.Millisecond, err: errors.New("boom")}, 4: {delay: time.Millisecond, fallback: true}, 5: {delay: time.Millisecond, err: errors.New("boom")},
	})
	_, report, err := testPoller().runEnsembleAgents(context.Background(), ensembleCfg(), service.AgentConfig{}, "o", "r", "main", 1, "sha")
	if !errors.Is(err, errEnsembleTooFewValid) || len(report.Runs) != 5 {
		t.Fatalf("err=%v runs=%d", err, len(report.Runs))
	}
}

func TestEnsembleRunsShareOneCheckoutAndCleanItUpAfterTheDrain(t *testing.T) {
	var seen sync.Map
	var cleaned atomic.Bool
	withFakeRuns(t, map[int]fakeRun{})
	prepareEnsembleCheckout = func(context.Context, service.AgentConfig, string, string, string, int, string) (string, func() error, error) {
		return "/shared/pr-1", func() error { cleaned.Store(true); return nil }, nil
	}
	runEnsembleAgent = func(ctx context.Context, cfg service.AgentConfig, _ service.Spawner, _, _, _ string, _ int, _ string, _ []types.LineComment) (*service.AgentReview, error) {
		seen.Store(cfg.Invocation, cfg.SharedCheckout)
		if cfg.Invocation == 5 {
			<-ctx.Done()
			if cleaned.Load() {
				t.Error("the shared checkout was removed while a run was still using it")
			}
			return nil, ctx.Err()
		}
		return &service.AgentReview{Comments: finding("a.go", cfg.Invocation)}, nil
	}
	if _, _, err := testPoller().runEnsembleAgents(context.Background(), ensembleCfg(), service.AgentConfig{}, "o", "r", "main", 1, "sha"); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 5; i++ {
		if dir, _ := seen.Load(i); dir != "/shared/pr-1" {
			t.Errorf("run %d used checkout %v", i, dir)
		}
	}
	if !cleaned.Load() {
		t.Fatal("shared checkout not cleaned up")
	}
}

func TestEnsembleFallsBackToPerRunCheckoutsWhenTheSharedOneFails(t *testing.T) {
	var shared sync.Map
	withFakeRuns(t, map[int]fakeRun{})
	prepareEnsembleCheckout = func(context.Context, service.AgentConfig, string, string, string, int, string) (string, func() error, error) {
		return "", nil, errors.New("clone failed")
	}
	runEnsembleAgent = func(_ context.Context, cfg service.AgentConfig, _ service.Spawner, _, _, _ string, _ int, _ string, _ []types.LineComment) (*service.AgentReview, error) {
		shared.Store(cfg.Invocation, cfg.SharedCheckout)
		return &service.AgentReview{Comments: finding("a.go", 1)}, nil
	}
	if _, _, err := testPoller().runEnsembleAgents(context.Background(), ensembleCfg(), service.AgentConfig{}, "o", "r", "main", 1, "sha"); err != nil {
		t.Fatal(err)
	}
	shared.Range(func(k, v any) bool {
		if v != "" {
			t.Errorf("run %v was given a shared checkout after the shared prep failed", k)
		}
		return true
	})
}

func loneCriticalRuns() map[int]fakeRun {
	shared := finding("a.go", 10)
	withCritical := append(finding("a.go", 10), types.LineComment{ID: "A-2", FilePath: "c.go", LineNumber: 1, Importance: "CRITICAL", CommentBody: "only one run saw this"})
	return map[int]fakeRun{
		1: {delay: time.Millisecond, findings: withCritical},
		2: {delay: time.Millisecond, findings: shared},
		3: {delay: time.Millisecond, findings: shared},
		4: {delay: time.Millisecond, findings: shared},
		5: {delay: time.Hour},
	}
}

func mergedImportance(t *testing.T, review *service.AgentReview, file string) string {
	t.Helper()
	for _, c := range review.Comments {
		if c.FilePath == file {
			return c.Importance
		}
	}
	t.Fatalf("no merged finding on %s: %+v", file, review.Comments)
	return ""
}

func TestEnsembleDowngradesALoneRunCriticalToMedium(t *testing.T) {
	withFakeRuns(t, loneCriticalRuns())
	review, _, err := testPoller().runEnsembleAgents(context.Background(), ensembleCfg(), service.AgentConfig{}, "o", "r", "main", 1, "sha")
	if err != nil {
		t.Fatal(err)
	}
	if got := mergedImportance(t, review, "c.go"); got != "MEDIUM" {
		t.Fatalf("lone-run critical merged as %s, want MEDIUM", got)
	}
}

func TestEnsembleLiteHygieneOffKeepsALoneRunCritical(t *testing.T) {
	t.Setenv("LITE_HYGIENE", "false")
	withFakeRuns(t, loneCriticalRuns())
	review, _, err := testPoller().runEnsembleAgents(context.Background(), ensembleCfg(), service.AgentConfig{}, "o", "r", "main", 1, "sha")
	if err != nil {
		t.Fatal(err)
	}
	if got := mergedImportance(t, review, "c.go"); got != "CRITICAL" {
		t.Fatalf("with LITE_HYGIENE=false the lone-run critical merged as %s, want CRITICAL", got)
	}
}

func TestCapLoneRunCriticalsDowngradesEveryCriticalButTheSummary(t *testing.T) {
	comments := []types.LineComment{
		{FilePath: "a.go", Importance: "CRITICAL"},
		{FilePath: "b.go", Importance: "critical"},
		{FilePath: "c.go", Importance: "MEDIUM"},
		{FilePath: "SUMMARY", Importance: "CRITICAL"},
	}
	if got := capLoneRunCriticals(comments); got != 2 {
		t.Fatalf("downgraded = %d, want 2", got)
	}
	if comments[0].Importance != "MEDIUM" || comments[1].Importance != "MEDIUM" || comments[2].Importance != "MEDIUM" || comments[3].Importance != "CRITICAL" {
		t.Fatalf("importances = %q %q %q %q", comments[0].Importance, comments[1].Importance, comments[2].Importance, comments[3].Importance)
	}
}

func TestEnsembleFallbackRunsUnderTheRequestedWallClock(t *testing.T) {
	orig := ensembleRelaunchWindow
	ensembleRelaunchWindow = time.Nanosecond
	t.Cleanup(func() { ensembleRelaunchWindow = orig })
	boom := fakeRun{delay: time.Millisecond, err: errors.New("wall_clock_timeout")}
	withFakeRuns(t, map[int]fakeRun{1: boom, 2: boom, 3: boom, 4: boom, 5: boom})
	var fallback service.AgentConfig
	origFallback := runFallbackAgent
	runFallbackAgent = func(_ context.Context, cfg service.AgentConfig, _ service.Spawner, _, _, _ string, _ int, _ string, _ []types.LineComment) (*service.AgentReview, error) {
		fallback = cfg
		return &service.AgentReview{}, nil
	}
	t.Cleanup(func() { runFallbackAgent = origFallback })

	p := testPoller()
	execution := &reviewExecution{Job: requestedLiteJob(t, "run-51000000000000000000000000000016", 1, 3)}
	base := p.agentConfigForExecution(execution, "tok")
	if _, err := p.runEnsembleStage(context.Background(), execution, base, &service.ReviewResult{}); err != nil {
		t.Fatal(err)
	}
	if execution.Ensemble == nil || execution.Ensemble.Fallback != runconfig.ProfileLiteClassic {
		t.Fatalf("the run did not fall back: %+v", execution.Ensemble)
	}
	if fallback.WallClock != time.Second || fallback.CappedDiffWallClock != 0 || fallback.SizeWallClock != nil {
		t.Errorf("fallback wall clock %s (capped diff %s, sized %t), want the requested 1s alone", fallback.WallClock, fallback.CappedDiffWallClock, fallback.SizeWallClock != nil)
	}
	if fallback.MaxTurns != 3 {
		t.Errorf("fallback max turns %d, want the requested 3", fallback.MaxTurns)
	}
}

func TestRunEnsembleStageFallbackFailurePreservesFinderCause(t *testing.T) {
	cases := []struct {
		name      string
		runErr    error
		wantCode  string
		wantStage string
	}{
		{
			name:      "fallback wall clock timeout",
			runErr:    fmt.Errorf("agent: %w (8m0s)", service.ErrAgentWallClockTimeout),
			wantCode:  "fallback_timeout",
			wantStage: "fallback",
		},
		{
			name:      "fallback generic error",
			runErr:    errors.New("agent crashed"),
			wantCode:  "fallback_failed",
			wantStage: "fallback",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			origAgent := runEnsembleAgent
			origFallback := runFallbackAgent
			origCheckout := prepareEnsembleCheckout
			runEnsembleAgent = func(_ context.Context, _ service.AgentConfig, _ service.Spawner, _, _, _ string, _ int, _ string, _ []types.LineComment) (*service.AgentReview, error) {
				return nil, errors.New("finder failed")
			}
			runFallbackAgent = func(_ context.Context, _ service.AgentConfig, _ service.Spawner, _, _, _ string, _ int, _ string, _ []types.LineComment) (*service.AgentReview, error) {
				return nil, tc.runErr
			}
			prepareEnsembleCheckout = func(_ context.Context, _ service.AgentConfig, _, _, _ string, _ int, _ string) (string, func() error, error) {
				return t.TempDir(), func() error { return nil }, nil
			}
			t.Cleanup(func() {
				runEnsembleAgent = origAgent
				runFallbackAgent = origFallback
				prepareEnsembleCheckout = origCheckout
			})

			p := newTestPoller(NewMockGitHubClient(), NewMockDatabase())
			execution := &reviewExecution{Job: liteReviewJob(t, "run-51000000000000000000000000000018", runconfig.ProfileLite)}
			base := p.agentConfigForExecution(execution, "tok")
			_, err := p.runEnsembleStage(context.Background(), execution, base, &service.ReviewResult{})
			if err == nil {
				t.Fatal("expected fallback error")
			}
			code, stage := classifyReviewFailure(err, "agent")
			if code != tc.wantCode || stage != tc.wantStage {
				t.Fatalf("classifyReviewFailure(%v) = (%q, %q), want (%q, %q)", err, code, stage, tc.wantCode, tc.wantStage)
			}
		})
	}
}
