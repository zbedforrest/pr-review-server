package poller

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"pr-review-server/db"
	"pr-review-server/github"
	"pr-review-server/pkg/reviewer/payload"
	"pr-review-server/pkg/reviewer/runconfig"
	"pr-review-server/pkg/reviewer/service"
)

// snapshotFor freezes an already-resolved effective config without
// re-resolving it, so profile fields survive exactly as given.
func snapshotFor(t *testing.T, effective runconfig.Effective) runconfig.Snapshot {
	t.Helper()
	hash, err := runconfig.Hash(effective)
	require.NoError(t, err)
	return runconfig.Snapshot{Effective: effective, Hash: hash, Sources: map[string]string{}}
}

func liteReviewJob(t *testing.T, runID, profile string) ReviewJob {
	t.Helper()
	base := customReviewJob(t, runID).Config.Effective
	base.Agent.Backend, base.Agent.Model, base.Agent.Effort = service.AgentBackendClaude, "claude-fable-5", "medium"
	base.Agent.TurnBudgetUnit, base.Agent.TurnBudgetVersion = runconfig.TurnBudgetSemantics(service.AgentBackendClaude)
	expanded, err := runconfig.Expand(profile, base)
	require.NoError(t, err)
	job := customReviewJob(t, runID)
	job.Config = snapshotFor(t, expanded)
	return job
}

// liteAutoReviewFixture enables the agent with budgets that admit both lite
// profiles, the way prod is configured.
func liteAutoReviewFixture(t *testing.T) autoReviewFixture {
	t.Helper()
	f := newAutoReviewFixture(t, true, "*")
	f.p.cfg.AgenticReviews = true
	f.p.cfg.AgentWallClockSec = 900
	f.p.cfg.AgentMaxTurns = 120
	return f
}

func TestLiteJobSnapshotDisablesFirstPass(t *testing.T) {
	job := liteReviewJob(t, "run-51000000000000000000000000000001", runconfig.ProfileLite)
	require.NoError(t, job.Validate())
	assert.Equal(t, runconfig.ProfileLite, job.Config.Effective.Profile)
	assert.False(t, job.Config.Effective.FirstPass.Enabled)
	assert.Equal(t, 0, job.Config.Effective.FirstPass.Samples)
}

func TestReviewJobValidateRejectsConfigWithNeitherStage(t *testing.T) {
	job := liteReviewJob(t, "run-51000000000000000000000000000002", runconfig.ProfileLite)
	effective := job.Config.Effective
	effective.Agent.Enabled = false
	hash, err := runconfig.Hash(effective)
	require.NoError(t, err)
	job.Config.Effective, job.Config.Hash = effective, hash
	assert.ErrorContains(t, job.Validate(), "incomplete")
}

func TestGenerateReviewJobs_LiteSkipsFirstPassAndFirstPassSlot(t *testing.T) {
	database := NewMockDatabase()
	generator := NewMockReviewGenerator()
	p := newTestPollerFull(NewMockGitHubClient(), database, NewMockReviewStorage(), generator)
	p.firstPassSlots = make(chan struct{}, 1)
	p.firstPassSlots <- struct{}{}
	job := liteReviewJob(t, "run-51000000000000000000000000000003", runconfig.ProfileLite)
	require.NoError(t, database.UpsertPR(&db.PR{
		RepoOwner: job.PR.Owner, RepoName: job.PR.Repo, PRNumber: job.PR.Number, LastCommitSHA: job.PR.CommitSHA, Status: "generating",
	}))

	require.NoError(t, p.ProcessReviewJob(context.Background(), job))
	waitForReviewJob(t, p, job)

	run := waitForReviewRunStatus(t, database, job.RunID, db.ReviewRunStatusCompleted)
	assert.Equal(t, runconfig.ProfileLite, run.Profile, "the profile column follows the effective config")
	assert.Len(t, p.firstPassSlots, 1, "a lite run must neither wait for nor take a first-pass slot")
	generator.mu.Lock()
	require.Len(t, generator.GenerateReviewCalls, 1)
	assert.Equal(t, 0, generator.GenerateReviewCalls[0].NRequests)
	generator.mu.Unlock()

	pr, err := database.GetPR(job.PR.Owner, job.PR.Repo, job.PR.Number)
	require.NoError(t, err)
	var metadata payload.ReviewRunInfo
	require.NoError(t, json.Unmarshal([]byte(pr.ReviewRunJSON), &metadata))
	assert.Equal(t, runconfig.ProfileLite, metadata.Profile)
	assert.Equal(t, "Lite", metadata.ProfileLabel)
	assert.Equal(t, runconfig.ProfileLite, metadata.Config.Effective.Profile)
}

