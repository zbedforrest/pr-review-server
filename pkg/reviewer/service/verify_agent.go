package service

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"pr-review-server/pkg/reviewer/payload"
	"pr-review-server/pkg/reviewer/types"
	"pr-review-server/pkg/reviewer/verify"
)

// VerifyAgentInput is one escalation run: the findings Phase 1 could not
// judge and the packet it built for them.
type VerifyAgentInput struct {
	Owner, Repo, DefaultBranch string
	PRNumber                   int
	HeadSHA, BaseSHA           string
	Packet                     *verify.Packet
	Findings                   []verify.Finding
	// Slots, when set, is the server's shared agent-process cap; every
	// escalation batch holds one while its agent runs.
	Slots chan struct{}
}

// VerifyAgentResult is the escalation run's resolved decisions and cost.
type VerifyAgentResult struct {
	Decisions             []verify.AgentDecision
	RequestedModel        string
	ServedModel           string
	AssistantTurns        int
	InputTokens           int64
	CachedInputTokens     int64
	OutputTokens          int64
	ReasoningOutputTokens int64
	CostUSD               float64
	ToolCalls             int
	Spans                 []payload.Span
	DurationMS            int64
}

// verifyAgentTools omits Bash: the prompt carries PR and finding text, so
// the agent only reads.
const verifyAgentTools = "Read,Grep,Glob"

