package poller

import (
	"context"
	"errors"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"pr-review-server/config"
	"pr-review-server/db"
	"pr-review-server/github"
	"pr-review-server/pkg/grader"
	"pr-review-server/pkg/publisher"
	"pr-review-server/pkg/reviewer/llm"
	"pr-review-server/pkg/reviewer/payload"
	"pr-review-server/pkg/reviewer/runconfig"
	"pr-review-server/pkg/reviewer/service"
	"pr-review-server/pkg/reviewer/types"
	"pr-review-server/pkg/reviewer/verify"
)

type stubFirstPassClient struct {
	mu    sync.Mutex
	calls int
	fn    func(ctx context.Context, callNum int, prompt string) (llm.ReviewCall, error)
}

func (c *stubFirstPassClient) GetReview(prompt string) (string, int32, int32, int32, error) {
	call, err := c.GetReviewDetailed(context.Background(), prompt)
	return call.Content, call.PromptTokens, call.CompletionTokens, call.TotalTokens, err
}

func (c *stubFirstPassClient) GetReviewStream(prompt string, _ io.Writer) (string, int32, int32, int32, error) {
	return c.GetReview(prompt)
}

func (c *stubFirstPassClient) ValidateAPIKey() error { return nil }

func (c *stubFirstPassClient) GetReviewDetailed(ctx context.Context, prompt string) (llm.ReviewCall, error) {
	c.mu.Lock()
	c.calls++
	n := c.calls
	c.mu.Unlock()
	return c.fn(ctx, n, prompt)
}