func TestEnsureReviewRunRecordsProfileColumn(t *testing.T) {
	database := NewMockDatabase()
	p := newTestPollerFull(NewMockGitHubClient(), database, NewMockReviewStorage(), NewMockReviewGenerator())
	p.cfg.AgentWallClockSec = 900
	job := liteReviewJob(t, "run-51000000000000000000000000000004", runconfig.ProfileLitePlus)
	require.NoError(t, p.ensureReviewRun(job))
	run, err := database.GetReviewRun(job.RunID)
	require.NoError(t, err)
	require.NotNil(t, run)
	assert.Equal(t, runconfig.ProfileLitePlus, run.Profile)
	assert.Equal(t, 600, run.AgentWallClockSec)
	assert.Equal(t, 120, run.AgentMaxTurns)
}

func TestAgentConfigForExecutionKeepsARequestedWallClock(t *testing.T) {
	p := newTestPoller(NewMockGitHubClient(), NewMockDatabase())
	p.cfg.ReviewMaxWallClockSec = 900
	job := liteReviewJob(t, "run-51000000000000000000000000000009", runconfig.ProfileLiteClassic)
	job.Config.Sources["agent.wall_clock_seconds"] = runconfig.SourceRequest
	cfg := p.agentConfigForExecution(&reviewExecution{Job: job}, "tok")
	if cfg.SizeWallClock != nil {
		assert.Zero(t, cfg.SizeWallClock(3000), "a requested wall clock stands as given")
	}
	assert.Zero(t, cfg.CappedDiffWallClock, "a requested wall clock is not raised for a capped diff")
	sized := p.agentConfigForExecution(&reviewExecution{Job: liteReviewJob(t, "run-51000000000000000000000000000010", runconfig.ProfileLiteClassic)}, "tok")
	assert.Equal(t, 360*time.Second, sized.CappedDiffWallClock)
}

func requestedLiteJob(t *testing.T, runID string, wallClockSeconds, maxTurns int) ReviewJob {
	t.Helper()
	job := liteReviewJob(t, runID, runconfig.ProfileLite)
	effective := job.Config.Effective
	if wallClockSeconds > 0 {
		effective.Agent.WallClockSeconds = wallClockSeconds
	}
	if maxTurns > 0 {
		effective.Agent.MaxTurns = maxTurns
	}
	job.Config = snapshotFor(t, effective)
	if wallClockSeconds > 0 {
		job.Config.Sources["agent.wall_clock_seconds"] = runconfig.SourceRequest
	}
	if maxTurns > 0 {
		job.Config.Sources["agent.max_turns"] = runconfig.SourceRequest
	}
	return job
}

func TestEnsembleFallbackConfigKeepsRequestedLimits(t *testing.T) {
	p := newTestPoller(NewMockGitHubClient(), NewMockDatabase())
	p.cfg.ReviewMaxWallClockSec = 900
	fallbackFor := func(job ReviewJob) service.AgentConfig {
		cfg, err := p.ensembleFallbackConfig(job.Config, p.agentConfigForExecution(&reviewExecution{Job: job}, "tok"))
		require.NoError(t, err)
		return cfg
	}

	profile := fallbackFor(liteReviewJob(t, "run-51000000000000000000000000000011", runconfig.ProfileLite))
	assert.Equal(t, 300*time.Second, profile.WallClock)
	assert.Equal(t, 360*time.Second, profile.CappedDiffWallClock)
	assert.Equal(t, 60, profile.MaxTurns)
	require.NotNil(t, profile.SizeWallClock)
	assert.Equal(t, 900*time.Second, profile.SizeWallClock(3000))

	short := fallbackFor(requestedLiteJob(t, "run-51000000000000000000000000000012", 1, 5))
	assert.Equal(t, time.Second, short.WallClock)
	assert.Zero(t, short.CappedDiffWallClock)
	assert.Nil(t, short.SizeWallClock)
	assert.Equal(t, 5, short.MaxTurns)
	assert.Equal(t, runconfig.LiteModel, short.Model, "the fallback keeps its own model")

	asProfile := fallbackFor(requestedLiteJob(t, "run-51000000000000000000000000000013", 300, 0))
	assert.Equal(t, 300*time.Second, asProfile.WallClock)
	assert.Zero(t, asProfile.CappedDiffWallClock, "a requested 300 s is not the profile's 300 s")
	assert.Nil(t, asProfile.SizeWallClock)

	long := fallbackFor(requestedLiteJob(t, "run-51000000000000000000000000000014", 600, 200))
	assert.Equal(t, 600*time.Second, long.WallClock)
	assert.Equal(t, 60, long.MaxTurns, "a larger request does not raise the fallback's turns")
}

