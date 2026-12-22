package service

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"pr-review-server/pkg/reviewer/gitsafe"
	"pr-review-server/pkg/reviewer/heal"
	"pr-review-server/pkg/reviewer/llm"
	"pr-review-server/pkg/reviewer/payload"
	"pr-review-server/pkg/reviewer/runconfig"
	"pr-review-server/pkg/reviewer/tickets"
	"pr-review-server/pkg/reviewer/types"
)

// DefaultAgentModel is the Claude model used when AgentConfig.Model is empty.
const DefaultAgentModel = "claude-opus-4-8"

// DefaultAgentEffort is the reasoning effort used when AgentConfig.Effort is
// empty. Kept at the historical hardcoded value for both backends.
const DefaultAgentEffort = "medium"

// DefaultAgentPrepBudget bounds everything before the agent CLI spawns: the
// cache clone or fetch, the worktree checkout, the diff parse, gates and bug
// memory. It is separate from WallClock so a slow clone can never eat the
// agent's thinking time. Sized for a cold full clone of a large monorepo.
const DefaultAgentPrepBudget = 4 * time.Minute

// ErrCloneTimeout is wrapped into the error when the prep budget expires
// before the agent spawns; the run's terminal code is derived from it.
var ErrCloneTimeout = errors.New("clone_timeout")

// ErrCloneFailed is wrapped when the repository cannot be cloned or checked
// out, so the run failed before any model was called.
var ErrCloneFailed = errors.New("clone")

// ErrAgentWallClockTimeout is wrapped when the agent's wall-clock deadline expires.
var ErrAgentWallClockTimeout = errors.New("wall-clock timeout")

// AgentConfig holds runtime knobs for a single agent-review invocation.
type AgentConfig struct {
	// SharedCheckout is a worktree of the PR head prepared by the caller (see
	// PrepareSharedCheckout) for several read-only runs of one review. When
	// set, the run neither clones nor removes it.
	SharedCheckout string
	// Invocation numbers this agent run within its review (1-based); an
	// ensemble runs several, and each needs its own attempt record.
	Invocation   int
	Attempt      int
	CloneRootDir string        // parent dir for per-invocation clones
	LogsDir      string        // parent dir for raw stream-json logs
	WallClock    time.Duration // hard wall-clock timeout for the agent subprocess, measured from spawn
	// CappedDiffWallClock replaces WallClock when a lite prompt's inlined diff
	// was cut at the cap (zero or smaller than WallClock = no change).
	CappedDiffWallClock time.Duration
	// SizeWallClock, when set, is the wall clock for a lite prompt's diff of
	// the given changed lines; a larger value replaces WallClock.
	SizeWallClock     func(changedLines int) time.Duration
	PrepBudget        time.Duration // clone through prompt build; zero = DefaultAgentPrepBudget
	MaxTurns          int           // abort after this many backend-specific turn-budget units
	GitHubToken       string        // optional; HTTPS clone auth
	Backend           string        // claude (default) or openrouter
	Model             string        // backend model id; defaults according to Backend
	Effort            string        // backend reasoning effort; defaults to DefaultAgentEffort
	AnthropicAPIKey   string        // frozen optional credential; OAuth via HOME remains supported
	OpenRouterAPIKey  string        // frozen deployment credential; injected into the Codex child environment
	OpenRouterBaseURL string        // optional OpenRouter API root; used only by the openrouter backend

	// PRTitle, PRBody and LinkedTickets give the agent the author's stated
	// intent (see pkg/reviewer/tickets). All optional; empty values add
	// nothing to the prompt.
	PRTitle       string
	PRBody        string
	LinkedTickets []tickets.Ticket

	// BugMemory is the optional pattern library (nil = feature off). The
	// matcher excludes entries sourced from the PR under review; see
	// bugmemory.go.
	BugMemory *BugMemoryLibrary

	// PriorFindings is what PRism already raised on this PR (AGENT_PRIOR_FINDINGS);
	// empty leaves the prompt unchanged. See priorfindings.go.
	PriorFindings []PriorFinding

	// Tools is the Claude tool allowlist (empty = runconfig.DefaultTools).
	Tools string
	// Prompt selects the prompt shape: runconfig.PromptPipeline (default,
	// first-pass claims plus the agent's own pass) or one of the lite prompts,
	// which inline the diff and run without gates or required checks.
	Prompt string
	// SkipGates leaves the mechanical gates (and therefore required checks)
	// out of the run; the lite profile sets it.
	SkipGates bool
	// CollectCitedFiles reads every file the findings cite from the worktree
	// before it is removed, for callers that fetched no file context.
	CollectCitedFiles bool
	// APIDiff is the GitHub API diff already fetched for the run; the lite
	// prompt falls back to it when the worktree diff cannot be produced.
	APIDiff string

	// BasePin, when set, reviews against a per-PR clone that holds nothing
	// newer than the PR, origin/<base> pinned at the PR's own base (see
	// cloneForAgentPinned). Merged PRs and benchmarks over historical PRs
	// set it; nil uses the shared cache that tracks the live base.
	BasePin *BasePin

	// RequiredChecks converts fired gates + matched memory entries into
	// forced-choice checks the agent must answer with evidence, enforced
	// deterministically post-parse (see checks.go). Off by default; when off
	// the prompt and outputs are byte-identical to a checkless run.
	RequiredChecks bool

	// FailureLogSink, when non-nil, is called synchronously with the raw
	// stream-json log path after a failed run, before the error returns —
	// LogsDir is ephemeral, so this is the log's only path off the instance.
	FailureLogSink func(logPath string)

	LogSink     func(logPath, stage string, invocation int, outcome string)
	RecordSpans bool

	// AttemptObserver receives a started event immediately before Spawn and one
	// terminal event afterward under the same natural key. Clone and prompt-build
	// failures emit nothing because execution never reached a provider attempt;
	// ErrProviderAttemptAborted prevents the spawn entirely.
	AttemptObserver ProviderAttemptObserver
}

// AgentReview is the result of a successful agent run.
type AgentReview struct {
	Comments []types.LineComment // the agent's own findings (disposition entries removed)
	Gates    []types.LineComment // mechanical gate findings (advisory, provenance "mechanical")
	// FirstPassActive is the first-pass claims that stay active under the
	// retention policy (see ApplyDispositions); the caller merges it as the
	// first-pass set. Records is everything else the review keeps inactive.
	FirstPassActive []types.LineComment
	Records         []types.LineComment
	BugMemory       BugMemoryMatch // which memory entries were injected/excluded (telemetry)
	// PriorShown is how many earlier findings the prompt listed and
	// PriorRefs what the agent's prior_id and relates_to resolved to.
	PriorShown int
	PriorRefs  PriorRefResolution

	// Checks and CheckFindings carry the required-check enforcement output
	// (see checks.go): funnel telemetry, and the deterministic escalations
	// the caller merges as a lower-priority FindingSet. Both are zero-valued
	// when the feature is off.
	Checks        RequiredCheckTelemetry
	CheckFindings []types.LineComment

	RawFinal string // the agent's final result text (pre-parse, for debugging)
	// ParseFallback is true when the final text was not findings JSON even
	// after healing, so Comments holds it as a single SUMMARY entry.
	ParseFallback bool
	CloneDir      string // path to the per-invocation clone (kept for inspection)
	LogPath       string // where the raw stream-json was written (removed by then — /tmp hygiene)

	// Model verification: Claude reports the serving model in init + assistant
	// events. Codex JSONL does not, so OpenRouter reports its exact pinned
	// request model. ModelFallback means a reported model did not satisfy the
	// request — the review still publishes, but callers surface it loudly.
	RequestedModel string
	ServedModel    string
	// ObservedServedModels preserves every model identity reported by the
	// provider stream, including mid-run switches.
	ObservedServedModels []string
	ModelFallback        bool
	Backend              string
	Effort               string
	AssistantTurns       int
	BudgetUnitsUsed      int
	// DurationMS is the agent subprocess alone, spawn to exit; PrepDurationMS
	// is everything before the spawn (clone, diff parse, gates, bug memory).
	DurationMS     int64
	PrepDurationMS int64
	// CostUSD and the token counts are the provider-reported usage from the
	// CLI result event; zero when the backend does not report them.
	CostUSD               float64
	InputTokens           int64
	CachedInputTokens     int64
	OutputTokens          int64
	ReasoningOutputTokens int64
	ToolCalls             int
	Spans                 []payload.Span
	DroppedFindings       []types.LineComment
	// DiffSource is "git" or "api" for prompts that inline the diff, "" otherwise.
	DiffSource string
	// Scope is the base the diff was taken against and the paths left out as
	// inherited from it; nil when the worktree diff was unavailable.
	Scope *payload.ReviewScope
	// CitedFileContents holds the worktree content of every file the findings
	// cite, when AgentConfig.CollectCitedFiles is set.
	CitedFileContents map[string]string
	// GatesStartedAt/GatesDurationMS time the mechanical-gates run inside the
	// agent stage; GatesStartedAt is zero when gates were skipped (no diff).
	GatesStartedAt   time.Time
	GatesDurationMS  int64
	CloneStartedAt   time.Time
	CloneDurationMS  int64
	DiffStartedAt    time.Time
	DiffDurationMS   int64
	PromptStartedAt  time.Time
	PromptDurationMS int64
	// ServingModelVerified is true only when the agent stream explicitly
	// reported the model that served the request. Codex/OpenRouter currently
	// pins the requested model but does not expose the routed model in JSONL.
	ServingModelVerified bool
}

// Spawner abstracts secure subprocess creation so tests can stub the agent
// CLI. The environment slice is complete; implementations must not inherit
// the server process environment. Processes must honor the SpawnedProcess
// stderr contract; callers read stderr via collectStderr.
type Spawner interface {
	SpawnWithEnv(ctx context.Context, name string, args []string, dir string, environment []string) (SpawnedProcess, error)
}

// SpawnedProcess is what a Spawner returns.
type SpawnedProcess interface {
	Stdout() io.Reader
	// Stderr is everything the process writes to stderr. Reads may block while
	// the process runs, but once Wait has returned the reader must hold the
	// complete output and reach EOF without blocking. A live pipe satisfies
	// this only when drained concurrently, which collectStderr does.
	Stderr() io.Reader
	Wait() error
	Kill() error
}

func readAllString(r io.Reader) string {
	b, _ := io.ReadAll(r)
	return string(b)
}

// collectStderr drains proc's stderr in the background so a Spawner that
// hands back a live pipe cannot stall the child, or Wait, on a full pipe
// buffer. Call the returned function after Wait for the complete output.
func collectStderr(proc SpawnedProcess) func() string {
	ch := make(chan string, 1)
	go func() { ch <- readAllString(proc.Stderr()) }()
	return func() string { return <-ch }
}