// RunAgentVerify runs a read-only agent over a head worktree, with a second
// worktree at the merge-base, and returns its decisions with every cite
// checked against those worktrees before they are removed.
func RunAgentVerify(ctx context.Context, cfg AgentConfig, spawner Spawner, in VerifyAgentInput) (*VerifyAgentResult, error) {
	if cfg.MaxTurns <= 0 || cfg.WallClock <= 0 {
		return nil, errors.New("verify agent: MaxTurns and WallClock must be > 0")
	}
	runtime, err := resolveAgentRuntime(cfg)
	if err != nil {
		return nil, err
	}
	for _, dir := range []string{cfg.CloneRootDir, cfg.LogsDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, fmt.Errorf("verify agent: %w", err)
		}
	}
	slug := fmt.Sprintf("%s__%s__pr%d__verify__%d_%s", in.Owner, in.Repo, in.PRNumber, time.Now().UnixNano(), randomSuffix())
	headDir := filepath.Join(cfg.CloneRootDir, slug)
	logPath := filepath.Join(cfg.LogsDir, slug+".jsonl")
	logPrefix := fmt.Sprintf("[VERIFY-AGENT %s/%s#%d]", in.Owner, in.Repo, in.PRNumber)

	runCtx, cancel := context.WithTimeout(ctx, cfg.WallClock)
	defer cancel()
	started := time.Now()

	var finalizeLog func()
	defer func() {
		if finalizeLog != nil {
			finalizeLog()
		}
	}()
	cleanupHead, err := cloneForAgent(runCtx, cfg.CloneRootDir, headDir, in.Owner, in.Repo, in.DefaultBranch, in.PRNumber, in.HeadSHA, cfg.GitHubToken, cfg.BasePin)
	if err != nil {
		return nil, fmt.Errorf("verify agent: clone: %w", err)
	}
	defer func() {
		if cerr := cleanupHead(); cerr != nil {
			log.Printf("%s WARN: worktree cleanup failed: %v", logPrefix, cerr)
		}
	}()
	baseDir := ""
	if in.BaseSHA != "" {
		dir, cleanupBase, err := baseWorktree(runCtx, cfg.CloneRootDir, in.Owner, in.Repo, headDir+"__base", in.BaseSHA)
		if err != nil {
			log.Printf("%s merge-base checkout unavailable: %v", logPrefix, err)
		} else {
			baseDir = dir
			defer func() {
				if cerr := cleanupBase(); cerr != nil {
					log.Printf("%s WARN: base worktree cleanup failed: %v", logPrefix, cerr)
				}
			}()
		}
	}
	baseNote := baseDir
	if baseNote == "" {
		baseNote = "(unavailable for this run)"
	}
	prompt := verify.AgentPrompt(in.Packet, in.Findings, baseNote)

	credentialKey, credentialValue := "ANTHROPIC_API_KEY", cfg.AnthropicAPIKey
	if runtime.backend == AgentBackendOpenRouter {
		credentialKey, credentialValue = "OPENROUTER_API_KEY", cfg.OpenRouterAPIKey
	}
	log.Printf("%s spawning %s (model=%s, effort=%s, findings=%d, prompt_chars=%d)", logPrefix, runtime.command, runtime.model, runtime.effort, len(in.Findings), len(prompt))
	childEnv, cleanupEnv, err := agentChildEnvironment(os.Environ(), credentialKey, credentialValue)
	if err != nil {
		return nil, fmt.Errorf("verify agent: child environment: %w", err)
	}
	defer cleanupEnv()
	readable := []string{headDir}
	if baseDir != "" {
		readable = append(readable, baseDir)
	}
	args, err := runtime.confinedTo(runtime.argsWithTools(prompt, verifyAgentTools), readable...)
	if err != nil {
		return nil, fmt.Errorf("verify agent: %w", err)
	}
	proc, err := spawner.SpawnWithEnv(runCtx, runtime.command, args, headDir, childEnv)
	if err != nil {
		return nil, fmt.Errorf("verify agent: spawn %s: %w", runtime.command, err)
	}
	proc = redactChildOutput(proc, childEnv, cfg.GitHubToken)
	stderrOutput := collectStderr(proc)
	logFile, err := os.Create(logPath)
	if err != nil {
		_ = proc.Kill()
		_ = proc.Wait()
		return nil, fmt.Errorf("verify agent: create log: %w", err)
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
		finishAgentLog(cfg, logPath, "verify_agent", cfg.invocation(), logOutcome)
	}

	parsed, parseErr := runtime.parseStream(proc, logFile, cfg.MaxTurns)
	waitErr := proc.Wait()
	stderrBuf := stderrOutput()
	redact := func(s string) string { return truncate(redactToken(s, credentialValue), 600) }
	// A failed run still spent tokens; the result carries what the stream
	// reported so callers can count it against the budget.
	spent := &VerifyAgentResult{
		RequestedModel: runtime.model, AssistantTurns: parsed.assistantTurns,
		InputTokens: parsed.inputTokens, CachedInputTokens: parsed.cachedInputTokens,
		OutputTokens: parsed.outputTokens, ReasoningOutputTokens: parsed.reasoningOutputTokens,
		CostUSD: parsed.costUSD, ToolCalls: parsed.toolCalls,
		Spans:      append([]payload.Span(nil), parsed.spans...),
		DurationMS: time.Since(started).Milliseconds(),
	}
	switch {
	case parseErr != nil && strings.Contains(parseErr.Error(), "max-turns"):
		return spent, fmt.Errorf("verify agent: turn budget exhausted: %v", parseErr)
	case runCtx.Err() == context.DeadlineExceeded:
		return spent, fmt.Errorf("verify agent: wall-clock timeout (%s): %w", cfg.WallClock, context.DeadlineExceeded)
	case parseErr != nil:
		return spent, fmt.Errorf("verify agent: %w (stderr: %s)", parseErr, redact(stderrBuf))
	case parsed.streamErr != "":
		return spent, fmt.Errorf("verify agent: CLI reported error: %s", redact(parsed.streamErr))
	case waitErr != nil:
		return spent, fmt.Errorf("verify agent: %s exited with error: %w (stderr: %s)", runtime.command, waitErr, redact(stderrBuf))
	case parsed.finalOutput == "":
		return spent, fmt.Errorf("verify agent: no final result emitted (stream: %s)", redact(parsed.diagnostic()))
	}
	decisions, err := verify.ResolveAgentReply(parsed.finalOutput, headDir, baseDir)
	if err != nil {
		return spent, err
	}
	if keys := verify.ConfirmStatedIntent(decisions, in.Packet.PRText()); len(keys) > 0 {
		log.Printf("[VERIFY %s/%s#%d] stated intent not confirmed by a quote for %s: posting as notes", in.Owner, in.Repo, in.PRNumber, strings.Join(keys, ","))
	}
	logOutcome = "completed"
	out := &VerifyAgentResult{
		Decisions: decisions, RequestedModel: runtime.model, AssistantTurns: parsed.assistantTurns,
		InputTokens: parsed.inputTokens, CachedInputTokens: parsed.cachedInputTokens,
		OutputTokens: parsed.outputTokens, ReasoningOutputTokens: parsed.reasoningOutputTokens,
		CostUSD: parsed.costUSD, ToolCalls: parsed.toolCalls,
		Spans:      append([]payload.Span(nil), parsed.spans...),
		DurationMS: time.Since(started).Milliseconds(),
	}
	out.ServedModel, _, _, _, _ = agentServingMetadata(runtime, parsed.servedModels)
	return out, nil
}

// baseWorktree checks the merge-base out of owner/repo's clone cache, which
// cloneForAgent has just refreshed.
func baseWorktree(ctx context.Context, cloneRoot, owner, repo, dir, sha string) (string, func() error, error) {
	absRoot, err := filepath.Abs(cloneRoot)
	if err != nil {
		return "", nil, err
	}
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return "", nil, err
	}
	cache := AgentCacheDir(absRoot, owner, repo)
	if out, err := runGit(ctx, cache, "worktree", "add", "--detach", absDir, sha); err != nil {
		return "", nil, fmt.Errorf("git worktree add %s: %w (%s)", sha, err, out)
	}
	return absDir, func() error {
		if out, err := runGit(context.Background(), cache, "worktree", "remove", "--force", absDir); err != nil {
			_ = os.RemoveAll(absDir)
			_, _ = runGit(context.Background(), cache, "worktree", "prune")
			return fmt.Errorf("git worktree remove: %w (%s)", err, out)
		}
		return nil
	}, nil
}