func TestReviewTimeoutCoversAFallbackWithARaisedWallClock(t *testing.T) {
	cfg := requestedLiteJob(t, "run-51000000000000000000000000000015", 1200, 0).Config.Effective
	assert.Equal(t, 2400*time.Second, reviewTimeoutWithMargin(cfg, 0))
	assert.Equal(t, 2400, AgentBudgetSeconds(runconfig.ProfileLite, 1200))
}

func TestEnsembleFallbackSizeBudgetIsHeldToTheDeploymentCeiling(t *testing.T) {
	p := newTestPoller(NewMockGitHubClient(), NewMockDatabase())
	fallbackFor := func() service.AgentConfig {
		job := liteReviewJob(t, "run-51000000000000000000000000000017", runconfig.ProfileLite)
		cfg, err := p.ensembleFallbackConfig(job.Config, p.agentConfigForExecution(&reviewExecution{Job: job}, "tok"))
		require.NoError(t, err)
		require.NotNil(t, cfg.SizeWallClock)
		return cfg
	}

	p.cfg.ReviewMaxWallClockSec = 900
	raised := fallbackFor()
	assert.Zero(t, raised.SizeWallClock(799))
	assert.Equal(t, 480*time.Second, raised.SizeWallClock(1000))
	assert.Greater(t, raised.SizeWallClock(1000), raised.WallClock)
	assert.Equal(t, 600*time.Second, raised.SizeWallClock(1500))
	assert.Equal(t, 900*time.Second, raised.SizeWallClock(3000))

	p.cfg.ReviewMaxWallClockSec = fallbackReviewMaxWallClockSec
	held := fallbackFor()
	assert.Equal(t, 360*time.Second, held.SizeWallClock(1000))
	assert.Equal(t, 360*time.Second, held.SizeWallClock(3000))

	p.cfg.FirstPassProvider = "no-such-provider"
	assert.Zero(t, fallbackFor().SizeWallClock(3000), "an unreadable policy keeps the size tiers off")
}

