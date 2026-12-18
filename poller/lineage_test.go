package poller

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"pr-review-server/db"
	"pr-review-server/github"
	"pr-review-server/pkg/grader"
	"pr-review-server/pkg/publisher"
	"pr-review-server/pkg/reviewer/payload"
	"pr-review-server/pkg/reviewer/runconfig"
	"pr-review-server/pkg/reviewer/service"
	"pr-review-server/pkg/reviewer/types"
	"pr-review-server/pkg/reviewer/verify"
	"pr-review-server/pkg/rewrite"
)

type lineageStubGH struct {
	nextID int64
}

func (g *lineageStubGH) CreateReview(_ context.Context, _, _ string, _ int, _, _ string, comments []publisher.ReviewCommentInput) (int64, []int64, error) {
	ids := make([]int64, len(comments))
	for i := range comments {
		g.nextID++
		ids[i] = g.nextID
	}
	return 900, ids, nil
}

func (g *lineageStubGH) CreateIssueComment(_ context.Context, _, _ string, _ int, _ string) (int64, error) {
	g.nextID++
	return g.nextID, nil
}

func (g *lineageStubGH) EditIssueComment(_ context.Context, _, _ string, _ int64, _ string) error {
	return nil
}

func (g *lineageStubGH) ListIssueComments(_ context.Context, _, _ string, _ int) ([]publisher.IssueComment, error) {
	return nil, nil
}

type lineageFakeProcess struct {
	stdout *bytes.Buffer
	stderr *bytes.Buffer
}

func (p *lineageFakeProcess) Stdout() io.Reader { return p.stdout }
func (p *lineageFakeProcess) Stderr() io.Reader { return p.stderr }
func (p *lineageFakeProcess) Wait() error       { return nil }
func (p *lineageFakeProcess) Kill() error       { return nil }

type lineageFakeSpawner struct {
	stream string
}

func (s *lineageFakeSpawner) SpawnWithEnv(_ context.Context, _ string, _ []string, _ string, _ []string) (service.SpawnedProcess, error) {
	return &lineageFakeProcess{
		stdout: bytes.NewBufferString(s.stream),
		stderr: &bytes.Buffer{},
	}, nil
}