func TestLiteStackSwitchesOffByteIdenticalSidecarAndPublish(t *testing.T) {
	checkoutDir, headSHA := setupLineageCheckout(t)

	run1Comments := []types.LineComment{
		{ID: "A-1", FilePath: "a.go", LineNumber: 3, Importance: "MEDIUM", CommentBody: "Handle dereferences nil pointer x", FindingContract: validLineageContract("Handle dereferences nil pointer x")},
		{FilePath: "SUMMARY", CommentBody: "run 1 summary"},
	}
	run2Comments := []types.LineComment{
		{ID: "A-1", FilePath: "a.go", LineNumber: 3, Importance: "MEDIUM", CommentBody: "Handle dereferences nil pointer x", FindingContract: validLineageContract("Handle dereferences nil pointer x")},
		{FilePath: "SUMMARY", CommentBody: "run 2 summary"},
	}
	streams := map[int]string{
		1: makeAgentStream(t, run1Comments),
		2: makeAgentStream(t, run2Comments),
	}

	runOnce := func(t *testing.T) ([]byte, publisher.Report, []db.PublishedFinding) {
		t.Helper()
		cfg := testConfig()
		cfg.LiteFirstPass = false
		cfg.PublishSupportBar = false
		cfg.ReviewSpans = false
		cfg.OpenRouterAPIKey = ""

		database, err := db.NewGormSQLite(":memory:")
		require.NoError(t, err)
		t.Cleanup(func() { _ = database.Close() })
		require.NoError(t, database.SetSetting(SettingPublishEnabledAuthors, "alice"))

		p := &Poller{cfg: cfg, db: database, ensembleSlots: make(chan struct{}, 4)}
		pr := github.PullRequest{Owner: "acme", Repo: "example", Number: 77, CommitSHA: headSHA, Author: "alice"}
		exec := &reviewExecution{
			Job:          ReviewJob{RunID: "run-acme-off-1", PR: pr},
			RunStartedAt: time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC),
		}

		origPrep, origAgent := prepareEnsembleCheckout, runEnsembleAgent
		origFP := newLiteFirstPassClient
		t.Cleanup(func() {
			prepareEnsembleCheckout, runEnsembleAgent = origPrep, origAgent
			newLiteFirstPassClient = origFP
		})
		newLiteFirstPassClient = func(*Poller) (llm.IClient, service.FirstPassInfo, error) {
			t.Fatal("first pass must not be initialized when LITE_FIRST_PASS is off")
			return nil, service.FirstPassInfo{}, nil
		}
		prepareEnsembleCheckout = func(context.Context, service.AgentConfig, string, string, string, int, string) (string, func() error, error) {
			return checkoutDir, func() error { return nil }, nil
		}
		runEnsembleAgent = func(ctx context.Context, acfg service.AgentConfig, _ service.Spawner, owner, repo, baseRef string, number int, sha string, fp []types.LineComment) (*service.AgentReview, error) {
			return service.RunAgentReview(ctx, acfg, &lineageFakeSpawner{stream: streams[acfg.Invocation]}, owner, repo, baseRef, number, sha, fp)
		}

		baseAgentCfg := service.AgentConfig{
			CloneRootDir: t.TempDir(),
			LogsDir:      t.TempDir(),
			WallClock:    time.Minute,
			MaxTurns:     5,
			Model:        "claude-fable-5",
			Prompt:       runconfig.PromptLiteArmAV2,
			SkipGates:    true,
		}
		ensCfg := &runconfig.Ensemble{Runs: 2, Quorum: 2, MinValid: 2, MinSupportCritical: 2}
		review, rep, err := p.runEnsembleAgentsWithResult(context.Background(), exec, ensCfg, baseAgentCfg, pr.Owner, pr.Repo, "main", pr.Number, pr.CommitSHA, &service.ReviewResult{Diff: "diff --git a/a.go b/a.go\n--- a/a.go\n+++ b/a.go\n@@ -1,4 +1,5 @@\n package app\n \n+func Handle(x *int) int {\n+\treturn *x\n }\n"})
		require.NoError(t, err)
		assert.Nil(t, rep.FirstPass)

		finalMerged, _ := service.MergeFindingsWithRecords(service.FindingSet{Provenance: "agent", Comments: review.Comments})
		rr := &ReviewResult{
			Comments: finalMerged,
			ReviewRun: &payload.ReviewRunInfo{
				RunID:       exec.Job.RunID,
				HTMLPath:    "runs/acme/example/77/head/run-acme-off-1.html",
				JSONPath:    "runs/acme/example/77/head/run-acme-off-1.json",
				StartedAt:   exec.RunStartedAt,
				CompletedAt: exec.RunStartedAt.Add(time.Second),
				DurationMS:  1000,
				Models:      []payload.ModelUse{{Stage: "agent", Provider: "anthropic", RequestedModel: "claude-fable-5"}},
			},
		}
		sidecar, err := buildReviewSidecar(pr.Owner, pr.Repo, pr.Number, pr.CommitSHA, rr)
		require.NoError(t, err)
		assert.NotContains(t, string(sidecar), `"support"`)
		assert.NotContains(t, string(sidecar), `"first_pass"`)

		pl, err := payload.Decode(sidecar)
		require.NoError(t, err)
		pol := p.publishPolicy()
		assert.False(t, pol.SupportBar)
		round := p.liveRound(pr, pl, nil, map[string]string{
			"a.go": "@@ -1,4 +1,5 @@\n package app\n \n+func Handle(x *int) int {\n+\treturn *x\n }\n",
		}, nil, pol)
		pub := &publisher.Publisher{GH: &lineageStubGH{nextID: 100}, Ledger: database, Policy: pol}
		pubRep, err := pub.Publish(context.Background(), round)
		require.NoError(t, err)
		rows, err := database.GetPublishedFindingsForPR(pr.Owner, pr.Repo, pr.Number)
		require.NoError(t, err)
		return sidecar, pubRep, rows
	}

	sidecarA, pubA, rowsA := runOnce(t)
	sidecarB, pubB, rowsB := runOnce(t)
	assert.Equal(t, sidecarA, sidecarB, "switches off must produce byte-identical sidecar")
	assert.Equal(t, pubA.InlinePosted, pubB.InlinePosted)
	assert.Equal(t, pubA.Annotations, pubB.Annotations)
	assert.Equal(t, pubA.Confidence, pubB.Confidence)
	require.Len(t, rowsA, len(rowsB))
	for i := range rowsA {
		assert.Empty(t, rowsA[i].Provenance)
		assert.Equal(t, rowsA[i].Fingerprint, rowsB[i].Fingerprint)
		assert.Equal(t, rowsA[i].Line, rowsB[i].Line)
	}
}