func TestAgentConfigForExecutionFollowsTheProfile(t *testing.T) {
	p := newTestPoller(NewMockGitHubClient(), NewMockDatabase())
	p.bugMemory = &service.BugMemoryLibrary{Version: "v1"}
	lite := liteReviewJob(t, "run-51000000000000000000000000000005", runconfig.ProfileLitePlus)
	cfg := p.agentConfigForExecution(&reviewExecution{Job: lite}, "tok")
	assert.Equal(t, runconfig.ToolsWithAgent, cfg.Tools)
	assert.Equal(t, runconfig.PromptLiteArmAV2Sub, cfg.Prompt)
	assert.True(t, cfg.SkipGates)
	assert.True(t, cfg.CollectCitedFiles)
	assert.False(t, cfg.RequiredChecks)
	assert.Nil(t, cfg.BugMemory, "lite profiles run without bug memory")
	assert.Equal(t, 600*time.Second, cfg.WallClock)
	assert.Zero(t, cfg.CappedDiffWallClock, "lite_plus keeps 600 s for capped diffs")
	plain := liteReviewJob(t, "run-51000000000000000000000000000006", runconfig.ProfileLiteClassic)
	liteCfg := p.agentConfigForExecution(&reviewExecution{Job: plain}, "tok")
	assert.Equal(t, 300*time.Second, liteCfg.WallClock)
	assert.Equal(t, 360*time.Second, liteCfg.CappedDiffWallClock)
	assert.Nil(t, liteCfg.BugMemory)

	v3 := liteReviewJob(t, "run-51000000000000000000000000000007", runconfig.ProfileLiteClassic)
	v3.Config.Effective.Agent.Prompt = runconfig.PromptLiteArmAV3
	v3.Config.Effective.BugMemory = runconfig.PromptUsesBugMemory(v3.Config.Effective.Agent.Prompt)
	v3.Config = snapshotFor(t, v3.Config.Effective)
	v3Cfg := p.agentConfigForExecution(&reviewExecution{Job: v3}, "tok")
	assert.Equal(t, runconfig.PromptLiteArmAV3, v3Cfg.Prompt)
	assert.Same(t, p.bugMemory, v3Cfg.BugMemory, "v3 must receive the loaded library")

	assert.Equal(t, ReviewPipelineMargin+900*time.Second, reviewTimeout(plain.Config.Effective), "the lease covers the largest size budget")
	assert.Equal(t, 360*time.Second, liteCfg.SizeWallClock(3000), "the size budget is held to the deployment ceiling")
	assert.Zero(t, liteCfg.SizeWallClock(799))
	p.cfg.ReviewMaxWallClockSec = 900
	raised := p.agentConfigForExecution(&reviewExecution{Job: plain}, "tok")
	assert.Equal(t, 900*time.Second, raised.SizeWallClock(3000), "a 900 s ceiling admits the largest tier")
	assert.Equal(t, 600*time.Second, raised.SizeWallClock(1500))
	assert.Equal(t, 480*time.Second, raised.SizeWallClock(1000))
	assert.Equal(t, ReviewPipelineMargin+600*time.Second, reviewTimeout(lite.Config.Effective))

	full := customReviewJob(t, "run-51000000000000000000000000000006")
	fullCfg := p.agentConfigForExecution(&reviewExecution{Job: full}, "tok")
	assert.Equal(t, runconfig.ToolsDefault, fullCfg.Tools)
	assert.Equal(t, runconfig.PromptPipeline, fullCfg.Prompt)
	assert.False(t, fullCfg.SkipGates)
	assert.False(t, fullCfg.CollectCitedFiles)
	assert.True(t, fullCfg.RequiredChecks)

	noMemory := full
	effective := noMemory.Config.Effective
	effective.BugMemory = false
	noMemory.Config = snapshotFor(t, effective)
	assert.Nil(t, p.agentConfigForExecution(&reviewExecution{Job: noMemory}, "tok").BugMemory)
}

func TestProfileLabelAndHeader(t *testing.T) {
	base := customReviewJob(t, "run-51000000000000000000000000000007").Config.Effective
	lite, err := runconfig.Expand(runconfig.ProfileLiteClassic, base)
	require.NoError(t, err)
	exact := runconfig.DescribeProfile(lite, base)
	assert.Equal(t, "Lite (Claude)", profileLabel(exact))

	lite.Agent.Effort = "high"
	custom := runconfig.DescribeProfile(lite, base)
	assert.Equal(t, "Custom (based on Lite (Claude)): effort high (default medium)", profileLabel(custom))

	result := &service.ReviewResult{}
	applyProfileHeader(result, &reviewExecution{Profile: custom})
	assert.Equal(t, "Custom (based on Lite (Claude))", result.ProfileTitle)
	assert.Equal(t, []string{"effort high (default medium)"}, result.ProfileDeviations)
	assert.Empty(t, profileLabel(runconfig.ProfileDescription{}))
}

func TestApplyAgentUsageFillsTheGenerationBlockForLiteRuns(t *testing.T) {
	result := &service.ReviewResult{}
	verified := &service.AgentReview{InputTokens: 1300, OutputTokens: 300, RequestedModel: "claude-fable-5-1", ServedModel: "claude-fable-5-1", ServingModelVerified: true}
	assert.Equal(t, "claude-fable-5-1", applyAgentUsage(result, verified))
	assert.Equal(t, int32(1300), result.PromptTokenCount)
	assert.Equal(t, int32(300), result.CandidatesTokenCount)
	assert.Equal(t, int32(1600), result.TotalTokenCount)
	unverified := &service.AgentReview{RequestedModel: "openai/gpt-5.6-sol", ServedModel: "openai/gpt-5.6-sol"}
	assert.Equal(t, "openai/gpt-5.6-sol", applyAgentUsage(&service.ReviewResult{}, unverified))
}