// RunAgentReview clones the PR branch, spawns the configured agent CLI, parses
// its JSONL output, and returns the assembled markdown. On any failure
// (clone error, timeout, turn-cap hit, non-zero exit) it returns a descriptive
// error — caller is expected to surface it loud.
//
// defaultBranch is the name of the PR's base branch (e.g. "master") — used
// for the initial clone. The PR's head commit is then fetched via the
// `pull/<N>/head` refspec and checked out.
func RunAgentReview(
	ctx context.Context,
	agentCfg AgentConfig,
	spawner Spawner,
	owner, repo, defaultBranch string,
	prNumber int,
	commitSHA string,
	geminiComments []types.LineComment,
) (review *AgentReview, returnErr error) {
	if agentCfg.MaxTurns <= 0 {
		return nil, errors.New("agent: MaxTurns must be > 0")
	}
	if agentCfg.WallClock <= 0 {
		return nil, errors.New("agent: WallClock must be > 0")
	}
	runtime, err := resolveAgentRuntime(agentCfg)
	if err != nil {
		return nil, err
	}

	if err := os.MkdirAll(agentCfg.CloneRootDir, 0o755); err != nil {
		return nil, fmt.Errorf("agent: create clone root: %w", err)
	}
	if err := os.MkdirAll(agentCfg.LogsDir, 0o755); err != nil {
		return nil, fmt.Errorf("agent: create logs dir: %w", err)
	}

	// Parallel runs of one PR start within the same clock tick on some
	// platforms, so the invocation and a random suffix keep their paths apart.
	slug := fmt.Sprintf("%s__%s__pr%d__i%d__%d_%s", owner, repo, prNumber, agentCfg.invocation(), time.Now().UnixNano(), randomSuffix())
	cloneDir := filepath.Join(agentCfg.CloneRootDir, slug)
	logPath := filepath.Join(agentCfg.LogsDir, slug+".jsonl")

	logPrefix := fmt.Sprintf("[AGENT %s/%s#%d]", owner, repo, prNumber)
	log.Printf("%s starting (clone=%s, log=%s, wall_clock=%s, max_turns=%d, gemini_comments=%d)",
		logPrefix, cloneDir, logPath, agentCfg.WallClock, agentCfg.MaxTurns, len(geminiComments))

	// Prep (clone, diff, gates, bug memory) and the agent subprocess run on
	// separate budgets, so WallClock means agent time as the evals measure it.
	// The one-time cache init (a complete clone) runs under the caller's
	// context instead: under the prep budget, a clone that cannot finish in
	// time would be deleted and retried from scratch on every review.
	prepStart := time.Now()
	var cloneStartedAt time.Time
	var cloneDurationMS int64
	if agentCfg.SharedCheckout == "" {
		cloneStartedAt = prepStart.UTC()
	}
	if agentCfg.SharedCheckout != "" {
		cloneDir = agentCfg.SharedCheckout
	} else if agentCfg.BasePin != nil {
		// A pinned review never touches the shared cache: that clone holds
		// the live base, which is what the pin keeps out.
		if err := warmPinnedCache(ctx, agentCfg.CloneRootDir, owner, repo, defaultBranch, prNumber, commitSHA, agentCfg.GitHubToken, *agentCfg.BasePin); err != nil {
			log.Printf("%s pinned cache init FAILED after %s: %v", logPrefix, time.Since(prepStart), err)
			return nil, fmt.Errorf("agent: %w: %w", ErrCloneFailed, err)
		}
	} else if _, err := ensureAgentCache(ctx, agentCfg.CloneRootDir, owner, repo, defaultBranch, agentCfg.GitHubToken, logPrefix); err != nil {
		log.Printf("%s cache init FAILED after %s: %v", logPrefix, time.Since(prepStart), err)
		return nil, fmt.Errorf("agent: %w: %w", ErrCloneFailed, err)
	}
	prepBudget := agentCfg.PrepBudget
	if prepBudget <= 0 {
		prepBudget = DefaultAgentPrepBudget
	}
	prepCtx, cancelPrep := context.WithTimeout(ctx, prepBudget)
	defer cancelPrep()

	cleanupClone := func() error { return nil }
	if agentCfg.SharedCheckout == "" {
		cleanupClone, err = cloneForAgent(prepCtx, agentCfg.CloneRootDir, cloneDir, owner, repo, defaultBranch, prNumber, commitSHA, agentCfg.GitHubToken, agentCfg.BasePin)
	}
	if err != nil {
		log.Printf("%s clone FAILED after %s: %v", logPrefix, time.Since(prepStart), err)
		if prepCtx.Err() == context.DeadlineExceeded {
			return nil, fmt.Errorf("agent: %w: prep budget (%s) exhausted during clone: %v", ErrCloneTimeout, prepBudget, err)
		}
		return nil, fmt.Errorf("agent: %w: %w", ErrCloneFailed, err)
	}
	var finalizeLog func()
	// Registered before cleanupClone so LIFO defer order releases the worktree before uploading transcripts.
	defer func() {
		if finalizeLog != nil {
			finalizeLog()
		}
	}()
	// Remove the per-run worktree once we're done with it. On Cloud Run the
	// clones live on /tmp (= memory), so leaking a per-review worktree on
	// every successful run would OOM the instance after a handful of large-
	// repo reviews.
	defer func() {
		if cerr := cleanupClone(); cerr != nil {
			log.Printf("%s WARN: worktree cleanup failed: %v", logPrefix, cerr)
		}
	}()
	if !cloneStartedAt.IsZero() {
		cloneDurationMS = time.Since(cloneStartedAt).Milliseconds()
	}
	log.Printf("%s clone ok (%s) at %s", logPrefix, time.Since(prepStart), cloneDir)

	// Parse the PR diff once; the same []diffFile feeds both the mechanical
	// gates and the bug-memory matcher, so offline dry-runs of either are
	// predictive of production behavior.
	diffStartedAt := time.Now().UTC()
	scope := reviewScopeForWorktree(prepCtx, cloneDir, owner+"/"+repo, agentCfg.GitHubToken, defaultBranch, logPrefix)
	diffFiles := scopedDiffFiles(prepCtx, cloneDir, defaultBranch, agentCfg.GitHubToken, owner+"/"+repo, agentCfg.APIDiff, scope)
	var reviewCtx *reviewContext
	if !runconfig.AgentShellEnabled() {
		reviewCtx = ensureReviewContext(prepCtx, cloneDir, defaultBranch, agentCfg.APIDiff, scope, logPrefix)
	}
	diffDurationMS := time.Since(diffStartedAt).Milliseconds()

	// Mechanical gates: cheap deterministic checks over the diff + worktree.
	// Their findings go into the prompt (the agent must address each) AND are
	// returned for the reconciliation merge, so they survive dismissal.
	var gates []types.LineComment
	var gatesStartedAt time.Time
	var gatesDurationMS int64
	if diffFiles != nil && !agentCfg.SkipGates {
		gatesStartedAt = time.Now().UTC()
		gates = RunMechanicalGates(prepCtx, cloneDir, diffFiles)
		gatesDurationMS = time.Since(gatesStartedAt).Milliseconds()
		if agentCfg.RecordSpans {
			for i := range gates {
				gates[i].LineageID = types.FormatLineageID("gates", agentCfg.invocation(), agentCfg.attempt(), i+1)
			}
		}
	}
	if len(gates) > 0 {
		log.Printf("%s mechanical gates fired: %d", logPrefix, len(gates))
	}

	// Bug memory: patterns from this deployment's past bugs, matched to the
	// touched areas. Entries sourced from this exact PR are excluded by the
	// matcher (structural leave-one-out).
	promptStartedAt := time.Now().UTC()
	memEntries, memMatch := MatchBugMemory(agentCfg.BugMemory, diffFiles, owner, repo, prNumber)
	if len(memMatch.Matched) > 0 || len(memMatch.Excluded) > 0 {
		log.Printf("%s bug memory: injected=%v excluded_leakage=%v (version %s)",
			logPrefix, memMatch.Matched, memMatch.Excluded, memMatch.Version)
	}

	// Required checks: forced-choice questions derived from the gates and
	// memory entries above, answered in the findings JSON and enforced
	// post-parse. Feature-gated; an empty list leaves the prompt unchanged.
	var checks []RequiredCheck
	if agentCfg.RequiredChecks && !agentCfg.SkipGates {
		checks = BuildRequiredChecks(gates, memEntries, diffFiles)
	}
	if len(checks) > 0 {
		ids := make([]string, len(checks))
		for i, c := range checks {
			ids[i] = c.ID
		}
		log.Printf("%s required checks issued: %v", logPrefix, ids)
	}

	prContext := prContextSection(agentCfg.PRTitle, agentCfg.PRBody, agentCfg.LinkedTickets) + scopeNote(scope, defaultBranch, reviewCtx)
	claims := firstPassClaims(CommentsInScope(geminiComments, scope))
	var prompt, diffSource string
	wallClock := agentCfg.WallClock
	if isLitePrompt(agentCfg.Prompt) {
		rendered := renderedDiff(prepCtx, cloneDir, defaultBranch, agentCfg.APIDiff, scope, reviewCtx)
		diffSource = rendered.Source
		if diffSource == diffSourceAPI {
			log.Printf("%s worktree diff unavailable; inlining the API diff instead", logPrefix)
		}
		if rendered.Truncated {
			log.Printf("%s inlined diff truncated at %d chars (source=%s)", logPrefix, diffInlineLimit, diffSource)
		}
		wallClock = liteWallClock(agentCfg, rendered)
		if wallClock != agentCfg.WallClock {
			log.Printf("%s diff changes %d lines; agent wall clock %s", logPrefix, rendered.ChangedLines, wallClock)
		}
		prompt = buildLitePrompt(agentCfg.Prompt, defaultBranch, rendered, prContext, memEntries, agentCfg.PriorFindings)
	} else {
		prompt, err = buildAgentPromptContent(defaultBranch, diffFiles, prContext, claims, gates, memEntries, checks, agentCfg.PriorFindings, reviewCtx)
		if err != nil {
			return nil, fmt.Errorf("agent: build prompt: %w", err)
		}
	}

	args := runtime.argsWithToolsAndSchema(prompt, agentCfg.Tools, liteJSONSchema(agentCfg.Prompt))
	readable := []string{cloneDir}
	if reviewCtx != nil && reviewCtx.Dir != "" {
		readable = append(readable, reviewCtx.Dir)
	}
	args, err = runtime.confinedTo(args, readable...)
	if err != nil {
		return nil, err
	}
	promptDurationMS := time.Since(promptStartedAt).Milliseconds()

	prepDuration := time.Since(prepStart)
	if prepCtx.Err() == context.DeadlineExceeded {
		return nil, fmt.Errorf("agent: %w: prep budget (%s) exhausted before spawn (prep took %s)", ErrCloneTimeout, prepBudget, prepDuration)
	}
	cancelPrep()

	// Log the argv without the full prompt (too big; promptAgentReview is static
	// and the comment list is in geminiComments count above).
	log.Printf("%s spawning %s after %s of prep (backend=%s, model=%s, effort=%s, prompt_chars=%d)",
		logPrefix, runtime.command, prepDuration, runtime.backend, runtime.model, runtime.effort, len(prompt))

	credentialKey, credentialValue := "ANTHROPIC_API_KEY", agentCfg.AnthropicAPIKey
	if runtime.backend == AgentBackendOpenRouter {
		credentialKey, credentialValue = "OPENROUTER_API_KEY", agentCfg.OpenRouterAPIKey
	}
	childEnv, cleanupEnv, err := agentChildEnvironment(os.Environ(), credentialKey, credentialValue)
	if err != nil {
		return nil, fmt.Errorf("agent: child environment: %w", err)
	}
	defer cleanupEnv()
	agentStartedAt := time.Now().UTC()
	turnBudgetUnit, turnBudgetVersion := runconfig.TurnBudgetSemantics(runtime.backend)
	startedEvent := ProviderAttemptEvent{
		Stage: "agent", InvocationNumber: agentCfg.invocation(), AttemptNumber: agentCfg.attempt(),
		Provider: agentProviderName(runtime.backend), Backend: runtime.backend,
		RequestedModel: runtime.model, ResolvedModel: runtime.model, Effort: runtime.effort,
		TurnBudgetUnit: turnBudgetUnit, TurnBudgetVersion: turnBudgetVersion,
		StartedAt: &agentStartedAt, Status: "started", MatcherVersion: "v1",
	}
	if observerErr := observeProviderAttempt(agentCfg.AttemptObserver, startedEvent); errors.Is(observerErr, ErrProviderAttemptAborted) {
		return nil, fmt.Errorf("agent: %w", observerErr)
	}
	// The agent wall clock starts here, at the spawn, after the observer's
	// synchronous ledger write; the completion event reads agentStartedAt by
	// reference, so re-stamping it keeps DurationMS spawn-to-exit as well.
	runCtx, cancel := context.WithTimeout(ctx, wallClock)
	defer cancel()
	agentStartedAt = time.Now().UTC()
	proc, err := spawner.SpawnWithEnv(runCtx, runtime.command, args, cloneDir, childEnv)
	if err != nil {
		log.Printf("%s spawn FAILED: %v", logPrefix, err)
		completedAt := time.Now().UTC()
		startedEvent.CompletedAt = &completedAt
		startedEvent.DurationMS = completedAt.Sub(agentStartedAt).Milliseconds()
		startedEvent.Status = "failed"
		startedEvent.StopReason, startedEvent.ErrorCode = agentAttemptFailure(err, runCtx)
		if runCtx.Err() == nil {
			startedEvent.StopReason = "spawn_error"
			startedEvent.ErrorCode = "spawn_failed"
		}
		startedEvent.ErrorSummary = err.Error()
		_ = observeProviderAttempt(agentCfg.AttemptObserver, startedEvent)
		return nil, fmt.Errorf("agent: spawn %s: %w", runtime.command, err)
	}
	proc = redactChildOutput(proc, childEnv, agentCfg.GitHubToken)
	log.Printf("%s %s spawned, streaming output to %s", logPrefix, runtime.command, logPath)
	var agentCompletedAt time.Time
	var parseResult *agentParseResult
	defer func() {
		completedAt := agentCompletedAt
		if completedAt.IsZero() {
			completedAt = time.Now().UTC()
		}
		event := ProviderAttemptEvent{
			Stage: "agent", InvocationNumber: agentCfg.invocation(), AttemptNumber: agentCfg.attempt(),
			Provider: agentProviderName(runtime.backend), Backend: runtime.backend,
			RequestedModel: runtime.model, ResolvedModel: runtime.model, Effort: runtime.effort,
			TurnBudgetUnit: turnBudgetUnit, TurnBudgetVersion: turnBudgetVersion,
			StartedAt: &agentStartedAt, CompletedAt: &completedAt,
			DurationMS: completedAt.Sub(agentStartedAt).Milliseconds(),
			Status:     "completed", StopReason: "completed", MatcherVersion: "v1",
		}
		if parseResult != nil {
			event.AssistantTurns = parseResult.assistantTurns
			event.BudgetUnitsUsed = parseResult.budgetUnits
			event.InputTokens, event.OutputTokens = parseResult.inputTokens, parseResult.outputTokens
			event.CachedInputTokens = parseResult.cachedInputTokens
			event.ReasoningOutputTokens = parseResult.reasoningOutputTokens
			event.TotalTokens = parseResult.inputTokens + parseResult.outputTokens
			event.CostUSD = parseResult.costUSD
			event.ToolCalls = parseResult.toolCalls
			event.SubSpans = append([]payload.Span(nil), parseResult.spans...)
			event.ObservedServedModels = append([]string(nil), parseResult.servedModels...)
			event.PrimaryServedModel, event.ServedModelSource, event.ServingModelVerified,
				event.Fallback, event.FallbackReason = agentServingMetadata(runtime, parseResult.servedModels)
		}
		if review != nil {
			event.AssistantTurns = review.AssistantTurns
			event.BudgetUnitsUsed = review.BudgetUnitsUsed
			event.ObservedServedModels = append([]string(nil), review.ObservedServedModels...)
			event.PrimaryServedModel = review.ServedModel
			event.ServingModelVerified = review.ServingModelVerified
			event.Fallback = review.ModelFallback
			if review.ServingModelVerified {
				event.ServedModelSource = "stream"
			} else if review.ServedModel != "" {
				event.ServedModelSource = "pinned_request"
			}
			if review.ModelFallback {
				event.FallbackReason = "observed served model did not match requested model"
			}
		}
		if returnErr != nil {
			event.Status = "failed"
			event.StopReason, event.ErrorCode = agentAttemptFailure(returnErr, runCtx)
			event.ErrorSummary = returnErr.Error()
		} else if review == nil {
			// A panic after Spawn runs defers with both named returns still nil.
			// Preserve the panic while ensuring durable telemetry cannot claim a
			// provider invocation completed successfully without a result.
			event.Status = "failed"
			event.StopReason = "panic"
			event.ErrorCode = "execution_panicked"
			event.ErrorSummary = "agent execution panicked before producing a result"
		}
		_ = observeProviderAttempt(agentCfg.AttemptObserver, event)
	}()

	stderrOutput := collectStderr(proc)
	logFile, err := os.Create(logPath)
	if err != nil {
		_ = proc.Kill()
		_ = proc.Wait()
		return nil, fmt.Errorf("agent: create log: %w", err)
	}
	defer func() {
		_ = logFile.Sync()
		_ = logFile.Close()
	}()

	logOutcome := "failed"
	finalizeLog = func() {
		if logOutcome != "completed" && errors.Is(ctx.Err(), context.Canceled) {
			logOutcome = "cancelled"
		}
		finishAgentLog(agentCfg, logPath, "agent", agentCfg.invocation(), logOutcome)
	}

	// Stream stdout: tee to log file and parse turn-by-turn.
	var parseErr error
	parseResult, parseErr = runtime.parseStream(proc, logFile, agentCfg.MaxTurns)

	waitErr := proc.Wait()
	agentCompletedAt = time.Now().UTC()
	stderrBuf := stderrOutput()
	usage := fmt.Sprintf("assistant_turns=%d budget_units=%d sub_agent_turns=%d tool_calls=%d", parseResult.assistantTurns, parseResult.budgetUnits, parseResult.subAgentTurns, parseResult.toolCalls)

	// Failure messages below feed the run's error_summary, which the API now
	// exposes; scrub the provider credential from quoted subprocess output in
	// case the CLI ever echoes it.
	redact := func(s string) string { return truncate(redactToken(s, credentialValue), 1000) }

	if parseErr != nil && strings.Contains(parseErr.Error(), "max-turns") {
		return nil, fmt.Errorf("agent: %w (%s; stderr: %s)", parseErr, usage, redact(stderrBuf))
	}

	if runCtx.Err() == context.DeadlineExceeded {
		return nil, fmt.Errorf("agent: %w (%s; %s; stderr: %s)",
			ErrAgentWallClockTimeout, wallClock, usage, redact(stderrBuf))
	}

	if parseErr != nil {
		return nil, fmt.Errorf("agent: %w (%s; stderr: %s)", parseErr, usage, redact(stderrBuf))
	}

	// The stream error outranks the exit status: the CLI reports API failures
	// (quota, auth, overload) as a structured result event and then exits
	// non-zero, so checking waitErr first would collapse every provider-side
	// failure into a generic process-exit error. The check also gates the
	// exit-0 case, where the error text would otherwise publish as a
	// "successful" SUMMARY review.
	if parseResult.streamErr != "" {
		return nil, fmt.Errorf("agent: CLI reported error in stream: %s (%s; exit: %v; stderr: %s)",
			redact(parseResult.streamErr), usage, waitErr, redact(stderrBuf))
	}

	if waitErr != nil {
		return nil, fmt.Errorf("agent: %s exited with error: %w (%s; stream: %s; stderr: %s)",
			runtime.command, waitErr, usage, redact(parseResult.diagnostic()), redact(stderrBuf))
	}

	if parseResult.finalOutput == "" {
		log.Printf("%s %s finished with no final result (%s)", logPrefix, runtime.command, usage)
		return nil, fmt.Errorf("agent: no final result emitted (%s; stream: %s; stderr: %s)",
			usage, redact(parseResult.diagnostic()), redact(stderrBuf))
	}

	// A lite agent that never ran a command or opened a file reviewed the
	// inlined diff alone; the audit's false positives all came from such runs.
	if parseResult.toolCalls == 0 && runconfig.LitePrompt(agentCfg.Prompt) && runconfig.LiteHygieneEnabled() {
		log.Printf("%s %s finished without executing any tool (%s)", logPrefix, runtime.command, usage)
		return nil, fmt.Errorf("agent: lite run executed no tool, so it read nothing beyond the prompt (%s; stderr: %s)",
			usage, redact(stderrBuf))
	}

	comments, parseErr := parseAgentJSON(parseResult.finalOutput)
	if parseErr != nil {
		log.Printf("%s final output is not valid JSON (%v); wrapping as SUMMARY", logPrefix, parseErr)
		comments = []types.LineComment{{
			FilePath:    "SUMMARY",
			LineNumber:  0,
			CommentBody: parseResult.finalOutput,
		}}
	} else if agentCfg.RecordSpans {
		idx := 0
		for i := range comments {
			if comments[i].FilePath == "SUMMARY" || comments[i].FilePath == checkFilePath || comments[i].Disposition != nil {
				continue
			}
			idx++
			comments[i].LineageID = types.FormatLineageID("agent", agentCfg.invocation(), agentCfg.attempt(), idx)
		}
	}

	// Required-check enforcement must run here, while the worktree still
	// exists — the evidence validator stats cited paths against it. A parse
	// failure above means no CHECK answers survive, so every issued check
	// escalates as unanswered (the safe default).
	var checkTel RequiredCheckTelemetry
	var checkFindings []types.LineComment
	if len(checks) > 0 {
		var answers []CheckAnswer
		comments, answers = ParseCheckAnswers(comments)
		diffPaths := make([]string, len(diffFiles))
		for i, f := range diffFiles {
			diffPaths[i] = f.Path
		}
		comments, gates, checkFindings, checkTel = EnforceRequiredChecks(checks, answers, comments, gates, diffPaths, cloneDir)
		if agentCfg.RecordSpans {
			for i := range checkFindings {
				checkFindings[i].LineageID = types.FormatLineageID("required_checks", agentCfg.invocation(), agentCfg.attempt(), i+1)
			}
		}
		log.Printf("%s required checks: issued=%d answered=%d violated=%d evidence_ok=%d escalated=%d",
			logPrefix, checkTel.ChecksIssued, checkTel.ChecksAnswered, checkTel.ChecksViolated,
			checkTel.ChecksEvidenceOK, len(checkFindings))
	}
	NormalizeAgentLifecycleFields(comments)
	evidencePaths := make([]string, len(diffFiles))
	for i, f := range diffFiles {
		evidencePaths[i] = f.Path
	}
	comments, firstPassActive, records := ApplyDispositionsWithEvidenceRefs(comments, claims, evidenceRefResolves(evidencePaths, cloneDir))
	priorRefs := ResolvePriorRefs(comments, agentCfg.PriorFindings)
	priorShown := len(visiblePriors(agentCfg.PriorFindings))
	if priorShown > 0 || priorRefs.Unlisted > 0 {
		log.Printf("%s prior findings: shown=%d prior_ids=%d related=%d unlisted=%d duplicate=%d",
			logPrefix, priorShown, priorRefs.PriorIDs, priorRefs.Related, priorRefs.Unlisted, priorRefs.Duplicate)
	}

	// Fallback if ANY served model fails to match — a transient fallback
	// that recovers mid-run still ran turns on the wrong model. ServedModel
	// reports the offender (or the primary model on a clean run).
	servedModel := ""
	modelFallback := false
	if len(parseResult.servedModels) > 0 {
		servedModel = parseResult.servedModels[0]
	} else if !runtime.reportsServingModel {
		// Codex's stable JSONL schema does not expose the response model. The
		// OpenRouter backend pins one exact model slug and does not configure a
		// model fallback list, so report that request while keeping the
		// telemetry limitation explicit in logs.
		servedModel = runtime.model
		log.Printf("%s serving model not present in %s stream; using pinned request model %s",
			logPrefix, runtime.command, runtime.model)
	} else {
		// Fail-open for a monitoring feature: make a silent regression in
		// the CLI's model reporting visible in logs.
		log.Printf("%s WARNING: stream reported no serving model — fallback detection skipped", logPrefix)
	}
	for _, m := range parseResult.servedModels {
		if !modelMatches(runtime.model, m) {
			servedModel = m
			modelFallback = true
			break
		}
	}
	if modelFallback {
		log.Printf("%s WARNING: MODEL FALLBACK: requested=%s served=%s (all seen: %v) — review ran on the wrong model",
			logPrefix, runtime.model, servedModel, parseResult.servedModels)
	}

	var citedFiles map[string]string
	if agentCfg.CollectCitedFiles {
		citedFiles = readCitedFiles(cloneDir, comments)
	}

	agentDuration := agentCompletedAt.Sub(agentStartedAt)
	log.Printf("%s complete in %s agent + %s prep (%s, comments=%d, model=%s, cost_usd=%.4f)",
		logPrefix, agentDuration, prepDuration, usage, len(comments), servedModel, parseResult.costUSD)

	var inScopeComments, inScopeRecords, droppedFindings []types.LineComment
	if agentCfg.RecordSpans {
		var droppedComments, droppedRecords []types.LineComment
		inScopeComments, droppedComments = SplitCommentsInScope(comments, scope)
		inScopeRecords, droppedRecords = SplitCommentsInScope(records, scope)
		for _, d := range append(droppedComments, droppedRecords...) {
			if d.FilePath == "SUMMARY" || d.FilePath == checkFilePath {
				continue
			}
			d.AppendLineageEvent("scope_filter", types.LineageActionDropped, "inherited_path")
			droppedFindings = append(droppedFindings, d)
		}
	} else {
		inScopeComments = CommentsInScope(comments, scope)
		inScopeRecords = CommentsInScope(records, scope)
	}

	logOutcome = "completed"
	return &AgentReview{
		ParseFallback:         parseErr != nil,
		Comments:              inScopeComments,
		FirstPassActive:       firstPassActive,
		Records:               inScopeRecords,
		DroppedFindings:       droppedFindings,
		Gates:                 gates,
		BugMemory:             memMatch,
		PriorShown:            priorShown,
		PriorRefs:             priorRefs,
		Checks:                checkTel,
		CheckFindings:         checkFindings,
		RawFinal:              parseResult.finalOutput,
		CloneDir:              cloneDir,
		LogPath:               logPath,
		RequestedModel:        runtime.model,
		ServedModel:           servedModel,
		ObservedServedModels:  append([]string(nil), parseResult.servedModels...),
		ModelFallback:         modelFallback,
		Backend:               runtime.backend,
		Effort:                runtime.effort,
		AssistantTurns:        parseResult.assistantTurns,
		BudgetUnitsUsed:       parseResult.budgetUnits,
		DurationMS:            agentDuration.Milliseconds(),
		PrepDurationMS:        prepDuration.Milliseconds(),
		CostUSD:               parseResult.costUSD,
		InputTokens:           parseResult.inputTokens,
		CachedInputTokens:     parseResult.cachedInputTokens,
		OutputTokens:          parseResult.outputTokens,
		ReasoningOutputTokens: parseResult.reasoningOutputTokens,
		ToolCalls:             parseResult.toolCalls,
		Spans:                 append([]payload.Span(nil), parseResult.spans...),
		DiffSource:            diffSource,
		Scope:                 scope,
		CitedFileContents:     citedFiles,
		GatesStartedAt:        gatesStartedAt,
		GatesDurationMS:       gatesDurationMS,
		CloneStartedAt:        cloneStartedAt,
		CloneDurationMS:       cloneDurationMS,
		DiffStartedAt:         diffStartedAt,
		DiffDurationMS:        diffDurationMS,
		PromptStartedAt:       promptStartedAt,
		PromptDurationMS:      promptDurationMS,
		ServingModelVerified:  runtime.reportsServingModel && len(parseResult.servedModels) > 0,
	}, nil
}