func TestLiteFirstPassStartsConcurrentlyWithFindersAndDoesNotDelayQuorum(t *testing.T) {
	cfg := testConfig()
	cfg.LiteFirstPass = true
	cfg.LiteFirstPassSamples = 1
	p := &Poller{cfg: cfg, ensembleSlots: make(chan struct{}, 10)}

	fpStarted := make(chan struct{})
	releaseFP := make(chan struct{})
	var finderSawFPStarted atomic.Bool

	origPrep, origAgent := prepareEnsembleCheckout, runEnsembleAgent
	origFP, origCheck := newLiteFirstPassClient, runFirstPassCheckFn
	t.Cleanup(func() {
		prepareEnsembleCheckout, runEnsembleAgent = origPrep, origAgent
		newLiteFirstPassClient, runFirstPassCheckFn = origFP, origCheck
	})
	prepareEnsembleCheckout = func(context.Context, service.AgentConfig, string, string, string, int, string) (string, func() error, error) {
		return t.TempDir(), func() error { return nil }, nil
	}
	newLiteFirstPassClient = func(*Poller) (llm.IClient, service.FirstPassInfo, error) {
		return &stubFirstPassClient{
			fn: func(ctx context.Context, _ int, _ string) (llm.ReviewCall, error) {
				close(fpStarted)
				select {
				case <-releaseFP:
					return llm.ReviewCall{Content: "[]"}, nil
				case <-ctx.Done():
					return llm.ReviewCall{}, ctx.Err()
				}
			},
		}, service.FirstPassInfo{Provider: "google", Backend: "gemini_api", Model: "gemini-3.1-pro-preview"}, nil
	}
	runFirstPassCheckFn = func(context.Context, service.AgentConfig, service.Spawner, service.FirstPassCheckInput) (*service.FirstPassCheckResult, error) {
		t.Fatal("checker should not run with zero first-pass claims")
		return nil, nil
	}
	runEnsembleAgent = func(ctx context.Context, cfg service.AgentConfig, _ service.Spawner, _, _, _ string, _ int, _ string, _ []types.LineComment) (*service.AgentReview, error) {
		if cfg.Invocation == 1 {
			select {
			case <-fpStarted:
				finderSawFPStarted.Store(true)
			case <-time.After(2 * time.Second):
			}
		}
		return &service.AgentReview{Comments: finding("a.go", 10), CostUSD: 0.01, RequestedModel: cfg.Model}, nil
	}

	go func() {
		<-fpStarted
		time.Sleep(120 * time.Millisecond)
		close(releaseFP)
	}()

	ens := &runconfig.Ensemble{Runs: 2, Quorum: 2, MinValid: 2}
	_, rep, err := p.runEnsembleAgentsWithResult(context.Background(), nil, ens, service.AgentConfig{}, "acme", "example", "main", 1, "sha1", &service.ReviewResult{Diff: "diff --git a/a.go b/a.go\n--- a/a.go\n+++ b/a.go\n@@ -1 +1 @@\n+x\n"})
	require.NoError(t, err)
	assert.True(t, finderSawFPStarted.Load(), "first pass must launch concurrently with finders")
	assert.Less(t, rep.QuorumMS, int64(100), "slow first pass must not delay finder quorum")
	require.NotNil(t, rep.FirstPass)
	assert.Equal(t, "completed", rep.FirstPass.Status)
}