func TestParseAutoReviewProfilePolicy(t *testing.T) {
	policy, err := ParseAutoReviewProfilePolicy(`{"synchronize":"lite","poll_fallback":"Lite_Plus","repos":{"Acme/Example":{"synchronize":"full"}}}`)
	require.NoError(t, err)
	assert.Equal(t, "lite", policy.ProfileFor("synchronize", "other", "repo", "full"))
	assert.Equal(t, "lite_plus", policy.ProfileFor("poll_fallback", "other", "repo", "full"))
	assert.Equal(t, "full", policy.ProfileFor("synchronize", "acme", "example", "lite"), "repo override wins")
	assert.Equal(t, "lite", policy.ProfileFor("opened", "acme", "example", "lite"), "unmapped trigger uses the default")
	assert.JSONEq(t, `{"synchronize":"lite","poll_fallback":"lite_plus","repos":{"acme/example":{"synchronize":"full"}}}`, policy.JSON())
	assert.Equal(t, "", policy.Map()["opened"])

	empty, err := ParseAutoReviewProfilePolicy("  ")
	require.NoError(t, err)
	assert.Equal(t, "", empty.JSON())

	roundTrip, err := ParseAutoReviewProfilePolicy(`{"ready_for_review":"","opened":"","synchronize":"lite","poll_fallback":"","repos":{"acme/example":{"opened":""}}}`)
	require.NoError(t, err, "the GET shape lists every trigger with \"\" for unset and must be accepted back")
	assert.JSONEq(t, `{"synchronize":"lite"}`, roundTrip.JSON())

	for _, bad := range []string{`{"pushed":"lite"}`, `{"synchronize":"turbo"}`, `{"repos":{"acme":{"synchronize":"lite"}}}`, `{"repos":{"a/b":{"nope":"lite"}}}`, `[1]`, `{"synchronize":3}`} {
		_, err := ParseAutoReviewProfilePolicy(bad)
		assert.Error(t, err, bad)
	}
}

func TestAutoReviewProfileFor_DefaultsRepoOverrideAndAuthorGate(t *testing.T) {
	database := NewMockDatabase()
	p := newTestPoller(NewMockGitHubClient(), database)
	p.cfg.OpenRouterAPIKey = "test-openrouter-key"
	p.cfg.AgenticReviews, p.cfg.AgentModel, p.cfg.AgentWallClockSec, p.cfg.AgentMaxTurns = true, "claude-fable-5", 900, 120
	assert.Equal(t, "full", p.autoReviewProfileFor("synchronize", "acme", "example", "alice"), "compiled default is full")

	p.cfg.ReviewDefaultProfile = "lite"
	assert.Equal(t, "full", p.autoReviewProfileFor("synchronize", "acme", "example", "alice"), "lite needs the author allowlist")
	require.NoError(t, database.SetSetting(SettingAutoReviewLiteAuthors, "Alice"))
	assert.Equal(t, "lite", p.autoReviewProfileFor("synchronize", "acme", "example", "alice"))
	assert.Equal(t, "full", p.autoReviewProfileFor("synchronize", "acme", "example", "bob"))

	require.NoError(t, database.SetSetting(SettingAutoReviewProfileByTrigger, `{"ready_for_review":"full","synchronize":"lite_plus","repos":{"acme/example":{"synchronize":"full"}}}`))
	assert.Equal(t, "full", p.autoReviewProfileFor("ready_for_review", "acme", "other", "alice"))
	assert.Equal(t, "lite_plus", p.autoReviewProfileFor("synchronize", "acme", "other", "alice"))
	assert.Equal(t, "full", p.autoReviewProfileFor("synchronize", "acme", "example", "alice"), "repo override")
	assert.Equal(t, "lite", p.autoReviewProfileFor("opened", "acme", "example", "alice"), "unmapped trigger uses the deployment default")

	require.NoError(t, database.SetSetting(SettingAutoReviewLiteAuthors, "*"))
	assert.Equal(t, "lite_plus", p.autoReviewProfileFor("synchronize", "acme", "other", "carol"))
	require.NoError(t, database.SetSetting(SettingAutoReviewLiteAuthors, ""))
	assert.Equal(t, "full", p.autoReviewProfileFor("synchronize", "acme", "other", "carol"), "empty allowlist is the kill switch")

	require.NoError(t, database.SetSetting(SettingAutoReviewProfileByTrigger, `not json`))
	require.NoError(t, database.SetSetting(SettingAutoReviewLiteAuthors, "*"))
	assert.Equal(t, "lite", p.autoReviewProfileFor("synchronize", "acme", "other", "carol"), "unparseable mapping falls back to the default")
	p.cfg.ReviewDefaultProfile = "bogus"
	assert.Equal(t, "full", p.autoReviewProfileFor("synchronize", "acme", "other", "carol"))
}