func agentProviderName(backend string) string {
	if backend == AgentBackendOpenRouter {
		return "openrouter"
	}
	return "anthropic"
}

func agentServingMetadata(runtime agentRuntime, servedModels []string) (primary, source string, verified, fallback bool, fallbackReason string) {
	if len(servedModels) > 0 {
		primary = servedModels[0]
		source = "stream"
		verified = runtime.reportsServingModel
	} else if !runtime.reportsServingModel {
		primary = runtime.model
		source = "pinned_request"
	}
	for _, served := range servedModels {
		if !modelMatches(runtime.model, served) {
			primary = served
			fallback = true
			fallbackReason = "observed served model did not match requested model"
			break
		}
	}
	return
}

func agentAttemptFailure(err error, runCtx context.Context) (stopReason, errorCode string) {
	if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
		return "wall_clock_timeout", "deadline_exceeded"
	}
	if errors.Is(runCtx.Err(), context.Canceled) {
		return "cancelled", "context_canceled"
	}
	if strings.Contains(err.Error(), "max-turns") {
		return "max_turns", "max_turns_exceeded"
	}
	// Provider budget exhaustion is an ops signal (raise the limit, wait for
	// reset), not a crash — classify it apart from generic provider errors.
	lower := strings.ToLower(err.Error())
	if strings.Contains(lower, "usage limit") || strings.Contains(lower, "spend limit") {
		return "provider_quota", "provider_quota_exhausted"
	}
	if strings.Contains(err.Error(), "exited with error") {
		return "process_error", "process_exit_error"
	}
	if strings.Contains(err.Error(), "no final result") {
		return "missing_result", "missing_result"
	}
	if strings.Contains(err.Error(), "CLI reported error") {
		return "provider_error", "provider_error"
	}
	return "error", "agent_failed"
}