// EscalationResult is what EscalateVerify did.
type EscalationResult struct {
	Escalated             int
	Batches               int
	FailedBatches         int
	Decisions             map[string]int
	AssistantTurns        int
	InputTokens           int64
	CachedInputTokens     int64
	OutputTokens          int64
	ReasoningOutputTokens int64
	CostUSD               float64
	ToolCalls             int
	Spans                 []payload.Span
	Model                 string
	DurationMS            int64
}

// AgentBatchParallel bounds how many escalation batches run at once.
var AgentBatchParallel = 3

// EscalateVerify hands the findings Phase 1 marked unavailable to the verify
// agent in batches of verify.MaxAgentFindings, up to verify.MaxAgentBatches,
// run in parallel on their own worktrees, and records the decisions on
// comments in place (comments align with findings). A batch that fails leaves
// its findings unavailable, so they publish as merged; the error is returned
// only when every batch failed.
func EscalateVerify(ctx context.Context, cfg AgentConfig, spawner Spawner, in VerifyAgentInput, comments []types.LineComment) (res EscalationResult, err error) {
	all := in.Findings
	index := map[string]int{}
	var pending []verify.Finding
	for i, c := range comments {
		if c.Verification != nil && c.Verification.Status == types.VerifyUnavailable && len(pending) < verify.MaxAgentFindings*verify.MaxAgentBatches {
			index[all[i].Key] = i
			pending = append(pending, all[i])
		}
	}
	res.Escalated = len(pending)
	if res.Escalated == 0 {
		return res, nil
	}
	started := time.Now()
	defer func() { res.DurationMS = time.Since(started).Milliseconds() }()

	var batches [][]verify.Finding
	for len(pending) > 0 {
		n := min(verify.MaxAgentFindings, len(pending))
		batches = append(batches, pending[:n])
		pending = pending[n:]
	}
	res.Batches, res.Decisions = len(batches), map[string]int{}
	var mu sync.Mutex
	var errs []error
	sem := make(chan struct{}, max(1, AgentBatchParallel))
	var wg sync.WaitGroup
	for batchIdx, batch := range batches {
		wg.Add(1)
		go func(batchNum int, batch []verify.Finding) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			if in.Slots != nil {
				select {
				case in.Slots <- struct{}{}:
					defer func() { <-in.Slots }()
				case <-ctx.Done():
					mu.Lock()
					res.FailedBatches++
					errs = append(errs, ctx.Err())
					mu.Unlock()
					return
				}
			}
			sub := in
			sub.Findings = batch
			if in.Packet != nil {
				sub.Packet = in.Packet.Subset(batch)
			}
			subCfg := cfg
			subCfg.Invocation = batchNum
			out, runErr := runVerifyAgentFn(ctx, subCfg, spawner, sub)
			mu.Lock()
			defer mu.Unlock()
			if out != nil {
				res.CostUSD += out.CostUSD
				res.AssistantTurns += out.AssistantTurns
				res.InputTokens += out.InputTokens
				res.CachedInputTokens += out.CachedInputTokens
				res.OutputTokens += out.OutputTokens
				res.ReasoningOutputTokens += out.ReasoningOutputTokens
				res.ToolCalls += out.ToolCalls
				prefix := fmt.Sprintf("b%d:", batchNum)
				for _, sp := range out.Spans {
					if len(res.Spans) >= maxAgentSubSpans {
						break
					}
					sp.ID = prefix + sp.ID
					if sp.ParentID != "" {
						sp.ParentID = prefix + sp.ParentID
					}
					res.Spans = append(res.Spans, sp)
				}
			}
			if runErr == nil && out == nil {
				runErr = errors.New("verify agent: no result")
			}
			if runErr != nil {
				res.FailedBatches++
				errs = append(errs, runErr)
				return
			}
			res.Model = out.ServedModel
			for _, d := range out.Decisions {
				i, ok := index[d.Key]
				if !ok || !inBatch(batch, d.Key) {
					continue
				}
				delete(index, d.Key)
				base := all[i].Comment
				base.LineageEvents = types.CloneLineageEvents(comments[i].LineageEvents)
				c, _ := verify.ApplyAgent(base, d)
				c.Verification.Phase, c.Verification.Model = 2, out.ServedModel
				comments[i] = c
				res.Decisions[c.Verification.Status]++
			}
		}(batchIdx+1, batch)
	}
	wg.Wait()
	for _, i := range index {
		comments[i].Verification.Phase = 2
		comments[i].AppendLineageEvent("verify_agent", types.LineageActionKept, "no_decision")
		res.Decisions["no_decision"]++
	}
	if res.FailedBatches == res.Batches {
		return res, errors.Join(errs...)
	}
	return res, nil
}

func inBatch(batch []verify.Finding, key string) bool {
	for _, f := range batch {
		if f.Key == key {
			return true
		}
	}
	return false
}

// runVerifyAgentFn is RunAgentVerify; tests replace it.
var runVerifyAgentFn = RunAgentVerify