func TestLiteFirstPassFailureOrTimeoutDoesNotFailReview(t *testing.T) {
	cases := []struct {
		name           string
		initErr        error
		sampleFn       func(ctx context.Context, n int, prompt string) (llm.ReviewCall, error)
		checkErr       error
		wantFPStatus   string
		wantChkStatus  string
		wantStage      string
		wantStopReason string
	}{
		{
			name:           "init failure",
			initErr:        errors.New("missing api key"),
			wantFPStatus:   "failed",
			wantStage:      "first_pass",
			wantStopReason: "error",
		},
		{
			name: "sample timeout",
			sampleFn: func(ctx context.Context, _ int, _ string) (llm.ReviewCall, error) {
				<-ctx.Done()
				return llm.ReviewCall{}, ctx.Err()
			},
			wantFPStatus:   "failed",
			wantStage:      "first_pass",
			wantStopReason: "wall_clock_timeout",
		},
		{
			name: "checker failure",
			sampleFn: func(context.Context, int, string) (llm.ReviewCall, error) {
				return llm.ReviewCall{
					Content:          `[{"file_path":"a.go","line_number":10,"comment_body":"bug in Handle"}]`,
					PromptTokens:     100,
					CompletionTokens: 20,
					TotalTokens:      120,
					CostUSD:          0.01,
				}, nil
			},
			checkErr:       errors.New("checker crashed"),
			wantFPStatus:   "completed",
			wantChkStatus:  "failed",
			wantStage:      "first_pass_check",
			wantStopReason: "error",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := testConfig()
			cfg.LiteFirstPass = true
			cfg.LiteFirstPassSamples = 1
			cfg.ReviewSpans = true
			p := &Poller{cfg: cfg, ensembleSlots: make(chan struct{}, 4)}

			origPrep, origAgent := prepareEnsembleCheckout, runEnsembleAgent
			origFP, origCheck, origWall := newLiteFirstPassClient, runFirstPassCheckFn, liteFirstPassWallFn
			t.Cleanup(func() {
				prepareEnsembleCheckout, runEnsembleAgent = origPrep, origAgent
				newLiteFirstPassClient, runFirstPassCheckFn, liteFirstPassWallFn = origFP, origCheck, origWall
			})
			liteFirstPassWallFn = func(*Poller) time.Duration { return 30 * time.Millisecond }
			prepareEnsembleCheckout = func(context.Context, service.AgentConfig, string, string, string, int, string) (string, func() error, error) {
				return t.TempDir(), func() error { return nil }, nil
			}
			runEnsembleAgent = func(ctx context.Context, acfg service.AgentConfig, _ service.Spawner, _, _, _ string, _ int, _ string, _ []types.LineComment) (*service.AgentReview, error) {
				return &service.AgentReview{Comments: finding("a.go", 10), CostUSD: 0.02, RequestedModel: acfg.Model}, nil
			}
			newLiteFirstPassClient = func(*Poller) (llm.IClient, service.FirstPassInfo, error) {
				info := service.FirstPassInfo{Provider: "openrouter", Backend: "openrouter_api", Model: "openai/gpt-5.6-sol"}
				if tc.initErr != nil {
					return nil, info, tc.initErr
				}
				return &stubFirstPassClient{fn: tc.sampleFn}, info, nil
			}
			runFirstPassCheckFn = func(context.Context, service.AgentConfig, service.Spawner, service.FirstPassCheckInput) (*service.FirstPassCheckResult, error) {
				return &service.FirstPassCheckResult{CostUSD: 0.05, DurationMS: 12}, tc.checkErr
			}

			exec := &reviewExecution{
				Job:          ReviewJob{RunID: "run-acme-fp-fail", PR: github.PullRequest{Owner: "acme", Repo: "example", Number: 9, CommitSHA: "sha"}},
				RunStartedAt: time.Now().UTC(),
			}
			ens := &runconfig.Ensemble{Runs: 2, Quorum: 2, MinValid: 2}
			review, rep, err := p.runEnsembleAgentsWithResult(context.Background(), exec, ens, service.AgentConfig{WallClock: time.Second, MaxTurns: 5}, "acme", "example", "main", 9, "sha", &service.ReviewResult{Diff: "diff --git a/a.go b/a.go\n--- a/a.go\n+++ b/a.go\n@@ -1 +1 @@\n+x\n"})
			require.NoError(t, err, "first-pass failure must never fail the review")
			require.NotNil(t, review)
			require.NotNil(t, rep.FirstPass)
			assert.Equal(t, tc.wantFPStatus, rep.FirstPass.Status)
			if tc.wantChkStatus != "" {
				assert.Equal(t, tc.wantChkStatus, rep.FirstPass.CheckStatus)
			}

			ev, ok := exec.providerAttempt(tc.wantStage, 1, 1)
			require.True(t, ok, "failure must be recorded as a stage attempt")
			assert.Equal(t, "failed", ev.Status)
			assert.Equal(t, tc.wantStopReason, ev.StopReason)

			spans := exec.buildSpans(time.Now().UTC())
			foundSpan := false
			for _, sp := range spans {
				if sp.Stage == tc.wantStage {
					foundSpan = true
					assert.Equal(t, "failed", sp.Status)
					assert.Equal(t, tc.wantStopReason, sp.StopReason)
				}
			}
			assert.True(t, foundSpan, "failure must be recorded in spans")
		})
	}
}