// parseAgentJSON extracts a []LineComment from the agent's final output.
// Defensive against three failure modes we've observed in agent transcripts:
//   - ```json or plain ``` code fences wrapping the array
//   - conversational prefix ("Here is the review:\n[...]")
//   - conversational suffix after the array
//
// Strategy: locate the outermost top-level JSON array bracket pair and
// parse only that span. If the model emits something that doesn't contain
// a valid array span, return the unmarshal error from the trimmed slice
// so the caller's diagnostic still points at the malformed content.
// healAgentJSON recovers findings from an answer whose JSON structure is
// broken, accepting only a repair that changed no content (see package heal).
// A summary block the model put beside the findings becomes the SUMMARY entry.
func healAgentJSON(raw string) ([]types.LineComment, bool) {
	res, err := heal.Heal(raw)
	if err != nil {
		return nil, false
	}
	var doc struct {
		Findings []types.LineComment `json:"findings"`
		Summary  *types.SummaryBlock `json:"summary"`
	}
	if err := json.Unmarshal(res.JSON, &doc); err != nil {
		return nil, false
	}
	if doc.Summary != nil && !hasSummaryEntry(doc.Findings) {
		doc.Findings = append(doc.Findings, types.LineComment{FilePath: "SUMMARY", Summary: doc.Summary})
	}
	log.Printf("[AGENT] healed findings JSON (%s, %d findings)", res.Method, res.Findings)
	return doc.Findings, true
}

func hasSummaryEntry(findings []types.LineComment) bool {
	for _, f := range findings {
		if f.FilePath == "SUMMARY" {
			return true
		}
	}
	return false
}

func parseAgentJSON(raw string) ([]types.LineComment, error) {
	trimmed := strings.TrimSpace(raw)
	trimmed = strings.TrimPrefix(trimmed, "```json")
	trimmed = strings.TrimPrefix(trimmed, "```")
	trimmed = strings.TrimSuffix(trimmed, "```")
	trimmed = strings.TrimSpace(trimmed)

	// If there's a top-level array, slice to it by BRACKET BALANCE from the
	// first `[` — not to the last `]` in the string. The last-`]` heuristic
	// broke whenever conversational suffix text contained a bracket (e.g. a
	// trailing "```suggestion … arr[i] …" block): the slice then spanned
	// prose, json.Unmarshal failed, and the whole review collapsed into a
	// single SUMMARY blob. Measured on benchmark runs this destroyed the
	// structured output of ~17-25%% of reviews under some configs.
	if start := strings.Index(trimmed, "["); start >= 0 {
		if end := matchBracket(trimmed, start); end > start {
			trimmed = trimmed[start : end+1]
		}
	}

	var comments []types.LineComment
	if err := json.Unmarshal([]byte(trimmed), &comments); err != nil {
		// Code suggestions carry literal tabs and newlines into string
		// literals, which strict JSON rejects; escape them and try once more.
		if err2 := json.Unmarshal([]byte(escapeControlCharsInStrings(trimmed)), &comments); err2 == nil {
			log.Printf("[AGENT] recovered findings JSON by escaping raw control characters (%v)", err)
		} else if healed, ok := healAgentJSON(raw); ok {
			comments = healed
		} else {
			return nil, err
		}
	}
	EnforceAgentFindingContractPolicy(comments)
	return comments, nil
}

func escapeControlCharsInStrings(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	inString := false
	escaped := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if inString {
			switch {
			case escaped:
				escaped = false
			case c == '\\':
				escaped = true
			case c == '"':
				inString = false
			case c < 0x20:
				switch c {
				case '\t':
					b.WriteString(`\t`)
				case '\n':
					b.WriteString(`\n`)
				case '\r':
					b.WriteString(`\r`)
				default:
					fmt.Fprintf(&b, `\u%04x`, c)
				}
				continue
			}
		} else if c == '"' {
			inString = true
		}
		b.WriteByte(c)
	}
	return b.String()
}