func autoReviewRunProfile(t *testing.T, f autoReviewFixture) string {
	t.Helper()
	runs := f.runs()
	require.Len(t, runs, 1)
	var effective runconfig.Effective
	require.NoError(t, json.Unmarshal([]byte(runs[0].EffectiveConfigJSON), &effective))
	assert.Equal(t, effective.Profile, runs[0].Profile)
	return runs[0].Profile
}

func TestAdmitAutoReviewIntentUsesTriggerProfile(t *testing.T) {
	f := liteAutoReviewFixture(t)
	f.p.cfg.OpenRouterAPIKey = "test-openrouter-key"
	require.NoError(t, f.db.SetSetting(SettingAutoReviewProfileByTrigger, `{"synchronize":"lite"}`))
	require.NoError(t, f.db.SetSetting(SettingAutoReviewLiteAuthors, "alice"))

	require.NoError(t, f.p.HandleWebhookDelivery(context.Background(), readyDelivery("synchronize", autoReviewNewHead, false)))
	waitForDetachedReviews(t, f.p)

	assert.Equal(t, runconfig.ProfileLite, autoReviewRunProfile(t, f))
	require.Len(t, f.generator.GenerateReviewCalls, 1)
	assert.Equal(t, 0, f.generator.GenerateReviewCalls[0].NRequests, "lite runs no first pass")
	assert.Equal(t, autoReviewTriggerSource, f.runs()[0].TriggerSource)
}

func TestAdmitAutoReviewIntentFallsBackToFullOutsideLiteAuthors(t *testing.T) {
	f := liteAutoReviewFixture(t)
	require.NoError(t, f.db.SetSetting(SettingAutoReviewProfileByTrigger, `{"synchronize":"lite"}`))
	require.NoError(t, f.db.SetSetting(SettingAutoReviewLiteAuthors, "bob"))

	require.NoError(t, f.p.HandleWebhookDelivery(context.Background(), readyDelivery("synchronize", autoReviewNewHead, false)))
	waitForDetachedReviews(t, f.p)

	assert.Equal(t, runconfig.ProfileFull, autoReviewRunProfile(t, f))
}

func TestWebhookSynchronizeAdmitsLiteAndSupersedesQueuedOlderHead(t *testing.T) {
	f := liteAutoReviewFixture(t)
	f.p.cfg.OpenRouterAPIKey = "test-openrouter-key"
	f.p.cfg.ReviewDefaultProfile = runconfig.ProfileLite
	require.NoError(t, f.db.SetSetting(SettingAutoReviewLiteAuthors, "*"))
	older := db.AutoReviewIntent{RepoOwner: "acme", RepoName: "example", PRNumber: 7, HeadSHA: autoReviewOldHead, Trigger: "ready_for_review"}
	_, err := f.db.EnsureAutoReviewIntent(&older, nil)
	require.NoError(t, err)

	require.NoError(t, f.p.HandleWebhookDelivery(context.Background(), readyDelivery("synchronize", autoReviewNewHead, false)))
	waitForDetachedReviews(t, f.p)

	byHead := map[string]db.AutoReviewIntent{}
	for _, intent := range f.intents(t) {
		byHead[intent.HeadSHA] = intent
	}
	assert.Equal(t, db.AutoReviewIntentSuperseded, byHead[autoReviewOldHead].Status)
	assert.Equal(t, db.AutoReviewIntentRunning, byHead[autoReviewNewHead].Status)
	assert.Equal(t, runconfig.ProfileLite, autoReviewRunProfile(t, f))
	assert.Equal(t, autoReviewNewHead, f.runs()[0].CommitSHA)
}