func setupLineageCheckout(t *testing.T) (checkoutDir string, headSHA string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	run := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "git %v: %s", args, string(out))
	}

	bare := t.TempDir()
	run(bare, "init", "-q", "--bare", ".")

	work := t.TempDir()
	run(work, "init", "-q", "-b", "main", ".")
	require.NoError(t, os.WriteFile(filepath.Join(work, "a.go"), []byte("package app\n\nfunc Handle() {}\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(work, "b.go"), []byte("package app\n\nfunc B() {}\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(work, "c.go"), []byte("package app\n\nfunc C() {}\n"), 0o644))
	run(work, "add", ".")
	run(work, "commit", "-q", "-m", "base")
	run(work, "remote", "add", "origin", bare)
	run(work, "push", "-q", "origin", "main:refs/heads/main")
	run(work, "fetch", "-q", "origin")

	run(work, "checkout", "-q", "-b", "feat")
	require.NoError(t, os.WriteFile(filepath.Join(work, "a.go"), []byte("package app\n\nfunc Handle(x *int) int {\n\treturn *x\n}\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(work, "b.go"), []byte("package app\n\nfunc B() int {\n\treturn 1\n}\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(work, "c.go"), []byte("package app\n\nfunc C() int {\n\treturn 2\n}\n"), 0o644))
	run(work, "add", ".")
	run(work, "commit", "-q", "-m", "pr change")

	cmd := exec.Command("git", "rev-parse", "HEAD")
	cmd.Dir = work
	out, err := cmd.Output()
	require.NoError(t, err)
	return work, strings.TrimSpace(string(out))
}

func makeAgentStream(t *testing.T, comments []types.LineComment) string {
	t.Helper()
	rawComments, err := json.Marshal(comments)
	require.NoError(t, err)
	toolUse := `{"type":"assistant","message":{"model":"claude-fable-5","content":[{"type":"tool_use","id":"t1","name":"Read","input":{"file_path":"a.go"}}]}}`
	toolRes := `{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"t1","content":"ok"}]}}`
	resLine, err := json.Marshal(map[string]any{"type": "result", "result": string(rawComments)})
	require.NoError(t, err)
	return "{\"type\":\"system\",\"subtype\":\"init\",\"model\":\"claude-fable-5\"}\n" +
		toolUse + "\n" + toolRes + "\n" + string(resLine) + "\n"
}

func validLineageContract(headline string) *types.FindingContract {
	cond := "call Handle with nil input"
	obs := "handler panics"
	return &types.FindingContract{
		SchemaVersion:        1,
		FindingKind:          "production_behavior",
		Materiality:          "current_impact",
		CurrentImpact:        "handler panics on request",
		Falsifiability:       "falsifiable",
		FalsifiableCondition: &cond,
		ExpectedObservable:   &obs,
		Subjects:             []types.FindingSubject{{Kind: "symbol", Path: "a.go", Name: "Handle"}},
		Uncertainty:          "low",
		SeverityRationale:    "crashes handler",
		Headline:             headline,
	}
}

func TestLineageEndToEndWalkAndOffSwitchByteEquality(t *testing.T) {
	checkoutDir, headSHA := setupLineageCheckout(t)

	run1Comments := []types.LineComment{
		{ID: "A-1", FilePath: "a.go", LineNumber: 3, Importance: "CRITICAL", CommentBody: "Handle panics on nil input", FindingContract: validLineageContract("Handle panics on nil input")},
		{ID: "A-2", FilePath: "b.go", LineNumber: 3, Importance: "MEDIUM", CommentBody: "speculative check in b.go", FindingContract: validLineageContract("speculative check")},
		{FilePath: "SUMMARY", CommentBody: "run 1 summary"},
	}
	run2Comments := []types.LineComment{
		{ID: "A-1", FilePath: "a.go", LineNumber: 3, Importance: "CRITICAL", CommentBody: "Handle dereferences nil input", FindingContract: validLineageContract("Handle dereferences nil input")},
		{ID: "A-2", FilePath: "c.go", LineNumber: 3, Importance: "MEDIUM", CommentBody: "refuted claim in c.go", FindingContract: validLineageContract("refuted claim")},
		{FilePath: "SUMMARY", CommentBody: "run 2 summary"},
	}
	streams := map[int]string{
		1: makeAgentStream(t, run1Comments),
		2: makeAgentStream(t, run2Comments),
	}

	runPipeline := func(t *testing.T, spansOn bool) (sidecar []byte, ensRep EnsembleReport, verifyRep *VerifyReport, gateRep *GateReport, rewriteRep *RewriteReport, graderPrompt, rewritePrompt string, ledgerRows []db.PublishedFinding) {
		t.Helper()
		cfg := testConfig()
		cfg.ReviewSpans = spansOn
		cfg.EnsembleVerify = verifyModeOn
		cfg.OpenRouterAPIKey = ""
		cfg.VerifyModel = "verify-model"
		cfg.VerifyWallClockSec = 30
		cfg.VerifyMaxInputTokens = 100000
		cfg.VerifyPacketCall = true
		cfg.VerifyEscalate = true
		cfg.QualityGate = gateModeOn
		cfg.GraderModel, cfg.GraderWallClockSec, cfg.GraderMaxTurns = "grader-model", 30, 5
		cfg.PublishRewrite, cfg.PublishRewriteModel, cfg.PublishRewriteWallClockSec = gateModeOn, "rewrite-model", 30

		database, err := db.NewGormSQLite(":memory:")
		require.NoError(t, err)
		t.Cleanup(func() { _ = database.Close() })
		require.NoError(t, database.SetSetting(SettingPublishEnabledAuthors, "alice"))

		store := &transcriptStubStorage{}
		p := &Poller{cfg: cfg, db: database, storage: store, ensembleSlots: make(chan struct{}, 4)}

		pr := github.PullRequest{
			Owner: "acme", Repo: "example", Number: 42,
			CommitSHA: headSHA, Author: "alice",
		}
		exec := &reviewExecution{
			Job:          ReviewJob{RunID: "run-acme-lineage-1", PR: pr},
			RunStartedAt: time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC),
		}

		origPrep, origAgent := prepareEnsembleCheckout, runEnsembleAgent
		t.Cleanup(func() { prepareEnsembleCheckout, runEnsembleAgent = origPrep, origAgent })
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
			RecordSpans:  spansOn,
		}
		ensCfg := &runconfig.Ensemble{Runs: 2, Quorum: 2, MinValid: 2, MinSupportCritical: 2}
		review, rep, err := p.runEnsembleAgentsForExecution(context.Background(), exec, ensCfg, baseAgentCfg, pr.Owner, pr.Repo, "main", pr.Number, pr.CommitSHA)
		require.NoError(t, err)
		ensRep = rep

		cfg.OpenRouterAPIKey = "test-key"
		origGit, origComp, origEsc := newVerifyGit, newVerifyCompleter, escalateVerifyFn
		t.Cleanup(func() { newVerifyGit, newVerifyCompleter, escalateVerifyFn = origGit, origComp, origEsc })
		newVerifyGit = func(string) verify.Git { return stubGit{} }
		newVerifyCompleter = func(string, string, string) verify.Completer {
			return &stubCompleter{
				reply: `{"decisions":[
					{"key":"F1","decision":"evidence_unavailable","cites":[],"reason":"check callers","refuting_quote":null,"revised":null},
					{"key":"F2","decision":"keep","cites":["P1","P2","P3","P4","P5","P6","P7"],"reason":"confirmed","refuting_quote":null,"revised":null},
					{"key":"F3","decision":"drop","cites":["P1","P2","P3","P4","P5","P6","P7"],"reason":"refuted by code","refuting_quote":null,"revised":null}
				]}`,
			}
		}
		escalateVerifyFn = func(_ context.Context, _ service.AgentConfig, _ service.Spawner, in service.VerifyAgentInput, comments []types.LineComment) (service.EscalationResult, error) {
			for i, c := range comments {
				if c.Verification != nil && c.Verification.Status == types.VerifyUnavailable {
					base := in.Findings[i].Comment
					base.LineageEvents = types.CloneLineageEvents(c.LineageEvents)
					updated, _ := verify.ApplyAgent(base, verify.AgentDecision{Key: in.Findings[i].Key, Decision: "keep", Reason: "confirmed in callers"})
					updated.Verification.Phase = 2
					comments[i] = updated
				}
			}
			return service.EscalationResult{Escalated: 1, Decisions: map[string]int{"keep": 1}}, nil
		}
		verifyRep = p.verifyEnsembleReview(context.Background(), exec, service.AgentConfig{CloneRootDir: t.TempDir()}, &service.ReviewResult{PRTitle: "t"}, review)
		require.NotNil(t, verifyRep)
		require.Equal(t, "applied", verifyRep.Status)

		origGate := gateRunFn
		t.Cleanup(func() { gateRunFn = origGate })
		gateRunFn = func(_ context.Context, _ service.AgentConfig, _ service.Spawner, in service.GradeAgentInput) (*service.GradeAgentResult, error) {
			var err error
			graderPrompt, err = grader.Prompt(in.Title, in.Body, in.HeadSHA, in.BaseSHA, "", in.Items, in.Prior)
			require.NoError(t, err)
			res := &service.GradeAgentResult{CostUSD: 0.1}
			for _, it := range in.Items {
				if it.File == "a.go" {
					res.Grades = append(res.Grades, grader.Grade{ID: it.ID, Grade: grader.GradeGood, Category: "-", Reason: "real bug"})
				} else {
					res.Grades = append(res.Grades, grader.Grade{ID: it.ID, Grade: grader.GradeBad, Category: "speculative", Reason: "not reachable"})
				}
			}
			return res, nil
		}
		gateRep = p.qualityGateReview(context.Background(), exec, service.AgentConfig{CloneRootDir: t.TempDir()}, &service.ReviewResult{PRTitle: "t", PRBody: "b"}, review)
		require.NotNil(t, gateRep)
		require.Equal(t, "applied", gateRep.Status)

		origRewrite := rewriteRunFn
		t.Cleanup(func() { rewriteRunFn = origRewrite })
		rewriteRunFn = func(_ context.Context, _ service.AgentConfig, _ service.Spawner, in service.RewriteInput) (*service.RewriteResult, error) {
			var err error
			rewritePrompt, err = rewrite.Prompt(in.Items)
			require.NoError(t, err)
			res := &service.RewriteResult{CostUSD: 0.02}
			for _, it := range in.Items {
				res.Rewrites = append(res.Rewrites, rewrite.Result{ID: it.ID, Title: "Nil panic in Handle", Body: "Handle panics on nil input. Add a nil check."})
			}
			return res, nil
		}
		rewriteRep = p.rewriteReview(context.Background(), exec, service.AgentConfig{CloneRootDir: t.TempDir()}, review)
		require.NotNil(t, rewriteRep)
		require.Equal(t, "applied", rewriteRep.Status)

		finalMerged, _ := service.MergeFindingsWithRecords(service.FindingSet{Provenance: "agent", Comments: review.Comments})
		rr := &ReviewResult{
			Comments:       finalMerged,
			IncludeLineage: p.spansEnabled(),
			KilledFindings: review.DroppedFindings,
			ReviewRun: &payload.ReviewRunInfo{
				RunID:       exec.Job.RunID,
				HTMLPath:    "runs/acme/example/42/abcdef1/run-acme-lineage-1.html",
				JSONPath:    "runs/acme/example/42/abcdef1/run-acme-lineage-1.json",
				StartedAt:   exec.RunStartedAt,
				CompletedAt: exec.RunStartedAt.Add(2 * time.Second),
				DurationMS:  2000,
				Models:      []payload.ModelUse{{Stage: "agent", Provider: "anthropic", RequestedModel: "claude-fable-5"}},
			},
		}
		sidecar, err = buildReviewSidecar(pr.Owner, pr.Repo, pr.Number, pr.CommitSHA, rr)
		require.NoError(t, err)

		pl, err := payload.Decode(sidecar)
		require.NoError(t, err)
		pol := p.publishPolicy()
		round := p.liveRound(pr, pl, nil, map[string]string{
			"a.go": "@@ -1,5 +1,5 @@\n line1\n line2\n+line3\n line4\n line5\n",
		}, nil, pol)
		pub := &publisher.Publisher{GH: &lineageStubGH{nextID: 500}, Ledger: database, Policy: pol}
		_, err = pub.Publish(context.Background(), round)
		require.NoError(t, err)

		ledgerRows, err = database.GetPublishedFindingsForPR(pr.Owner, pr.Repo, pr.Number)
		require.NoError(t, err)
		return sidecar, ensRep, verifyRep, gateRep, rewriteRep, graderPrompt, rewritePrompt, ledgerRows
	}

	sidecarOff, ensOff, verifyOff, gateOff, rewriteOff, graderPromptOff, rewritePromptOff, rowsOff := runPipeline(t, false)
	sidecarOn, ensOn, verifyOn, gateOn, rewriteOn, graderPromptOn, rewritePromptOn, rowsOn := runPipeline(t, true)

	assert.Equal(t, graderPromptOff, graderPromptOn)
	assert.Equal(t, rewritePromptOff, rewritePromptOn)
	for _, forbidden := range []string{"lineage_id", "ensemble_merge:i1:a1", "agent:i1:a1"} {
		assert.NotContains(t, graderPromptOn, forbidden)
		assert.NotContains(t, rewritePromptOn, forbidden)
	}

	for _, forbidden := range []string{`"lineage_id"`, `"parents"`, `"lineage_events"`, `"killed_findings"`} {
		assert.NotContains(t, string(sidecarOff), forbidden)
	}
	for _, run := range ensOff.Runs {
		for _, c := range run.Comments {
			assert.Empty(t, c.LineageID)
		}
	}
	assert.Nil(t, verifyOff.FindingDecisions)
	assert.Nil(t, gateOff.FindingDecisions)
	assert.Nil(t, rewriteOff.FindingDecisions)
	for _, row := range rowsOff {
		assert.Empty(t, row.RunID)
		assert.Empty(t, row.LineageID)
	}

	require.Len(t, ensOn.Runs, 2)
	assert.Equal(t, "agent:i1:a1.1", ensOn.Runs[0].Comments[0].LineageID)
	assert.Equal(t, "agent:i1:a1.2", ensOn.Runs[0].Comments[1].LineageID)
	assert.Equal(t, "agent:i2:a1.1", ensOn.Runs[1].Comments[0].LineageID)
	assert.Equal(t, "agent:i2:a1.2", ensOn.Runs[1].Comments[1].LineageID)

	plOn, err := payload.Decode(sidecarOn)
	require.NoError(t, err)

	byFile := map[string]payload.Finding{}
	for _, f := range plOn.Findings {
		byFile[f.File] = f
	}
	posted := byFile["a.go"]
	require.Equal(t, "ensemble_merge:i1:a1.1", posted.LineageID)
	assert.Equal(t, []string{"agent:i1:a1.1", "agent:i2:a1.1"}, posted.Parents)
	stages := make([]string, 0, len(posted.LineageEvents))
	for _, ev := range posted.LineageEvents {
		stages = append(stages, ev.Stage+":"+ev.Action)
	}
	assert.Equal(t, []string{
		"ensemble_merge:clustered",
		"verify:kept",
		"verify_agent:kept",
		"quality_gate:kept",
		"rewrite:revised",
	}, stages)

	assert.Equal(t, "keep", verifyOn.FindingDecisions["ensemble_merge:i1:a1.1"])
	assert.Equal(t, "drop", verifyOn.FindingDecisions["ensemble_merge:i1:a1.3"])
	assert.Equal(t, types.LineageActionKept, gateOn.FindingDecisions["ensemble_merge:i1:a1.1"])
	assert.Equal(t, types.LineageActionDropped, gateOn.FindingDecisions["ensemble_merge:i1:a1.2"])
	assert.Equal(t, types.LineageActionRevised, rewriteOn.FindingDecisions["ensemble_merge:i1:a1.1"])

	killedByID := map[string]payload.KilledFinding{}
	for _, kf := range plOn.KilledFindings {
		killedByID[kf.LineageID] = kf
	}
	require.Len(t, killedByID, 2)
	assert.Equal(t, "quality_gate", killedByID["ensemble_merge:i1:a1.2"].Stage)
	assert.Equal(t, "speculative", killedByID["ensemble_merge:i1:a1.2"].Reason)
	assert.Equal(t, "verify", killedByID["ensemble_merge:i1:a1.3"].Stage)
	assert.Equal(t, "verifier_drop", killedByID["ensemble_merge:i1:a1.3"].Reason)

	var foundPostedRow bool
	for _, row := range rowsOn {
		if row.Kind == db.PublishedKindFinding {
			foundPostedRow = true
			assert.Equal(t, "run-acme-lineage-1", row.RunID)
			assert.Equal(t, "ensemble_merge:i1:a1.1", row.LineageID)
		}
	}
	assert.True(t, foundPostedRow)
}