// matchBracket returns the index of the `]` closing the `[` at start,
// tracking nesting and skipping bracket characters inside JSON strings
// (respecting backslash escapes). Returns -1 if unbalanced.
func matchBracket(s string, start int) int {
	depth := 0
	inString := false
	escaped := false
	for i := start; i < len(s); i++ {
		c := s[i]
		if inString {
			switch {
			case escaped:
				escaped = false
			case c == '\\':
				escaped = true
			case c == '"':
				inString = false
			}
			continue
		}
		switch c {
		case '"':
			inString = true
		case '[':
			depth++
		case ']':
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

// prScopeSection names the PR's base branch and lists the changed files so
// the agent's own review pass diffs against the right base. Without it the
// agent has to guess (origin/HEAD, "master"), which on a stacked PR pulls
// parent-branch changes into scope. Empty inputs contribute nothing.
func prScopeSection(baseBranch string, files []diffFile, rc *reviewContext) string {
	if baseBranch == "" && len(files) == 0 && rc == nil {
		return ""
	}
	var b strings.Builder
	b.WriteString("\n--- PR SCOPE ---\n")
	if rc != nil {
		b.WriteString(prScopeWithoutShell(baseBranch, rc))
	} else if baseBranch != "" {
		fmt.Fprintf(&b, "The PR's base branch is `origin/%s`. The change under review is exactly `git diff origin/%s...HEAD`, minus any paths listed under 'Changes inherited' below. Do not diff against origin/HEAD or any other branch — on a stacked PR that drags in parent-branch changes that are out of scope, and code the PR does not touch must not be flagged.\n", baseBranch, baseBranch)
	}
	if len(files) > 0 {
		b.WriteString("Changed files (+added/-removed lines):\n")
		// Cap the listing so a sprawling refactor can't crowd out the rest of
		// the prompt; the complete diff still names the tail.
		const maxListed = 100
		for i, f := range files {
			if i == maxListed {
				fmt.Fprintf(&b, "- ...and %d more (see the diff for the full list)\n", len(files)-maxListed)
				break
			}
			fmt.Fprintf(&b, "- %s (%s, +%d/-%d)\n", f.Path, f.Status, len(f.Added), len(f.Removed))
		}
	}
	return b.String()
}

// prScopeWithoutShell is the scope paragraph for an agent that cannot run
// git: it points at the diff file and the base snapshot instead.
func prScopeWithoutShell(baseBranch string, rc *reviewContext) string {
	var b strings.Builder
	if baseBranch != "" {
		fmt.Fprintf(&b, "The PR's base branch is `origin/%s`. ", baseBranch)
	}
	if rc.DiffPath != "" {
		fmt.Fprintf(&b, "The change under review is exactly the diff in the file `%s`, which already leaves out any paths listed under 'Changes inherited' below.", rc.DiffPath)
	} else {
		b.WriteString("The change under review is the set of changed files listed below, minus any paths listed under 'Changes inherited' below.")
	}
	b.WriteString(reviewContextBaseSentences(rc))
	b.WriteString(" Do not compare against any other branch: on a stacked PR that drags in parent-branch changes that are out of scope, and code the PR does not touch must not be flagged.\n")
	return b.String()
}

// reviewContextBaseSentences says where the base version of the code is, or
// that this review has none. It starts with a space.
func reviewContextBaseSentences(rc *reviewContext) string {
	if rc.BaseDir == "" {
		return " The base version of the code is not available for this review, so judge what changed from the diff alone."
	}
	return fmt.Sprintf(" The base version of every file this PR changes or deletes is under `%s/` at the same relative path. A file with no copy there was added by this PR or not changed by it.", rc.BaseDir)
}

// reviewContextSentences names the diff file and the base snapshot for the
// lite openings. It starts with a space.
func reviewContextSentences(rc *reviewContext) string {
	diff := ""
	if rc.DiffPath != "" {
		diff = fmt.Sprintf(" The same complete diff is in the file `%s`.", rc.DiffPath)
	}
	return diff + reviewContextBaseSentences(rc) + " Git does not work in this checkout, so do not run git commands: use those files."
}

// buildAgentPromptContent assembles the agent prompt: the static template,
// the PR-scope section (base branch + changed files, if known), the PR
// context section (title, body, linked tickets; prContext is pre-rendered by
// prContextSection), the mechanical-gate alerts (if any), the bug-history
// section (if any memory entries matched), the required-checks block (if the
// feature issued any), the findings already raised on the PR (if any were
// given), then a JSON block of Gemini comments. With no scope, no context,
// no gates, no matches, no checks and no priors the prompt is byte-identical
// to a memoryless, checkless build. rc is the review context of an agent
// without a shell, nil for the wording that names git commands.
func buildAgentPromptContent(baseBranch string, diffFiles []diffFile, prContext string, claims []firstPassClaim, gates []types.LineComment, bugHistory []BugMemoryEntry, checks []RequiredCheck, priors []PriorFinding, rc *reviewContext) (string, error) {
	if claims == nil {
		claims = []firstPassClaim{}
	}
	commentsJSON, err := json.MarshalIndent(claims, "", "  ")
	if err != nil {
		return "", err
	}
	var b strings.Builder
	b.WriteString(promptAgentReview)
	b.WriteString(claimEvidenceSection())
	b.WriteString(prScopeSection(baseBranch, diffFiles, rc))
	b.WriteString(prContext)
	if len(gates) > 0 {
		b.WriteString("\n--- MECHANICAL ALERTS (deterministic checks; explicitly address each in your review) ---\n")
		for _, g := range gates {
			b.WriteString("- [" + g.FilePath + "] " + g.CommentBody + "\n")
		}
	}
	b.WriteString(bugMemorySection(bugHistory))
	b.WriteString(requiredChecksSection(checks, rc == nil))
	b.WriteString(priorFindingsSection(priors))
	b.WriteString("\n--- FIRST-PASS CLAIMS (JSON; account for every source_id) ---\n")
	b.Write(commentsJSON)
	return b.String(), nil
}

const (
	diffInlineLimit = 60000
	statInlineLimit = 20000
	diffSourceGit   = "git"
	diffSourceAPI   = "api"
)

func isLitePrompt(prompt string) bool {
	return runconfig.LitePrompt(prompt)
}

// buildLitePrompt renders the lite prompt named by prompt. The v2 and v3
// shapes share one builder and differ only in whether bug memory is shown;
// the earlier findings, when given, are shown by every shape.
func buildLitePrompt(prompt, baseBranch string, diff liteDiff, prContext string, bugHistory []BugMemoryEntry, priors []PriorFinding) string {
	armA, budget := promptLiteReviewArmA, promptLiteReviewArmABudget
	if diff.Context != nil {
		armA, budget = promptLiteReviewArmANoShell, promptLiteReviewArmABudgetNoShell
	}
	switch prompt {
	case runconfig.PromptLiteArmAV2:
		return buildLitePromptV2With(armA, baseBranch, diff, prContext, nil, priors, false)
	case runconfig.PromptLiteArmAV2Sub:
		return buildLitePromptV2With(armA, baseBranch, diff, prContext, nil, priors, true)
	case runconfig.PromptLiteArmAV3:
		return buildLitePromptV2With(armA, baseBranch, diff, prContext, bugHistory, priors, false)
	case runconfig.PromptLiteArmAV2Budget:
		return buildLitePromptV2With(budget, baseBranch, diff, prContext, nil, priors, false)
	default:
		return buildLitePromptContent(baseBranch, diff, prContext, bugHistory, priors, prompt == runconfig.PromptLiteArmASub)
	}
}

// liteJSONSchema is the CLI structured-output schema for the prompts whose
// output block describes the {"findings": [...]} wrapper; the other prompts
// rely on the prose contract alone, as the pipeline always has.
func liteJSONSchema(prompt string) string {
	switch prompt {
	case runconfig.PromptLiteArmAV2, runconfig.PromptLiteArmAV2Sub, runconfig.PromptLiteArmAV3, runconfig.PromptLiteArmAV2Budget:
		return liteFindingsJSONSchema
	}
	return ""
}

// liteWallClock is a lite prompt's wall clock: the capped-diff budget when
// the inlined diff was cut, and the size budget for the diff's changed
// lines, whichever is longest.
func liteWallClock(cfg AgentConfig, rendered liteDiff) time.Duration {
	wallClock := agentWallClock(cfg, rendered.Truncated)
	if cfg.SizeWallClock != nil {
		if sized := cfg.SizeWallClock(rendered.ChangedLines); sized > wallClock {
			wallClock = sized
		}
	}
	return wallClock
}

// agentWallClock is the wall clock for this spawn: the configured one, or
// the capped-diff budget when the inlined diff was cut and the profile grants
// a longer one.
func agentWallClock(cfg AgentConfig, diffTruncated bool) time.Duration {
	if diffTruncated && cfg.CappedDiffWallClock > cfg.WallClock {
		return cfg.CappedDiffWallClock
	}
	return cfg.WallClock
}

// buildLitePromptV2Content is the measured Arm A prompt with the ref names
// adjusted, then the PR context, the bug-history section when entries are
// given, the sub-agent sentence for lite_plus, the compact output contract,
// and the diff last. Unlike buildLitePromptContent it keeps the Arm A opening
// even for a truncated diff: the truncation note and per-path hint travel
// inside the diff block, as they did in the measured harness.
func buildLitePromptV2Content(baseBranch string, diff liteDiff, prContext string, bugHistory []BugMemoryEntry, subAgents bool) string {
	return buildLitePromptV2With(promptLiteReviewArmA, baseBranch, diff, prContext, bugHistory, nil, subAgents)
}

// claimEvidenceSection is the claim-evidence block, or nothing when
// AGENT_CLAIM_EVIDENCE is off, so the prompt stays byte-identical.
func claimEvidenceSection() string {
	if !runconfig.ClaimEvidenceEnabled() {
		return ""
	}
	return promptClaimEvidence
}

func buildLitePromptV2With(opening, baseBranch string, diff liteDiff, prContext string, bugHistory []BugMemoryEntry, priors []PriorFinding, subAgents bool) string {
	if baseBranch == "" {
		baseBranch = "HEAD"
	}
	var b strings.Builder
	b.WriteString(liteOpening(opening, baseBranch, diff))
	b.WriteString(prContext)
	b.WriteString(bugMemorySection(bugHistory))
	b.WriteString(priorFindingsSection(priors))
	if subAgents {
		b.WriteString(promptLiteSubAgents)
	}
	b.WriteString(promptLiteOutputFormatV2)
	if runconfig.LiteCurrentImpactFailuresEnabled() {
		b.WriteString(promptLiteCurrentImpactFailures)
	}
	b.WriteString(claimEvidenceSection())
	b.WriteString("\n<diff>\n")
	b.WriteString(diff.Text)
	if !strings.HasSuffix(diff.Text, "\n") {
		b.WriteString("\n")
	}
	b.WriteString("</diff>\n")
	return b.String()
}

// liteOpening fills a lite opening: the base branch twice for the wording
// that names git, the base branch and the context files for the NoShell one.
func liteOpening(opening, baseBranch string, diff liteDiff) string {
	if diff.Context != nil {
		return fmt.Sprintf(opening, baseBranch, reviewContextSentences(diff.Context))
	}
	return fmt.Sprintf(opening, baseBranch, baseBranch)
}

// liteDiff is the diff text inlined into the lite prompt and how it was made.
type liteDiff struct {
	// Context is set for an agent without a shell and selects the prompt
	// wording that names its files instead of git commands.
	Context   *reviewContext
	Text      string
	Source    string // diffSourceGit or diffSourceAPI
	Truncated bool
	// ChangedLines counts the added and removed lines of the whole diff,
	// before any cut.
	ChangedLines int
}

// changedLines counts a unified diff's added and removed lines inside its
// hunks, so file headers are left out and a content line such as "-- x" (an
// SQL comment removed) still counts.
func changedLines(diff string) int {
	n, inHunk := 0, false
	for _, line := range strings.Split(diff, "\n") {
		switch {
		case strings.HasPrefix(line, "@@"):
			inHunk = true
		case strings.HasPrefix(line, "diff --git "):
			inHunk = false
		case inHunk && (strings.HasPrefix(line, "+") || strings.HasPrefix(line, "-")):
			n++
		}
	}
	return n
}

// buildLitePromptContent assembles the single-agent (Arm A) prompt: the
// review instruction naming the worktree refs (a partial-diff variant when
// the diff was cut), the PR context, the matched bug-history section, the
// earlier findings on the PR, the sub-agent sentence for lite_plus, the
// pipeline's output contract without its first-pass text, and the diff last.
func buildLitePromptContent(baseBranch string, diff liteDiff, prContext string, bugHistory []BugMemoryEntry, priors []PriorFinding, subAgents bool) string {
	if baseBranch == "" {
		baseBranch = "HEAD"
	}
	opening := promptLiteReview
	switch {
	case diff.Context != nil && diff.Truncated:
		opening = promptLiteReviewTruncatedNoShell
	case diff.Context != nil:
		opening = promptLiteReviewNoShell
	case diff.Truncated:
		opening = promptLiteReviewTruncated
	}
	var b strings.Builder
	b.WriteString(liteOpening(opening, baseBranch, diff))
	b.WriteString(prContext)
	b.WriteString(bugMemorySection(bugHistory))
	b.WriteString(priorFindingsSection(priors))
	if subAgents {
		b.WriteString(promptLiteSubAgents)
	}
	b.WriteString(promptLiteOutputFormat)
	b.WriteString(claimEvidenceSection())
	b.WriteString("\n<diff>\n")
	b.WriteString(diff.Text)
	if !strings.HasSuffix(diff.Text, "\n") {
		b.WriteString("\n")
	}
	b.WriteString("</diff>\n")
	return b.String()
}

// renderedDiff is the diff inlined into the lite prompt: the worktree's
// origin/<base>...HEAD diff, or past diffInlineLimit its --stat plus the first
// chunk and a per-path git command for the rest (the diff file of rc for an
// agent without a shell), so a huge PR does not blow the prompt but nothing
// is hidden. When git cannot produce it (severed
// shallow history, a missing base ref) the GitHub API diff stands in; past the
// cap that variant lists the changed paths and tells the model to read them at
// HEAD, since the failed git command cannot recover them.
func renderedDiff(ctx context.Context, cloneDir, baseBranch, apiDiff string, scope *payload.ReviewScope, rc *reviewContext) liteDiff {
	rendered := renderedDiffText(ctx, cloneDir, baseBranch, apiDiff, scope, rc)
	rendered.Context = rc
	return rendered
}

func renderedDiffText(ctx context.Context, cloneDir, baseBranch, apiDiff string, scope *payload.ReviewScope, rc *reviewContext) liteDiff {
	pathspec := scopePathspec(scope)
	base := "origin/HEAD"
	if baseBranch != "" {
		base = "origin/" + baseBranch
	}
	full, err := gitOutput(ctx, cloneDir, append([]string{"diff", "--find-renames", "-U12", base + "...HEAD"}, pathspec...)...)
	if err != nil {
		log.Printf("[AGENT] lite diff via git failed (%v); using the API diff", err)
		apiDiff = apiDiffInScope(apiDiff, scope)
		if len(apiDiff) <= diffInlineLimit {
			return liteDiff{Text: apiDiff, Source: diffSourceAPI, ChangedLines: changedLines(apiDiff)}
		}
		paths := diffHeaderPaths(apiDiff)
		hint := "the worktree diff is unavailable, so Read each changed path above at HEAD and review in full every file not shown here"
		if rc != nil && rc.DiffPath != "" {
			hint = truncatedDiffFileHint(rc)
		}
		return liteDiff{
			Text:   capDiff(apiDiff, "Changed paths:\n"+paths, hint),
			Source: diffSourceAPI, Truncated: true, ChangedLines: changedLines(apiDiff),
		}
	}
	if len(full) <= diffInlineLimit {
		return liteDiff{Text: full, Source: diffSourceGit, ChangedLines: changedLines(full)}
	}
	stat, _ := gitOutput(ctx, cloneDir, append([]string{"diff", "--stat", base + "...HEAD"}, pathspec...)...)
	hint := fmt.Sprintf("fetch the remaining files with `git diff %s...HEAD -- <path>`", base)
	switch {
	case rc != nil && rc.DiffPath != "":
		hint = truncatedDiffFileHint(rc)
	case rc != nil:
		hint = "read each changed path above in the checkout and review in full every file not shown here"
	}
	return liteDiff{
		Text:   capDiff(full, stat, hint),
		Source: diffSourceGit, Truncated: true, ChangedLines: changedLines(full),
	}
}

func truncatedDiffFileHint(rc *reviewContext) string {
	return fmt.Sprintf("the complete diff is in the file `%s`, so read the remaining files there", rc.DiffPath)
}

// capDiff returns stat (itself capped at statInlineLimit), the first
// diffInlineLimit characters of full cut at a line boundary, and a truncation
// note carrying the caller's recovery hint.
func capDiff(full, stat, hint string) string {
	if len(full) <= diffInlineLimit {
		return full
	}
	if len(stat) > statInlineLimit {
		cut := strings.LastIndex(stat[:statInlineLimit], "\n")
		if cut < 0 {
			cut = statInlineLimit
		}
		stat = stat[:cut] + fmt.Sprintf("\n[path list truncated after %d characters]\n", statInlineLimit)
	}
	head := full[:diffInlineLimit]
	if cut := strings.LastIndex(head, "\n"); cut >= 0 {
		head = head[:cut+1]
	}
	return fmt.Sprintf("%s\n%s\n[diff truncated after %d characters of %d; %s]\n",
		stat, head, diffInlineLimit, len(full), hint)
}

// diffHeaderPaths lists the post-image path of every "diff --git" header, one
// "- path" line each, for API diffs whose --stat git cannot produce.
func diffHeaderPaths(diff string) string {
	var b strings.Builder
	for _, line := range strings.Split(diff, "\n") {
		if !strings.HasPrefix(line, "diff --git ") {
			continue
		}
		// Paths may contain spaces; the post-image path is everything after
		// the last " b/" separator.
		idx := strings.LastIndex(line, " b/")
		if idx < 0 {
			continue
		}
		b.WriteString("- " + line[idx+3:] + "\n")
	}
	return b.String()
}

// gitOutput runs git and returns stdout only; stderr goes into the error so a
// failure message never lands in the prompt.
func gitOutput(ctx context.Context, cwd string, args ...string) (string, error) {
	cmd, err := gitCommand(ctx, cwd, args...)
	if err != nil {
		return "", err
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("git %s: %w (%s)", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return stdout.String(), nil
}

const citedFileMaxBytes = 1 << 20

// readCitedFiles returns the worktree content of each regular file the
// findings cite, skipping control entries, anything that is or sits under a
// symlink (a committed link could point outside the checkout), paths that
// resolve outside the worktree, and files over citedFileMaxBytes.
func readCitedFiles(cloneDir string, comments []types.LineComment) map[string]string {
	root, err := filepath.EvalSymlinks(cloneDir)
	if err != nil {
		return nil
	}
	out := map[string]string{}
	for _, c := range comments {
		path := strings.TrimSpace(c.FilePath)
		if path == "" || path == "SUMMARY" || path == checkFilePath || filepath.IsAbs(path) {
			continue
		}
		clean := filepath.Clean(path)
		if clean == "." || strings.HasPrefix(clean, "..") {
			continue
		}
		if _, seen := out[path]; seen {
			continue
		}
		body, ok := readWorktreeFile(root, clean)
		if ok {
			out[path] = body
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// readWorktreeFile reads root/rel only when every path component is a real
// directory or file inside root and the file is a regular file under the cap.
func readWorktreeFile(root, rel string) (string, bool) {
	full := filepath.Join(root, rel)
	real, err := filepath.EvalSymlinks(full)
	if err != nil || (real != full) {
		return "", false
	}
	info, err := os.Lstat(full)
	if err != nil || !info.Mode().IsRegular() || info.Size() > citedFileMaxBytes {
		return "", false
	}
	if real != root && !strings.HasPrefix(real, root+string(filepath.Separator)) {
		return "", false
	}
	body, err := os.ReadFile(full)
	if err != nil {
		return "", false
	}
	return string(body), true
}

// cacheMutexes serializes fetches into the shared cache repo per (owner,
// repo): concurrent fetches into one repo trip over each other's lock files
// instead of waiting. Worktree add/remove need no lock and run in parallel.
var cacheMutexes sync.Map

func cacheLock(key string) *sync.Mutex {
	m, _ := cacheMutexes.LoadOrStore(key, &sync.Mutex{})
	return m.(*sync.Mutex)
}

// cloneForAgent prepares a working directory for the agent by:
//
//  1. Ensuring a complete per-repo cache clone exists (ensureAgentCache).
//  2. Fetching the PR's head ref and its base branch into the cache (cheap
//     incremental fetches).
//  3. Creating a `git worktree` at the requested commit in <dir>. Worktrees
//     share the cache's object store, so this step is near-instant even on
//     monorepos.
//
// The cache is kept complete on purpose: fetching with --depth into it makes
// it shallow again, and a shallow cache has no merge-base for any PR forked
// past the depth window, which used to cost an --unshallow inside every such
// review. Steps 1 and 2 hold the per-repo mutex; step 3 does not.
//
// On success returns a cleanup function the caller MUST defer to remove the
// worktree (both the on-disk files and git's worktree registration). On
// failure cleanup is a no-op (the partial state is already cleaned by the
// failure path) and the returned error wraps git's output.
//
// Each step logs a START / DONE pair with a duration so it's obvious where
// any future slowness lives.
func cloneForAgent(ctx context.Context, cloneRoot, dir, owner, repo, defaultBranch string, prNumber int, commitSHA, token string, pin *BasePin) (cleanup func() error, err error) {
	if pin != nil {
		return cloneForAgentPinned(ctx, cloneRoot, dir, owner, repo, defaultBranch, prNumber, commitSHA, token, *pin)
	}
	noopCleanup := func() error { return nil }

	// Absolute paths everywhere: git's `worktree add <relative-path>` resolves
	// the path against the cmd's cwd, which would land worktrees inside the
	// cache dir. Make the cwd-binding moot.
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return noopCleanup, fmt.Errorf("abs worktree dir: %w", err)
	}
	logPrefix := fmt.Sprintf("[AGENT %s/%s#%d]", owner, repo, prNumber)
	release := acquireCacheUse(owner + "/" + repo)

	cacheDir, err := ensureAgentCache(ctx, cloneRoot, owner, repo, defaultBranch, token, logPrefix)
	if err != nil {
		release()
		return noopCleanup, err
	}
	if err := fetchAgentRefs(ctx, owner+"/"+repo, cacheDir, defaultBranch, prNumber, commitSHA, token, logPrefix); err != nil {
		release()
		return noopCleanup, err
	}

	// Step 3: create a worktree for this review at the requested commit.
	// Worktrees share the cache's object store, so this is near-instant.
	// Use the absolute target path so the worktree lands where the caller
	// expects regardless of git's cwd.
	log.Printf("%s git worktree add %s @ %s START", logPrefix, absDir, commitSHA)
	t2 := time.Now()
	if out, err := runGit(ctx, cacheDir, "worktree", "add", "--detach", absDir, commitSHA); err != nil {
		release()
		return noopCleanup, fmt.Errorf("git worktree add: %w (%s)", err, out)
	}
	log.Printf("%s git worktree add DONE in %s", logPrefix, time.Since(t2))

	return removeWorktree(cloneRoot, cacheDir, absDir, logPrefix, release), nil
}

// removeWorktree is the cleanup a checkout returns: it removes the worktree
// (files and git's registration) and its review context directory under a
// fresh background context, since the
// run's ctx may already be expired by the time the deferred cleanup runs,
// then releases the cache use and sweeps the caches.
func removeWorktree(cloneRoot, cacheDir, absDir, logPrefix string, release func()) func() error {
	return func() error {
		defer maybeEvictCloneCaches(cloneRoot)
		defer release()
		removeReviewContext(cacheDir, absDir)
		log.Printf("%s git worktree remove %s START", logPrefix, absDir)
		t := time.Now()
		if out, err := runGit(context.Background(), cacheDir, "worktree", "remove", "--force", absDir); err != nil {
			// Fallback: nuke the dir directly + prune so the cache's worktree
			// list doesn't accumulate dead entries.
			_ = os.RemoveAll(absDir)
			_, _ = runGit(context.Background(), cacheDir, "worktree", "prune")
			return fmt.Errorf("git worktree remove: %w (%s)", err, out)
		}
		log.Printf("%s git worktree remove DONE in %s", logPrefix, time.Since(t))
		return nil
	}
}

// AgentCacheDir is owner/repo's clone cache under cloneRoot. It outlives
// the review worktrees made from it, so its objects stay readable after them.
func AgentCacheDir(cloneRoot, owner, repo string) string {
	return filepath.Join(cloneRoot, ".cache", fmt.Sprintf("%s__%s", owner, repo))
}

// ensureAgentCache makes sure a complete cache clone of owner/repo exists at
// <cloneRoot>/.cache/<owner>__<repo> and returns its path. A cache miss costs
// a full single-branch clone; a cache an older build left shallow is completed
// once with --unshallow. Both are one-time costs, so callers pass a context
// bounded by the run rather than the per-review prep budget. Holds the
// per-repo mutex.
func ensureAgentCache(ctx context.Context, cloneRoot, owner, repo, defaultBranch, token, logPrefix string) (string, error) {
	absCloneRoot, err := filepath.Abs(cloneRoot)
	if err != nil {
		return "", fmt.Errorf("abs cloneRoot: %w", err)
	}
	cacheDir := AgentCacheDir(absCloneRoot, owner, repo)
	cloneURL := fmt.Sprintf("https://github.com/%s/%s.git", owner, repo)

	mu := cacheLock(owner + "/" + repo)
	mu.Lock()
	defer mu.Unlock()

	cacheGitDir := filepath.Join(cacheDir, ".git")
	if _, err := os.Stat(cacheGitDir); os.IsNotExist(err) {
		if err := os.MkdirAll(filepath.Dir(cacheDir), 0o755); err != nil {
			return "", fmt.Errorf("create cache parent: %w", err)
		}
		log.Printf("%s cache MISS: initial clone of %s -> %s START", logPrefix, cloneURL, cacheDir)
		t0 := time.Now()
		// --quiet suppresses progress/banner output that CombinedOutput()
		// would otherwise buffer in memory for the duration of the clone.
		// --single-branch keeps the ref set small; other bases are fetched
		// on demand by fetchAgentRefs.
		cloneArgs := []string{"clone", "--quiet", "--single-branch"}
		if defaultBranch != "" {
			cloneArgs = append(cloneArgs, "--branch", defaultBranch)
		}
		cloneArgs = append(cloneArgs, cloneURL, cacheDir)
		if out, err := runGitWithToken(ctx, "", token, cloneArgs...); err != nil {
			// Remove the partial directory so a future run won't see a half-clone
			// as a cache hit and try to fetch into a corrupt repo. Diagnostics
			// are in the returned error + log, not the on-disk leftovers.
			if rmErr := os.RemoveAll(cacheDir); rmErr != nil {
				log.Printf("%s WARN: failed to clean partial cache dir %s: %v", logPrefix, cacheDir, rmErr)
			}
			return "", fmt.Errorf("git clone (cache init) after %s: %w (%s)", time.Since(t0), err, redactToken(out, token))
		}
		log.Printf("%s cache initial clone DONE in %s", logPrefix, time.Since(t0))
	} else if err != nil {
		return "", fmt.Errorf("stat cache .git: %w", err)
	}

	// Best-effort completion of a shallow cache: a failure leaves it shallow,
	// and PRs forked past the shallow boundary then degrade to the API diff
	// instead of stalling.
	if _, err := os.Stat(filepath.Join(cacheGitDir, "shallow")); err == nil {
		log.Printf("%s cache is shallow: git fetch --unshallow START", logPrefix)
		t := time.Now()
		if out, err := runGitWithToken(ctx, cacheDir, token, "fetch", "--quiet", "--unshallow", "origin"); err != nil {
			log.Printf("%s WARN: unshallow failed after %s: %v (%s)", logPrefix, time.Since(t), err, redactToken(out, token))
		} else {
			log.Printf("%s cache unshallow DONE in %s", logPrefix, time.Since(t))
		}
	}
	return cacheDir, nil
}

// fetchAgentRefs brings what a review needs into the cache: the PR head
// ref and its base branch (fetchHeadAndBase), then the commit the review
// asked for when the head ref does not reach it yet (ensureHeadCommit:
// a fetch by name, else the head ref again after a wait of a few seconds).
// No fetch here passes --depth: that would re-shallow the shared cache.
func fetchAgentRefs(ctx context.Context, cacheKey, cacheDir, defaultBranch string, prNumber int, commitSHA, token, logPrefix string) error {
	if err := fetchHeadAndBase(ctx, cacheKey, cacheDir, defaultBranch, prNumber, commitSHA != "", token, logPrefix); err != nil {
		return err
	}
	return ensureHeadCommit(ctx, cacheKey, cacheDir, prNumber, commitSHA, token, logPrefix)
}

// fetchHeadAndBase is the head-ref and base-branch fetch under the mutex.
// GitHub occasionally never creates refs/pull/N/head for a PR; with a known
// commit (headByCommit) the review goes on and ensureHeadCommit fetches the
// commit by name instead.
func fetchHeadAndBase(ctx context.Context, cacheKey, cacheDir, defaultBranch string, prNumber int, headByCommit bool, token, logPrefix string) error {
	mu := cacheLock(cacheKey)
	mu.Lock()
	defer mu.Unlock()

	// Fetch the PR head ref into the cache. Use a `+` refspec to force update
	// if the PR was rebased/force-pushed since last fetch.
	fetchSpec := fmt.Sprintf("+pull/%d/head:refs/agent-pr/%d", prNumber, prNumber)
	log.Printf("%s git fetch origin %s (in cache) START", logPrefix, fetchSpec)
	t1 := time.Now()
	if out, err := runGitWithToken(ctx, cacheDir, token, "fetch", "--quiet", "origin", fetchSpec); err != nil {
		if !headByCommit || !strings.Contains(out, "couldn't find remote ref") {
			return fmt.Errorf("git fetch pr (cache): %w (%s)", err, redactToken(out, token))
		}
		log.Printf("%s WARN: GitHub has no pull/%d/head; fetching the reviewed commit by name", logPrefix, prNumber)
	} else {
		log.Printf("%s git fetch DONE in %s", logPrefix, time.Since(t1))
	}

	// Fetch the PR's base branch into the cache. The cache is single-branch,
	// so without this origin/<base> never exists for a PR based on any other
	// branch (stacked PRs, or every default-base PR when the cache was
	// initialized by a stacked one), and the deterministic layer's diff
	// (gates, bug memory, required checks) silently degrades to "no signal".
	// Also keeps origin/<base> fresh as the base moves. Best-effort: the
	// review itself only needs the PR head, and diffFilesForWorktree has its
	// own fallback if this fails (e.g. a deleted base branch).
	if defaultBranch != "" {
		baseSpec := fmt.Sprintf("+refs/heads/%s:refs/remotes/origin/%s", defaultBranch, defaultBranch)
		if out, err := runGitWithToken(ctx, cacheDir, token, "fetch", "--quiet", "origin", baseSpec); err != nil {
			log.Printf("%s WARN: base-branch fetch (%s): %v (%s); deterministic layer may find no diff base",
				logPrefix, defaultBranch, err, redactToken(out, token))
		}
	}
	return nil
}

// headLagRetries and headLagWait bound the wait for GitHub's pull/N/head
// to catch up with a push; headLagSleep is the wait itself, a variable so
// tests can move the ref instead of sleeping (the package's tests do not
// run in parallel).
const headLagRetries = 3

var (
	headLagWait  = 3 * time.Second
	headLagSleep = func(ctx context.Context, d time.Duration) error {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(d):
			return nil
		}
	}
)

// ensureHeadCommit makes sure the commit the review was asked for is in the
// cache after the PR head fetch. GitHub updates refs/pull/N/head a moment
// after a push, so a review queued on the push can fetch the previous head
// and the worktree add then fails on an "invalid reference". The commit is
// fetched by its own name (GitHub serves any reachable commit), and failing
// that the head ref is fetched again after a short wait. Each git call
// takes the cache mutex on its own, so the wait holds up nobody else, and
// a sibling that fetched the commit meanwhile ends the wait.
func ensureHeadCommit(ctx context.Context, cacheKey, cacheDir string, prNumber int, commitSHA, token, logPrefix string) error {
	if commitSHA == "" {
		return nil
	}
	mu := cacheLock(cacheKey)
	locked := func(fn func()) {
		mu.Lock()
		defer mu.Unlock()
		fn()
	}
	have := func() (ok bool) {
		locked(func() { ok = hasCommit(ctx, cacheDir, commitSHA) })
		return ok
	}
	if have() {
		return nil
	}
	prRef := fmt.Sprintf("refs/agent-pr/%d", prNumber)
	fetchSpec := fmt.Sprintf("+pull/%d/head:%s", prNumber, prRef)
	for attempt := 1; attempt <= headLagRetries; attempt++ {
		log.Printf("%s pull/%d/head lacks %s (try %d of %d): fetching the commit itself", logPrefix, prNumber, shortSHA(commitSHA), attempt, headLagRetries)
		locked(func() {
			if out, err := runGitWithToken(ctx, cacheDir, token, "fetch", "--quiet", "origin", commitSHA); err != nil {
				log.Printf("%s fetch %s by name: %v (%s)", logPrefix, shortSHA(commitSHA), err, redactToken(out, token))
			} else if hasCommit(ctx, cacheDir, commitSHA) {
				// The cache's PR ref follows the reviewed commit, as it
				// would after a timely head fetch.
				if out, err := runGit(ctx, cacheDir, "update-ref", prRef, commitSHA); err != nil {
					log.Printf("%s update-ref %s: %v (%s)", logPrefix, prRef, err, redactToken(out, token))
				}
			}
		})
		if have() {
			return nil
		}
		if attempt == headLagRetries {
			break
		}
		if err := headLagSleep(ctx, headLagWait); err != nil {
			return err
		}
		if have() {
			return nil
		}
		locked(func() {
			if out, err := runGitWithToken(ctx, cacheDir, token, "fetch", "--quiet", "origin", fetchSpec); err != nil {
				log.Printf("%s refetch %s: %v (%s)", logPrefix, fetchSpec, err, redactToken(out, token))
			}
		})
		if have() {
			return nil
		}
	}
	return fmt.Errorf("git fetch pr (cache): pull/%d/head does not reach %s after %d tries; the ref may lag the push", prNumber, shortSHA(commitSHA), headLagRetries)
}

// hasCommit reports whether the cache holds the commit.
func hasCommit(ctx context.Context, cacheDir, commitSHA string) bool {
	_, err := runGit(ctx, cacheDir, "cat-file", "-e", commitSHA+"^{commit}")
	return err == nil
}

// gitCredentialHelper answers only github.com, one record per call from the
// pipe on fd 3: git asks more than once in a fetch that follows tags.
const gitCredentialHelper = `credential.helper=!f() { if test "$1" = get && grep -x host=github.com >/dev/null; then IFS= read -r u <&3 && IFS= read -r p <&3 && printf '%s\n%s\n' "$u" "$p"; fi; }; f`

// gitCommand builds a server-run git command through gitsafe.
func gitCommand(ctx context.Context, cwd string, args ...string) (*exec.Cmd, error) {
	return gitsafe.Command(ctx, cwd, args...)
}

// authedGitCommand is gitCommand authenticated to github.com with token. The
// token reaches git through a credential helper reading a pipe, so it is in
// neither argv, config nor the environment. Call release once cmd has run.
func authedGitCommand(ctx context.Context, cwd, token string, args ...string) (cmd *exec.Cmd, release func(), err error) {
	if token == "" {
		cmd, err := gitCommand(ctx, cwd, args...)
		return cmd, func() {}, err
	}
	if strings.ContainsAny(token, "\r\n\x00") {
		return nil, nil, errors.New("invalid GitHub token")
	}
	cmd, err = gitCommand(ctx, cwd, append([]string{"-c", "protocol.allow=never", "-c", "protocol.https.allow=always", "-c", "core.askPass=", "-c", "gc.auto=0", "-c", "maintenance.auto=false", "-c", gitCredentialHelper}, args...)...)
	if err != nil {
		return nil, nil, err
	}
	reader, writer, err := os.Pipe()
	if err != nil {
		return nil, nil, err
	}
	cmd.ExtraFiles = []*os.File{reader}
	record := "username=x-access-token\npassword=" + token + "\n"
	go func() {
		for {
			if _, err := io.WriteString(writer, record); err != nil {
				return
			}
		}
	}()
	release = func() {
		_ = reader.Close()
		_ = writer.Close()
	}
	context.AfterFunc(ctx, release)
	return cmd, release, nil
}

// runGitWithToken is runGit authenticated to github.com with token, or
// anonymous when token is empty.
func runGitWithToken(ctx context.Context, cwd, token string, args ...string) (string, error) {
	cmd, release, err := authedGitCommand(ctx, cwd, token, args...)
	if err != nil {
		return "", err
	}
	defer release()
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// redactToken replaces token in s with "***", in every form redactSecrets
// knows. Used before including git output in error messages so an
// authenticated clone URL echoed by git can't leak the GitHub installation
// token.
func redactToken(s, token string) string {
	return redactSecrets(s, token)
}

func runGit(ctx context.Context, cwd string, args ...string) (string, error) {
	cmd, err := gitCommand(ctx, cwd, args...)
	if err != nil {
		return "", err
	}
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// parseAgentStream reads stream-json events line-by-line from the subprocess,
// counts assistant turns, extracts the final result, and tees the raw bytes
// into a log file. Kills the subprocess when maxTurns is exceeded.
type agentParseResult struct {
	finalOutput           string
	assistantTurns        int
	budgetUnits           int      // equals assistantTurns for Claude; counts completed work items for Codex
	streamErr             string   // error the CLI reported inside the stream (result event with error subtype)
	lastEvent             string   // raw last stream line, fallback diagnostic when no structured error arrived
	servedModels          []string // distinct models the stream reported, in first-seen order; empty if never reported
	costUSD               float64  // total_cost_usd from the Claude result event
	inputTokens           int64    // usage.input_tokens plus cache reads and cache creation
	cachedInputTokens     int64
	outputTokens          int64
	reasoningOutputTokens int64
	subAgentTurns         int // assistant events from Agent-tool sub-agents, outside the turn budget
	toolCalls             int // non-error tool_result blocks (Claude) or completed command, file, MCP and search items (Codex) of the top-level agent
	spans                 []payload.Span
}

// noteUsage records the result event's spend and token usage. Cache reads and
// cache creation are folded into input tokens so the total reflects what the
// provider actually processed.
func (r *agentParseResult) noteUsage(ev map[string]any) {
	if cost, ok := ev["total_cost_usd"].(float64); ok {
		r.costUSD = cost
	}
	if modelUsage, ok := ev["modelUsage"].(map[string]any); ok {
		var thinking int64
		for _, raw := range modelUsage {
			if m, ok := raw.(map[string]any); ok {
				thinking += jsonInt64(m["thinkingTokens"])
			}
		}
		if thinking > 0 {
			r.reasoningOutputTokens = thinking
		}
	}
	usage, ok := ev["usage"].(map[string]any)
	if !ok {
		return
	}
	count := func(key string) int64 {
		if v, ok := usage[key].(float64); ok {
			return int64(v)
		}
		return 0
	}
	r.cachedInputTokens = count("cache_read_input_tokens")
	r.inputTokens = count("input_tokens") + r.cachedInputTokens + count("cache_creation_input_tokens")
	r.outputTokens = count("output_tokens")
	if r.reasoningOutputTokens == 0 {
		if t := count("thinking_tokens"); t > 0 {
			r.reasoningOutputTokens = t
		} else if t := count("reasoning_output_tokens"); t > 0 {
			r.reasoningOutputTokens = t
		}
	}
}

func agentChildEnvironment(base []string, credentialKey, credentialValue string) ([]string, func(), error) {
	return llm.IsolatedChildEnvironment(base, credentialKey, credentialValue)
}

// diagnostic returns the best available explanation of a failed run — under
// stream-json the CLI reports errors on stdout and stderr stays empty, so a
// bare exit status is uninformative.
func (r *agentParseResult) diagnostic() string {
	if r.streamErr != "" {
		return r.streamErr
	}
	if r.lastEvent != "" {
		return "last event: " + r.lastEvent
	}
	return "no stream output"
}

// noteServedModel records every distinct model the stream reports, in
// first-seen order — a transient mid-run fallback must not be masked by a
// later recovery to the original model. Error events carry the placeholder
// "<synthetic>" model — never a serving model.
func (r *agentParseResult) noteServedModel(v any) {
	s, ok := v.(string)
	if !ok || s == "" || strings.HasPrefix(s, "<") {
		return
	}
	for _, m := range r.servedModels {
		if m == s {
			return
		}
	}
	r.servedModels = append(r.servedModels, s)
}

// modelMatches reports whether the served model satisfies the requested one.
// Substring in either direction tolerates alias vs full id ("opus" vs
// "claude-opus-4-8") and dated vs undated ids in config or stream
// ("claude-fable-5-20260115" vs "claude-fable-5") without false alarms.
// Known blind spot: a same-family version swap where one id prefixes the
// other (requested "claude-opus-4", served "claude-opus-4-8") is NOT
// detected — configure full model ids to avoid it.
func modelMatches(requested, served string) bool {
	requested = strings.ToLower(requested)
	served = strings.ToLower(served)
	return strings.Contains(served, requested) || strings.Contains(requested, served)
}

func parseAgentStream(proc SpawnedProcess, logFile io.Writer, maxTurns int) (*agentParseResult, error) {
	return parseAgentStreamWithRecorder(proc, logFile, maxTurns, nil)
}

func parseAgentStreamWithRecorder(proc SpawnedProcess, logFile io.Writer, maxTurns int, rec *turnRecorder) (*agentParseResult, error) {
	result := &agentParseResult{}
	defer func() {
		if rec != nil {
			result.spans = rec.Finish(time.Now())
			if result.inputTokens == 0 && result.outputTokens == 0 {
				for _, sp := range result.spans {
					if sp.Kind != "turn" {
						continue
					}
					result.inputTokens += sp.InputTokens
					result.cachedInputTokens += sp.CacheReadInputTokens
					result.outputTokens += sp.OutputTokens
					result.reasoningOutputTokens += sp.ReasoningOutputTokens
				}
			}
		}
	}()
	scanner := bufio.NewScanner(proc.Stdout())
	scanner.Buffer(make([]byte, 64*1024), 8*1024*1024)

	for scanner.Scan() {
		line := scanner.Bytes()
		_, _ = logFile.Write(line)
		_, _ = logFile.Write([]byte{'\n'})
		if len(bytes.TrimSpace(line)) > 0 {
			result.lastEvent = truncate(string(line), 2000)
		}

		var ev map[string]any
		if err := json.Unmarshal(line, &ev); err != nil {
			continue
		}
		if rec != nil {
			rec.ObserveClaude(ev, time.Now())
		}

		switch ev["type"] {
		case "system":
			if ev["subtype"] == "init" {
				result.noteServedModel(ev["model"])
			}
		case "assistant":
			// Sub-agents spawned through the Agent tool stream their own
			// assistant events under a parent_tool_use_id. They neither name the
			// serving model nor spend the turn budget, which bounds the top-level
			// agent's loop; the wall clock bounds their work.
			if ev["parent_tool_use_id"] != nil {
				result.subAgentTurns++
				continue
			}
			if msg, ok := ev["message"].(map[string]any); ok {
				result.noteServedModel(msg["model"])
			}
			result.assistantTurns++
			result.budgetUnits++
			if result.budgetUnits%5 == 0 || result.budgetUnits == 1 {
				log.Printf("[AGENT] turn-budget unit %d/%d (assistant events)", result.budgetUnits, maxTurns)
			}
			if result.budgetUnits > maxTurns {
				_ = proc.Kill()
				return result, fmt.Errorf("exceeded max-turns (%d)", maxTurns)
			}
		case "user":
			if ev["parent_tool_use_id"] != nil {
				continue
			}
			if msg, ok := ev["message"].(map[string]any); ok {
				result.toolCalls += countSucceededToolResults(msg["content"])
			}
		case "result":
			if s, ok := ev["result"].(string); ok {
				result.finalOutput = s
			}
			result.noteUsage(ev)
			subtype, _ := ev["subtype"].(string)
			isErr, _ := ev["is_error"].(bool)
			if isErr || (subtype != "" && subtype != "success") {
				msg := subtype
				for _, key := range []string{"error", "result", "message"} {
					if s, ok := ev[key].(string); ok && s != "" {
						if msg != "" {
							msg += ": "
						}
						msg += s
						break
					}
				}
				if msg == "" {
					msg = "unspecified error in result event"
				}
				result.streamErr = truncate(msg, 2000)
			}
		}
	}

	if err := scanner.Err(); err != nil {
		// Nothing drains stdout after this return; unkilled, proc.Wait()
		// stalls until the wall-clock watcher fires.
		_ = proc.Kill()
		return result, fmt.Errorf("read stdout: %w", err)
	}
	return result, nil
}

// countSucceededToolResults counts tool_result blocks that did not error. A
// tool_use request whose tool was refused or failed is not evidence that
// the agent read anything.
func countSucceededToolResults(content any) int {
	blocks, _ := content.([]any)
	n := 0
	for _, b := range blocks {
		block, ok := b.(map[string]any)
		if !ok || block["type"] != "tool_result" {
			continue
		}
		if isError, _ := block["is_error"].(bool); !isError {
			n++
		}
	}
	return n
}

func truncate(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max] + "…(truncated)"
}

// DefaultSpawner is implemented per-platform; see agent_spawn_unix.go and
// agent_spawn_windows.go. The unix implementation uses Setpgid + group-kill
// so subprocesses spawned by an agent's shell tool are torn down with the
// parent rather than orphaned. The Windows stub exists only so the package
// compiles; agent reviews are not supported on Windows (no test, no deploy
// target).

func finishAgentLog(cfg AgentConfig, logPath, stage string, invocation int, outcome string) {
	if cfg.LogSink != nil {
		cfg.LogSink(logPath, stage, invocation, outcome)
		_ = os.Remove(logPath)
		return
	}
	if outcome == "completed" {
		_ = os.Remove(logPath)
		return
	}
	if cfg.FailureLogSink != nil {
		cfg.FailureLogSink(logPath)
		_ = os.Remove(logPath)
	}
}

func (c AgentConfig) invocation() int {
	if c.Invocation > 0 {
		return c.Invocation
	}
	return 1
}

func (c AgentConfig) attempt() int {
	if c.Attempt > 0 {
		return c.Attempt
	}
	return 1
}

func randomSuffix() string {
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "0"
	}
	return hex.EncodeToString(b[:])
}

// PrepareSharedCheckout creates one worktree of the PR head for several
// read-only agent runs of the same review, under the same cache, prep budget
// and cleanup rules as a single run's checkout. The caller removes it with
// cleanup after every run that uses it has stopped.
func PrepareSharedCheckout(ctx context.Context, agentCfg AgentConfig, owner, repo, defaultBranch string, prNumber int, commitSHA string) (string, func() error, error) {
	logPrefix := fmt.Sprintf("[AGENT %s/%s#%d]", owner, repo, prNumber)
	if err := os.MkdirAll(agentCfg.CloneRootDir, 0o755); err != nil {
		return "", nil, fmt.Errorf("agent: create clone root: %w", err)
	}
	if agentCfg.BasePin != nil {
		if err := warmPinnedCache(ctx, agentCfg.CloneRootDir, owner, repo, defaultBranch, prNumber, commitSHA, agentCfg.GitHubToken, *agentCfg.BasePin); err != nil {
			return "", nil, fmt.Errorf("agent: clone: %w", err)
		}
	} else if _, err := ensureAgentCache(ctx, agentCfg.CloneRootDir, owner, repo, defaultBranch, agentCfg.GitHubToken, logPrefix); err != nil {
		return "", nil, fmt.Errorf("agent: clone: %w", err)
	}
	prepBudget := agentCfg.PrepBudget
	if prepBudget <= 0 {
		prepBudget = DefaultAgentPrepBudget
	}
	prepCtx, cancel := context.WithTimeout(ctx, prepBudget)
	defer cancel()
	dir := filepath.Join(agentCfg.CloneRootDir, fmt.Sprintf("%s__%s__pr%d__shared__%d_%s", owner, repo, prNumber, time.Now().UnixNano(), randomSuffix()))
	cleanup, err := cloneForAgent(prepCtx, agentCfg.CloneRootDir, dir, owner, repo, defaultBranch, prNumber, commitSHA, agentCfg.GitHubToken, agentCfg.BasePin)
	if err != nil {
		return "", nil, fmt.Errorf("agent: shared checkout: %w", err)
	}
	return dir, cleanup, nil
}

// WarmAgentCache builds owner/repo's clone cache ahead of its first review,
// so a fresh server does not make that review wait for a cold clone.
func WarmAgentCache(ctx context.Context, cloneRoot, owner, repo, token string) error {
	if err := os.MkdirAll(cloneRoot, 0o755); err != nil {
		return fmt.Errorf("agent: create clone root: %w", err)
	}
	_, err := ensureAgentCache(ctx, cloneRoot, owner, repo, "", token, fmt.Sprintf("[PREWARM %s/%s]", owner, repo))
	return err
}