func TestAdmitAutoReviewIntentSkipsInsteadOfEscalatingWhenPolicyRejectsLite(t *testing.T) {
	f := newAutoReviewFixture(t, true, "*")
	require.NoError(t, f.db.SetSetting(SettingAutoReviewProfileByTrigger, `{"synchronize":"lite"}`))
	require.NoError(t, f.db.SetSetting(SettingAutoReviewLiteAuthors, "*"))

	require.NoError(t, f.p.HandleWebhookDelivery(context.Background(), readyDelivery("synchronize", autoReviewNewHead, false)))
	waitForDetachedReviews(t, f.p)

	assert.Empty(t, f.runs(), "the agent is disabled here, so lite cannot resolve; no costlier profile may run in its place")
	intents := f.intents(t)
	require.Len(t, intents, 1)
	assert.Equal(t, db.AutoReviewIntentQueued, intents[0].Status, "the head stays owed until the policy is fixed")
	assert.Contains(t, intents[0].Publication, "lite profile rejected by policy")
}

func TestDefaultReviewProfileFallsBackToFullWhenPolicyRejectsIt(t *testing.T) {
	p := newTestPoller(NewMockGitHubClient(), NewMockDatabase())
	p.cfg.AgenticReviews = true
	p.cfg.AgentModel = "claude-fable-5"
	p.cfg.ReviewDefaultProfile = "lite"
	_, policy, err := p.ReviewConfigDefaultsAndPolicy()
	require.NoError(t, err)
	assert.Equal(t, runconfig.ProfileFull, policy.DefaultProfile, "without an OpenRouter key lite cannot run, and the 40-turn ceiling rejects lite_classic")
	assert.Equal(t, "full", p.autoReviewProfileFor("synchronize", "acme", "example", "alice"))

	p.cfg.AgentMaxTurns = 120
	_, policy, err = p.ReviewConfigDefaultsAndPolicy()
	require.NoError(t, err)
	assert.Equal(t, runconfig.ProfileLiteClassic, policy.DefaultProfile, "a keyless deployment degrades lite to lite_classic, never to full")
}

func TestAdmitReviewJobsSkipsFirstPassInitForLiteOnlyBatch(t *testing.T) {
	database := NewMockDatabase()
	p := newTestPollerWithGenerator(NewMockGitHubClient(), database, NewMockReviewStorage(), nil)
	p.cfg.FirstPassProvider = "no-such-provider"
	p.cfg.AgentWallClockSec = 900
	lite := liteReviewJob(t, "run-51000000000000000000000000000010", runconfig.ProfileLite)
	full := customReviewJob(t, "run-51000000000000000000000000000011")
	full.PR.Number = 8
	full.PR.CommitSHA = "1123456789abcdef0123456789abcdef01234567"

	admitted, err := p.admitReviewJobs(context.Background(), []ReviewJob{lite})
	require.NoError(t, err)
	require.Len(t, admitted.jobs, 1)
	require.NotNil(t, admitted.svc)
	p.untrackReviewRun(lite.PR.Owner, lite.PR.Repo, lite.PR.Number, lite.RunID)

	_, err = p.admitReviewJobs(context.Background(), []ReviewJob{full})
	require.Error(t, err, "a batch that needs the first pass still fails on a broken provider")
}

func TestBuildPublishRound_CarriesProfile(t *testing.T) {
	pr := github.PullRequest{Owner: "a", Repo: "b", Number: 1}
	assert.Empty(t, BuildPublishRound(pr, payload.Payload{}, nil, nil, nil, "").ProfileFooter, "legacy sidecar")
	assert.Empty(t, BuildPublishRound(pr, payload.Payload{ReviewRun: &payload.ReviewRunInfo{Profile: "full", ProfileLabel: "Full"}}, nil, nil, nil, "").ProfileFooter)
	assert.Equal(t, "PRism Lite", BuildPublishRound(pr, payload.Payload{ReviewRun: &payload.ReviewRunInfo{Profile: "lite", ProfileLabel: "Lite"}}, nil, nil, nil, "").ProfileFooter)
	assert.Equal(t, "PRism Lite+ (custom)", BuildPublishRound(pr, payload.Payload{ReviewRun: &payload.ReviewRunInfo{Profile: "lite_plus", ProfileLabel: "Custom (based on Lite+): effort high (default medium)"}}, nil, nil, nil, "").ProfileFooter)
	assert.Equal(t, "PRism Full (custom)", BuildPublishRound(pr, payload.Payload{ReviewRun: &payload.ReviewRunInfo{Profile: "full", ProfileLabel: "Custom (based on Full): required checks off (default on)"}}, nil, nil, nil, "").ProfileFooter)
}