func TestVerifyReportRecordsMissingLineageKeysWithoutMutatingMissing(t *testing.T) {
	f := newVerifyFixture(t, verifyModeOn, "alice", `{"decisions":[]}`)
	f.p.cfg.ReviewSpans = true
	f.review.Comments[0].LineageID = "ensemble_merge:i1:a1.7"
	rep := f.run()
	require.Equal(t, "incomplete", rep.Status)
	assert.Equal(t, []string{"F1"}, rep.Missing)
	assert.Equal(t, []string{"ensemble_merge:i1:a1.7"}, rep.MissingLineage)

	fOff := newVerifyFixture(t, verifyModeOn, "alice", `{"decisions":[]}`)
	fOff.p.cfg.ReviewSpans = false
	repOff := fOff.run()
	require.Equal(t, "incomplete", repOff.Status)
	assert.Equal(t, []string{"F1"}, repOff.Missing)
	assert.Nil(t, repOff.MissingLineage)
}

func TestVerifyBackgroundRecordsMissingAndInvalidLineageKeys(t *testing.T) {
	reply := `{"decisions":[{"key":"F2","decision":"drop","cites":["P999"],"reason":"bad cite","refuting_quote":null,"revised":null}]}`
	addSecond := func(f *verifyFixture) {
		f.review.Comments = []types.LineComment{
			{FilePath: "a.go", LineNumber: 3, Importance: "MEDIUM", CommentBody: "Handle drops the error"},
			{FilePath: "a.go", LineNumber: 4, Importance: "MEDIUM", CommentBody: "Handle leaks descriptor"},
			{FilePath: "SUMMARY", Summary: &types.SummaryBlock{Verdict: "approve"}},
		}
	}

	fOn := newVerifyFixture(t, verifyModeShadow, "alice", reply)
	addSecond(fOn)
	fOn.p.cfg.ReviewSpans = true
	fOn.review.Comments[0].LineageID = "ensemble_merge:i1:a1.1"
	fOn.review.Comments[1].LineageID = "ensemble_merge:i1:a1.2"
	repOn := fOn.run()
	require.Equal(t, "pending", repOn.Status)
	artOn := waitForArtifact(t, fOn.storage)
	require.Equal(t, "incomplete", artOn.Report.Status)
	assert.Equal(t, []string{"F1"}, artOn.Report.Missing)
	assert.Equal(t, []string{"F2"}, artOn.Report.Invalid)
	assert.Equal(t, []string{"ensemble_merge:i1:a1.1"}, artOn.Report.MissingLineage)
	assert.Equal(t, []string{"ensemble_merge:i1:a1.2"}, artOn.Report.InvalidLineage)

	fNoIDs := newVerifyFixture(t, verifyModeShadow, "alice", reply)
	addSecond(fNoIDs)
	fNoIDs.p.cfg.ReviewSpans = true
	repNoIDs := fNoIDs.run()
	require.Equal(t, "pending", repNoIDs.Status)
	artNoIDs := waitForArtifact(t, fNoIDs.storage)
	require.Equal(t, "incomplete", artNoIDs.Report.Status)
	assert.Equal(t, []string{"F1"}, artNoIDs.Report.Missing)
	assert.Equal(t, []string{"F2"}, artNoIDs.Report.Invalid)
	assert.Nil(t, artNoIDs.Report.MissingLineage)
	assert.Nil(t, artNoIDs.Report.InvalidLineage)
	assert.Nil(t, artNoIDs.Report.FindingDecisions)

	fOff := newVerifyFixture(t, verifyModeShadow, "alice", reply)
	addSecond(fOff)
	fOff.p.cfg.ReviewSpans = false
	repOff := fOff.run()
	require.Equal(t, "pending", repOff.Status)
	artOff := waitForArtifact(t, fOff.storage)
	require.Equal(t, "incomplete", artOff.Report.Status)
	assert.Nil(t, artOff.Report.MissingLineage)
	assert.Nil(t, artOff.Report.InvalidLineage)
	assert.Nil(t, artOff.Report.FindingDecisions)
}