func TestLiteFirstPassTwinAddsSupportSkipsVerifierRunsGateAndRecordsTelemetry(t *testing.T) {
	checkoutDir, headSHA := setupLineageCheckout(t)

	cfg := testConfig()
	cfg.LiteFirstPass = true
	cfg.LiteFirstPassSamples = 2
	cfg.ReviewSpans = true
	cfg.EnsembleVerify = verifyModeOn
	cfg.VerifyModel = "verify-model"
	cfg.VerifyAgentModel = "claude-opus-5-5"
	cfg.VerifyAgentWallClockSec = 60
	cfg.VerifyAgentMaxTurns = 20
	cfg.VerifyWallClockSec = 30
	cfg.VerifyMaxInputTokens = 100000
	cfg.VerifyPacketCall = true
	cfg.VerifyEscalate = false
	cfg.QualityGate = gateModeOn
	cfg.GraderModel, cfg.GraderWallClockSec, cfg.GraderMaxTurns = "grader-model", 30, 5
	cfg.OpenRouterAPIKey = ""

	database, err := db.NewGormSQLite(":memory:")
	require.NoError(t, err)
	defer database.Close()
	require.NoError(t, database.SetSetting(SettingPublishEnabledAuthors, "alice"))

	p := &Poller{cfg: cfg, db: database, ensembleSlots: make(chan struct{}, 4)}
	pr := github.PullRequest{Owner: "acme", Repo: "example", Number: 88, CommitSHA: headSHA, Author: "alice"}
	exec := &reviewExecution{
		Job:          ReviewJob{RunID: "run-acme-stack-1", PR: pr, Config: runconfig.Snapshot{Effective: runconfig.Effective{Profile: runconfig.ProfileLite, Ensemble: &runconfig.Ensemble{Runs: 2, Quorum: 2, MinValid: 2}}}},
		RunStartedAt: time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC),
	}

	run1Comments := []types.LineComment{
		{ID: "A-1", FilePath: "a.go", LineNumber: 3, Importance: "LOW", CommentBody: "Handle dereferences nil pointer x without guard", FindingContract: validLineageContract("Handle dereferences nil pointer x")},
		{FilePath: "SUMMARY", CommentBody: "run 1"},
	}
	run2Comments := []types.LineComment{
		{FilePath: "SUMMARY", CommentBody: "run 2"},
	}
	streams := map[int]string{
		1: makeAgentStream(t, run1Comments),
		2: makeAgentStream(t, run2Comments),
	}

	origPrep, origAgent := prepareEnsembleCheckout, runEnsembleAgent
	origFP, origCheck := newLiteFirstPassClient, runFirstPassCheckFn
	origGit, origComp, origGate := newVerifyGit, newVerifyCompleter, gateRunFn
	t.Cleanup(func() {
		prepareEnsembleCheckout, runEnsembleAgent = origPrep, origAgent
		newLiteFirstPassClient, runFirstPassCheckFn = origFP, origCheck
		newVerifyGit, newVerifyCompleter, gateRunFn = origGit, origComp, origGate
	})

	prepareEnsembleCheckout = func(context.Context, service.AgentConfig, string, string, string, int, string) (string, func() error, error) {
		return checkoutDir, func() error { return nil }, nil
	}
	runEnsembleAgent = func(ctx context.Context, acfg service.AgentConfig, _ service.Spawner, owner, repo, baseRef string, number int, sha string, fp []types.LineComment) (*service.AgentReview, error) {
		return service.RunAgentReview(ctx, acfg, &lineageFakeSpawner{stream: streams[acfg.Invocation]}, owner, repo, baseRef, number, sha, fp)
	}
	newLiteFirstPassClient = func(*Poller) (llm.IClient, service.FirstPassInfo, error) {
		return &stubFirstPassClient{
			fn: func(_ context.Context, n int, _ string) (llm.ReviewCall, error) {
				if n == 1 {
					return llm.ReviewCall{
						Content: `[
							{"file_path":"a.go","line_number":4,"comment_body":"Handle dereferences nil pointer x without nil guard"},
							{"file_path":"b.go","line_number":3,"comment_body":"B returns wrong constant value causing broken response"},
							{"file_path":"c.go","line_number":3,"comment_body":"C has stylistic naming preference"}
						]`,
						ServedModel:      "openai/gpt-5.6-sol",
						PromptTokens:     400,
						CompletionTokens: 90,
						TotalTokens:      490,
						CostUSD:          0.04,
					}, nil
				}
				return llm.ReviewCall{
					Content: `[
						{"file_path":"a.go","line_number":4,"comment_body":"Handle dereferences nil pointer x without nil guard"}
					]`,
					ServedModel:      "openai/gpt-5.6-sol",
					PromptTokens:     400,
					CompletionTokens: 40,
					TotalTokens:      440,
					CostUSD:          0.03,
				}, nil
			},
		}, service.FirstPassInfo{Provider: "openrouter", Backend: "openrouter_api", Model: "openai/gpt-5.6-sol"}, nil
	}

	var checkerModel, checkerDir, checkerPrompt string
	var checkerClaims int
	runFirstPassCheckFn = func(_ context.Context, acfg service.AgentConfig, _ service.Spawner, in service.FirstPassCheckInput) (*service.FirstPassCheckResult, error) {
		checkerModel = acfg.Model
		checkerDir = in.WorkDir
		checkerClaims = len(in.Claims)
		files := map[string]bool{}
		for _, c := range in.Claims {
			files[c.Comment.FilePath] = true
		}
		checkerPrompt = service.BuildFirstPassCheckPrompt(in.Claims, service.FilterDiffForFiles(in.Diff, files))
		return &service.FirstPassCheckResult{
			RequestedModel: acfg.Model,
			ServedModel:    "claude-opus-5-5",
			AssistantTurns: 3,
			InputTokens:    800,
			OutputTokens:   150,
			CostUSD:        0.12,
			ToolCalls:      4,
			DurationMS:     250,
			Decisions: []service.FirstPassCheckDecision{
				{ID: "FP-1", ClaimCorrect: "yes", ReachableToday: "yes", Severity: "medium", Kind: "production_behavior", DuplicateOf: "", Impact: "Handle panics on nil x.", Trigger: "Call Handle(nil).", Evidence: "a.go:4"},
				{ID: "FP-2", ClaimCorrect: "yes", ReachableToday: "yes", Severity: "medium", Kind: "production_behavior", DuplicateOf: "", Impact: "B returns wrong value.", Trigger: "Call B().", Evidence: "b.go:3"},
				{ID: "FP-3", ClaimCorrect: "yes", ReachableToday: "no", Severity: "low", Kind: "design_opinion", DuplicateOf: "", Impact: "", Trigger: "", Evidence: "c.go:3"},
			},
		}, nil
	}

	diff := "diff --git a/a.go b/a.go\n--- a/a.go\n+++ b/a.go\n@@ -1,3 +1,5 @@\n package app\n \n+func Handle(x *int) int {\n+\treturn *x\n }\n" +
		"diff --git a/b.go b/b.go\n--- a/b.go\n+++ b/b.go\n@@ -1,3 +1,5 @@\n package app\n \n+func B() int {\n+\treturn 1\n }\n"
	resInput := &service.ReviewResult{Diff: diff, PRTitle: "t", PRBody: "b", BaseRef: "main"}

	var verifySeenFiles []string
	newVerifyGit = func(string) verify.Git { return stubGit{} }
	newVerifyCompleter = func(string, string, string) verify.Completer {
		return &stubCompleter{
			reply: `{"decisions":[{"key":"F1","decision":"keep","cites":["P1","P2","P3","P4","P5","P6","P7"],"reason":"confirmed","refuting_quote":null,"revised":null}]}`,
		}
	}

	var gateSeenFiles []string
	gateRunFn = func(_ context.Context, _ service.AgentConfig, _ service.Spawner, in service.GradeAgentInput) (*service.GradeAgentResult, error) {
		res := &service.GradeAgentResult{Model: "grader-model", CostUSD: 0.06}
		for _, it := range in.Items {
			gateSeenFiles = append(gateSeenFiles, it.File)
			res.Grades = append(res.Grades, grader.Grade{ID: it.ID, Grade: grader.GradeGood, Category: "-", Reason: "real bug"})
		}
		return res, nil
	}

	baseAgentCfg := service.AgentConfig{
		CloneRootDir: t.TempDir(),
		LogsDir:      t.TempDir(),
		WallClock:    time.Minute,
		MaxTurns:     5,
		Model:        "claude-fable-5",
		Prompt:       runconfig.PromptLiteArmAV2,
		SkipGates:    true,
		RecordSpans:  true,
	}

	review, ensRep, err := p.runEnsembleAgentsWithResult(context.Background(), exec, exec.Job.Config.Effective.Ensemble, baseAgentCfg, pr.Owner, pr.Repo, "main", pr.Number, pr.CommitSHA, resInput)
	require.NoError(t, err)
	assert.Equal(t, "claude-opus-5-5", checkerModel)
	assert.Equal(t, checkoutDir, checkerDir)
	assert.Equal(t, 3, checkerClaims, "sample 2 near-duplicate must not be listed twice")
	for _, forbidden := range []string{"lineage_id", "first_pass:i1:a1", "first_pass:i2:a1", "ensemble_merge"} {
		assert.NotContains(t, checkerPrompt, forbidden)
	}

	require.NotNil(t, ensRep.FirstPass)
	assert.Equal(t, 2, ensRep.FirstPass.SamplesSucceeded)
	assert.Equal(t, 1, ensRep.FirstPass.DeduplicatedOut)
	assert.Equal(t, 2, ensRep.FirstPass.Accepted)
	assert.Equal(t, 1, ensRep.FirstPass.Rejected)
	assert.Equal(t, 1, ensRep.FirstPass.Twins)
	assert.Equal(t, 1, ensRep.FirstPass.Added)

	byFile := map[string][]types.LineComment{}
	for _, c := range review.Comments {
		if c.FilePath != "SUMMARY" {
			byFile[c.FilePath] = append(byFile[c.FilePath], c)
		}
	}
	require.Len(t, byFile["a.go"], 1, "twin must not become a second finding")
	assert.Equal(t, 2, byFile["a.go"][0].Support, "twin must increment ensemble finding support to 2")
	assert.Equal(t, "agent", byFile["a.go"][0].Provenance)
	assert.Contains(t, byFile["a.go"][0].Parents, "first_pass_check:i1:a1.1")

	require.Len(t, byFile["b.go"], 1, "non-twin must be added as new finding")
	assert.Equal(t, 1, byFile["b.go"][0].Support)
	assert.Equal(t, payload.ProvenanceCheckedFirstPass, byFile["b.go"][0].Provenance)
	assert.Equal(t, "MEDIUM", byFile["b.go"][0].Importance)
	assert.Equal(t, "first_pass_check:i1:a1.2", byFile["b.go"][0].LineageID)

	cfg.OpenRouterAPIKey = "test-key"
	verifyRep := p.verifyEnsembleReview(context.Background(), exec, service.AgentConfig{CloneRootDir: t.TempDir()}, resInput, review)
	require.NotNil(t, verifyRep)
	assert.Equal(t, "applied", verifyRep.Status)
	assert.Equal(t, 1, verifyRep.Findings, "new first-pass finding must skip verifier")
	for _, c := range review.Comments {
		if c.Verification != nil && c.Verification.Status == types.VerifyKeep {
			verifySeenFiles = append(verifySeenFiles, c.FilePath)
		}
	}
	assert.Equal(t, []string{"a.go"}, verifySeenFiles)

	gateRep := p.qualityGateReview(context.Background(), exec, service.AgentConfig{CloneRootDir: t.TempDir()}, resInput, review)
	require.NotNil(t, gateRep)
	assert.Equal(t, "applied", gateRep.Status)
	assert.ElementsMatch(t, []string{"a.go", "b.go"}, gateSeenFiles)

	finalMerged, _ := service.MergeFindingsWithRecords(service.FindingSet{Provenance: "agent", Comments: review.Comments})
	rr := &ReviewResult{
		Comments:       finalMerged,
		Diff:           diff,
		IncludeLineage: true,
		KilledFindings: review.DroppedFindings,
		ReviewRun: &payload.ReviewRunInfo{
			RunID:       exec.Job.RunID,
			HTMLPath:    "runs/acme/example/88/head/run-acme-stack-1.html",
			JSONPath:    "runs/acme/example/88/head/run-acme-stack-1.json",
			StartedAt:   exec.RunStartedAt,
			CompletedAt: exec.RunStartedAt.Add(3 * time.Second),
			DurationMS:  3000,
			Models:      exec.providerModelUses(),
			Ensemble:    ensRep.sidecar(),
		},
	}
	sidecar, err := buildReviewSidecar(pr.Owner, pr.Repo, pr.Number, pr.CommitSHA, rr)
	require.NoError(t, err)
	pl, err := payload.Decode(sidecar)
	require.NoError(t, err)

	plByFile := map[string]payload.Finding{}
	for _, f := range pl.Findings {
		plByFile[f.File] = f
	}
	assert.Equal(t, 2, plByFile["a.go"].Support)
	assert.Equal(t, "agent", plByFile["a.go"].Provenance)
	assert.Equal(t, 1, plByFile["b.go"].Support)
	assert.Equal(t, payload.ProvenanceCheckedFirstPass, plByFile["b.go"].Provenance)

	foundRejected := false
	for _, kf := range pl.KilledFindings {
		if kf.File == "c.go" {
			foundRejected = true
			assert.Equal(t, "first_pass_check", kf.Stage)
			assert.Equal(t, types.LineageActionDropped, kf.Action)
			assert.Equal(t, "reachable_today:no", kf.Reason)
		}
	}
	assert.True(t, foundRejected, "rejected claim must appear in killed_findings with checker reason")

	stagesSeen := map[string]bool{}
	for _, m := range exec.providerModelUses() {
		stagesSeen[m.Stage] = true
	}
	assert.True(t, stagesSeen["first_pass"])
	assert.True(t, stagesSeen["first_pass_check"])

	spans := exec.buildSpans(time.Now().UTC())
	spanStages := map[string]int{}
	for _, sp := range spans {
		spanStages[sp.Stage]++
	}
	assert.Equal(t, 2, spanStages["first_pass"])
	assert.Equal(t, 1, spanStages["first_pass_check"])

	htmlStages := reportStages(&ensRep, review, "claude-fable-5", p.stageModels())
	stageNames := make([]string, 0, len(htmlStages))
	for _, s := range htmlStages {
		stageNames = append(stageNames, s.Name)
	}
	assert.Contains(t, stageNames, "First pass")
	assert.Contains(t, stageNames, "First-pass check")
}

func TestLiteFirstPassModelOverridesOnlyTheLiteFirstPass(t *testing.T) {
	p := &Poller{cfg: &config.Config{FirstPassProvider: "openrouter", FirstPassModel: "vendor/full-model"}}
	if _, model := p.effectiveFirstPassIdentity(liteFirstPassIdentity(p.cfg)); model != "vendor/full-model" {
		t.Fatalf("unset: lite first pass uses %q, want the deployment model", model)
	}
	p.cfg.LiteFirstPassModel = "vendor/lite-model"
	if _, model := p.effectiveFirstPassIdentity(liteFirstPassIdentity(p.cfg)); model != "vendor/lite-model" {
		t.Fatalf("set: lite first pass uses %q, want vendor/lite-model", model)
	}
	if _, model := p.effectiveFirstPassIdentity(runconfig.FirstPass{}); model != "vendor/full-model" {
		t.Fatalf("full first pass uses %q, want vendor/full-model", model)
	}
}