func TestDefaultReviewProfileFollowsDeploymentFlag(t *testing.T) {
	p := newTestPoller(NewMockGitHubClient(), NewMockDatabase())
	p.cfg.OpenRouterAPIKey = "test-openrouter-key"
	p.cfg.AgenticReviews = true
	p.cfg.AgentModel = "claude-fable-5"
	p.cfg.AgentWallClockSec = 900
	p.cfg.AgentMaxTurns = 120
	job, err := p.defaultReviewJob(github.PullRequest{Owner: "acme", Repo: "widgets", Number: 7, CommitSHA: strings.Repeat("0", 40)}, false, "poller")
	require.NoError(t, err)
	assert.Equal(t, runconfig.ProfileFull, job.Config.Effective.Profile)
	assert.True(t, job.Config.Effective.FirstPass.Enabled)

	p.cfg.ReviewDefaultProfile = "lite"
	job, err = p.defaultReviewJob(github.PullRequest{Owner: "acme", Repo: "widgets", Number: 7, CommitSHA: strings.Repeat("0", 40)}, false, "poller")
	require.NoError(t, err)
	assert.Equal(t, runconfig.ProfileLite, job.Config.Effective.Profile)
	assert.Equal(t, runconfig.EnsembleModel, job.Config.Effective.Agent.Model, "the lite model is admitted even when it is not the deployment model")
	assert.False(t, job.Config.Effective.FirstPass.Enabled)
	assert.Equal(t, runconfig.SourceDeploymentDefault, job.Config.Sources["profile"])
	_, _, err = p.ReviewConfigDefaultsAndPolicy()
	require.NoError(t, err)
}

func TestAutoReviewDegradesLiteToClassicWhenTheEnsembleCannotRun(t *testing.T) {
	f := liteAutoReviewFixture(t)
	f.p.cfg.OpenRouterAPIKey = ""
	require.NoError(t, f.db.SetSetting(SettingAutoReviewProfileByTrigger, `{"synchronize":"lite"}`))
	require.NoError(t, f.db.SetSetting(SettingAutoReviewLiteAuthors, "alice"))

	require.NoError(t, f.p.HandleWebhookDelivery(context.Background(), readyDelivery("synchronize", autoReviewNewHead, false)))
	waitForDetachedReviews(t, f.p)

	assert.Equal(t, runconfig.ProfileLiteClassic, autoReviewRunProfile(t, f), "a keyless deployment reviews with lite_classic instead of skipping or escalating")
}

func TestReviewTimeoutHoldsTheEnsembleAndItsFallback(t *testing.T) {
	lite, err := runconfig.Expand(runconfig.ProfileLite, runconfig.Effective{})
	if err != nil {
		t.Fatal(err)
	}
	assert.Equal(t, ReviewPipelineMargin+(900+900)*time.Second, reviewTimeout(lite),
		"a large PR's ensemble and its sequential lite_classic fallback both fit the lease")
}

func TestAgentBudgetSecondsCountsSizeTiersAndFallback(t *testing.T) {
	assert.Equal(t, 900+900, AgentBudgetSeconds(runconfig.ProfileLite, 360), "a lite run may use the largest tier, then its fallback's")
	assert.Equal(t, 900, AgentBudgetSeconds(runconfig.ProfileLiteClassic, 300))
	assert.Equal(t, 420, AgentBudgetSeconds(runconfig.ProfileLiteClassic, 420), "a caller-chosen wall clock stands")
	assert.Equal(t, 600, AgentBudgetSeconds("", 600), "an unknown profile keeps the run's own wall clock")
}

func TestReviewLeaseMatchesTheRunTimeout(t *testing.T) {
	p := newTestPoller(&MockGitHubClient{}, &MockDatabase{})
	lite, err := runconfig.Expand(runconfig.ProfileLite, runconfig.Effective{})
	if err != nil {
		t.Fatal(err)
	}
	assert.Equal(t, p.reviewTimeout(lite), p.ReviewLease(runconfig.ProfileLite, lite.Agent.WallClockSeconds),
		"the health budget is the lease, allowances included")
}