func TestPriorFindingsFromLedgerExcludesLineage(t *testing.T) {
	plain := []db.PublishedFinding{{
		Kind:        db.PublishedKindFinding,
		Fingerprint: "a.go:1:deadbeef",
		Severity:    "critical",
		State:       db.PublishedStateOpen,
		CommentID:   10,
		CommentText: "Handle panics on nil input.",
	}}
	withLineage := []db.PublishedFinding{{
		Kind:        db.PublishedKindFinding,
		Fingerprint: "a.go:1:deadbeef",
		Severity:    "critical",
		State:       db.PublishedStateOpen,
		CommentID:   10,
		CommentText: "Handle panics on nil input.",
		RunID:       "run-acme-1",
		LineageID:   "ensemble_merge:i1:a1.1",
	}}
	assert.Equal(t, PriorFindingsFromLedger(plain, nil), PriorFindingsFromLedger(withLineage, nil))
}

func TestVerifyBackgroundRecordsFindingDecisions(t *testing.T) {
	f := newVerifyFixture(t, verifyModeShadow, "alice", dropF1)
	f.p.cfg.ReviewSpans = true
	f.review.Comments[0].LineageID = "ensemble_merge:i1:a1.1"
	require.Equal(t, "pending", f.run().Status)
	art := waitForArtifact(t, f.storage)
	assert.Equal(t, map[string]string{"ensemble_merge:i1:a1.1": "drop"}, art.Report.FindingDecisions)

	off := newVerifyFixture(t, verifyModeShadow, "alice", dropF1)
	off.review.Comments[0].LineageID = "ensemble_merge:i1:a1.1"
	require.Equal(t, "pending", off.run().Status)
	assert.Nil(t, waitForArtifact(t, off.storage).Report.FindingDecisions)
}
