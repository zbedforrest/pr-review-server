package poller

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"pr-review-server/config"
	"pr-review-server/pkg/reviewer/ensemble"
	"pr-review-server/pkg/reviewer/llm"
	"pr-review-server/pkg/reviewer/payload"
	"pr-review-server/pkg/reviewer/runconfig"
	"pr-review-server/pkg/reviewer/service"
	"pr-review-server/pkg/reviewer/types"
)

const (
	defaultLiteFirstPassSamples = 2
	defaultLiteFirstPassTimeout = 3 * time.Minute
)

type LiteFirstPassReport struct {
	Status            string  `json:"status"`
	Error             string  `json:"error,omitempty"`
	Provider          string  `json:"provider,omitempty"`
	Model             string  `json:"model,omitempty"`
	SamplesRequested  int     `json:"samples_requested"`
	SamplesSucceeded  int     `json:"samples_succeeded"`
	RawClaims         int     `json:"raw_claims"`
	DeduplicatedOut   int     `json:"deduplicated_out,omitempty"`
	CheckedClaims     int     `json:"checked_claims"`
	Accepted          int     `json:"accepted"`
	Rejected          int     `json:"rejected"`
	Twins             int     `json:"twins"`
	Added             int     `json:"added"`
	InputTokens       int64   `json:"input_tokens,omitempty"`
	OutputTokens      int64   `json:"output_tokens,omitempty"`
	CostUSD           float64 `json:"cost_usd,omitempty"`
	DurationMS        int64   `json:"duration_ms"`
	CheckStatus       string  `json:"check_status,omitempty"`
	CheckError        string  `json:"check_error,omitempty"`
	CheckModel        string  `json:"check_model,omitempty"`
	CheckInputTokens  int64   `json:"check_input_tokens,omitempty"`
	CheckOutputTokens int64   `json:"check_output_tokens,omitempty"`
	CheckCostUSD      float64 `json:"check_cost_usd,omitempty"`
	CheckDurationMS   int64   `json:"check_duration_ms,omitempty"`
}

type liteFirstPassHandle struct {
	cancel context.CancelFunc
	done   chan liteFirstPassSamplesOutcome
}

type liteFirstPassSamplesOutcome struct {
	samples      [][]types.LineComment
	succeeded    int
	rawClaims    int
	provider     string
	model        string
	inputTokens  int64
	outputTokens int64
	costUSD      float64
	durationMS   int64
	err          error
}

var (
	newLiteFirstPassClient = func(p *Poller) (llm.IClient, service.FirstPassInfo, error) {
		return p.firstPassClientForRun(liteFirstPassIdentity(p.cfg))
	}
	runFirstPassCheckFn = service.RunFirstPassCheck
	liteFirstPassWallFn = func(p *Poller) time.Duration {
		if p != nil && p.cfg != nil && p.cfg.VerifyWallClockSec > 0 {
			return max(defaultLiteFirstPassTimeout, time.Duration(p.cfg.VerifyWallClockSec)*time.Second)
		}
		return defaultLiteFirstPassTimeout
	}
)

func (p *Poller) liteFirstPassEnabled() bool {
	return p != nil && p.cfg != nil && p.cfg.LiteFirstPass
}

func (p *Poller) publishSupportBarEnabled() bool {
	return p != nil && p.cfg != nil && p.cfg.PublishSupportBar
}

func (p *Poller) liteFirstPassSamples() int {
	if p != nil && p.cfg != nil && p.cfg.LiteFirstPassSamples > 0 {
		return p.cfg.LiteFirstPassSamples
	}
	return defaultLiteFirstPassSamples
}

func (p *Poller) liteFirstPassTimeoutAllowance() time.Duration {
	if !p.liteFirstPassEnabled() {
		return 0
	}
	if p.cfg.VerifyAgentWallClockSec > 0 {
		return time.Duration(p.cfg.VerifyAgentWallClockSec) * time.Second
	}
	return 420 * time.Second
}

// liteFirstPassIdentity is the Lite first pass's own model on the deployment's
// first-pass provider, or the deployment default when none is set.
func liteFirstPassIdentity(cfg *config.Config) runconfig.FirstPass {
	if cfg == nil || cfg.LiteFirstPassModel == "" {
		return runconfig.FirstPass{}
	}
	return runconfig.FirstPass{Provider: cfg.FirstPassProvider, Model: cfg.LiteFirstPassModel}
}

func (p *Poller) startLiteFirstPass(parentCtx context.Context, execution *reviewExecution, sharedDir string, result *service.ReviewResult) *liteFirstPassHandle {
	wall := liteFirstPassWallFn(p)
	fpCtx, cancel := context.WithTimeout(parentCtx, wall)
	h := &liteFirstPassHandle{
		cancel: cancel,
		done:   make(chan liteFirstPassSamplesOutcome, 1),
	}
	nSamples := p.liteFirstPassSamples()
	var prBody, diff string
	var existingFiles map[string]string
	if result != nil {
		prBody = result.PRBody
		diff = result.Diff
		existingFiles = result.FileContents
	}
	go func() {
		defer cancel()
		h.done <- p.runLiteFirstPassSamples(fpCtx, execution, sharedDir, prBody, diff, existingFiles, nSamples)
	}()
	return h
}

func (p *Poller) runLiteFirstPassSamples(ctx context.Context, execution *reviewExecution, sharedDir, prBody, diff string, existingFiles map[string]string, nSamples int) liteFirstPassSamplesOutcome {
	started := time.Now()
	client, info, err := newLiteFirstPassClient(p)
	if err != nil {
		now := time.Now().UTC()
		startedUTC := started.UTC()
		ev := service.ProviderAttemptEvent{
			Stage: "first_pass", InvocationNumber: 1, AttemptNumber: 1,
			Provider: info.Provider, Backend: info.Backend,
			RequestedModel: info.Model, ResolvedModel: info.Model,
			StartedAt: &startedUTC, CompletedAt: &now, DurationMS: now.Sub(startedUTC).Milliseconds(),
			Status: "failed", StopReason: "error", ErrorCode: "first_pass_init_failed", ErrorSummary: err.Error(),
			MatcherVersion: "v1",
		}
		p.recordAuxStageAttempt(execution, true, ev)
		return liteFirstPassSamplesOutcome{
			provider:   info.Provider,
			model:      info.Model,
			durationMS: time.Since(started).Milliseconds(),
			err:        err,
		}
	}

	fileContext := service.ReadChangedFilesFromDir(sharedDir, diff)
	if fileContext == "" && len(existingFiles) > 0 {
		var b strings.Builder
		for path, content := range existingFiles {
			fmt.Fprintf(&b, "--- FILE: %s ---\n%s\n\n", path, content)
		}
		fileContext = b.String()
	}
	prompt := service.BuildFirstPassPrompt(prBody, fileContext, diff)

	type sampleOut struct {
		comments     []types.LineComment
		inputTokens  int64
		outputTokens int64
		costUSD      float64
		err          error
	}
	results := make([]sampleOut, nSamples)
	var wg sync.WaitGroup
	stagger := 250 * time.Millisecond
	if info.Provider == "anthropic" && info.CacheStaggerSec > 0 {
		stagger = time.Duration(info.CacheStaggerSec) * time.Second
	}

	for i := 0; i < nSamples; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			inv := idx + 1
			callStart := time.Now().UTC()
			call, callErr := invokeFirstPassClient(ctx, client, prompt)
			callEnd := time.Now().UTC()
			cost := call.CostUSD
			if cost == 0 && info.Provider == "openrouter" && (call.PromptTokens > 0 || call.CompletionTokens > 0) {
				baseURL := ""
				if p.cfg != nil {
					baseURL = p.cfg.OpenRouterBaseURL
				}
				cost = service.EstimateOpenRouterCost(baseURL, info.Model, int64(call.PromptTokens), int64(call.CachedTokens), int64(call.CompletionTokens))
			}
			totalTokens := int64(call.TotalTokens)
			if totalTokens == 0 {
				totalTokens = int64(call.PromptTokens) + int64(call.CompletionTokens)
			}
			ev := service.ProviderAttemptEvent{
				Stage: "first_pass", InvocationNumber: inv, AttemptNumber: 1,
				Provider: info.Provider, Backend: info.Backend,
				RequestedModel: info.Model, ResolvedModel: info.Model,
				PrimaryServedModel:    call.ServedModel,
				InputTokens:           int64(call.PromptTokens),
				CachedInputTokens:     int64(call.CachedTokens),
				OutputTokens:          int64(call.CompletionTokens),
				ReasoningOutputTokens: int64(call.ReasoningTokens),
				TotalTokens:           totalTokens,
				CostUSD:               cost,
				StartedAt:             &callStart, CompletedAt: &callEnd, DurationMS: callEnd.Sub(callStart).Milliseconds(),
				Status: "completed", StopReason: "completed", MatcherVersion: "v1",
			}
			if call.GenerationID != "" {
				ev.GenerationIDs = []string{call.GenerationID}
			}
			if callErr != nil {
				ev.Status = "failed"
				ev.StopReason = "error"
				ev.ErrorCode = "first_pass_failed"
				ev.ErrorSummary = callErr.Error()
				if isWallClockTimeout(ctx, callErr) {
					ev.StopReason = "wall_clock_timeout"
					ev.ErrorCode = "deadline_exceeded"
				} else if errors.Is(callErr, context.Canceled) || errors.Is(ctx.Err(), context.Canceled) {
					ev.StopReason = "cancelled"
					ev.ErrorCode = "context_canceled"
				}
				p.recordAuxStageAttempt(execution, true, ev)
				results[idx] = sampleOut{
					inputTokens:  int64(call.PromptTokens),
					outputTokens: int64(call.CompletionTokens),
					costUSD:      cost,
					err:          callErr,
				}
				return
			}
			comments, parseErr := service.ParseFirstPassResponse(call.Content)
			if parseErr != nil {
				ev.Status = "completed"
				ev.StopReason = "parse_error"
				ev.ErrorCode = "response_parse_failed"
				ev.ErrorSummary = parseErr.Error()
				p.recordAuxStageAttempt(execution, true, ev)
				results[idx] = sampleOut{
					inputTokens:  int64(call.PromptTokens),
					outputTokens: int64(call.CompletionTokens),
					costUSD:      cost,
					err:          parseErr,
				}
				return
			}
			if p.spansEnabled() {
				claimIdx := 0
				for ci := range comments {
					if comments[ci].FilePath == "SUMMARY" || comments[ci].FilePath == "CHECK" || strings.TrimSpace(comments[ci].FilePath) == "" {
						continue
					}
					claimIdx++
					comments[ci].LineageID = types.FormatLineageID("first_pass", inv, 1, claimIdx)
				}
			}
			p.recordAuxStageAttempt(execution, true, ev)
			results[idx] = sampleOut{
				comments:     comments,
				inputTokens:  int64(call.PromptTokens),
				outputTokens: int64(call.CompletionTokens),
				costUSD:      cost,
			}
		}(i)
		if i < nSamples-1 {
			select {
			case <-ctx.Done():
			case <-time.After(stagger):
			}
		}
	}
	wg.Wait()

	out := liteFirstPassSamplesOutcome{
		samples:    make([][]types.LineComment, 0, nSamples),
		provider:   info.Provider,
		model:      info.Model,
		durationMS: time.Since(started).Milliseconds(),
	}
	var firstErr error
	for _, r := range results {
		out.inputTokens += r.inputTokens
		out.outputTokens += r.outputTokens
		out.costUSD += r.costUSD
		if r.err != nil {
			if firstErr == nil {
				firstErr = r.err
			}
			continue
		}
		out.succeeded++
		out.rawClaims += len(r.comments)
		out.samples = append(out.samples, r.comments)
	}
	if out.succeeded == 0 && firstErr != nil {
		out.err = firstErr
	}
	return out
}

func invokeFirstPassClient(ctx context.Context, client llm.IClient, prompt string) (llm.ReviewCall, error) {
	if detailed, ok := client.(llm.DetailedReviewClient); ok {
		return detailed.GetReviewDetailed(ctx, prompt)
	}
	type resp struct {
		call llm.ReviewCall
		err  error
	}
	ch := make(chan resp, 1)
	go func() {
		content, pt, ct, tt, err := client.GetReview(prompt)
		ch <- resp{
			call: llm.ReviewCall{
				Content:          content,
				PromptTokens:     pt,
				CompletionTokens: ct,
				TotalTokens:      tt,
			},
			err: err,
		}
	}()
	select {
	case <-ctx.Done():
		return llm.ReviewCall{}, ctx.Err()
	case r := <-ch:
		return r.call, r.err
	}
}

func (p *Poller) finishLiteFirstPass(
	ctx context.Context,
	execution *reviewExecution,
	handle *liteFirstPassHandle,
	base service.AgentConfig,
	sharedDir string,
	owner, repo, baseRef string,
	number int,
	sha string,
	diff string,
	merge *ensemble.MergeResult,
) (*LiteFirstPassReport, []types.LineComment) {
	if handle == nil {
		return nil, nil
	}
	var sampleOut liteFirstPassSamplesOutcome
	select {
	case sampleOut = <-handle.done:
	case <-ctx.Done():
		handle.cancel()
		sampleOut = <-handle.done
	}

	rep := &LiteFirstPassReport{
		Provider:         sampleOut.provider,
		Model:            sampleOut.model,
		SamplesRequested: p.liteFirstPassSamples(),
		SamplesSucceeded: sampleOut.succeeded,
		RawClaims:        sampleOut.rawClaims,
		InputTokens:      sampleOut.inputTokens,
		OutputTokens:     sampleOut.outputTokens,
		CostUSD:          sampleOut.costUSD,
		DurationMS:       sampleOut.durationMS,
	}
	if sampleOut.err != nil {
		rep.Status = "failed"
		rep.Error = sampleOut.err.Error()
		log.Printf("[LITE-FP %s/%s#%d] first pass failed, continuing without it: %v", owner, repo, number, sampleOut.err)
		return rep, nil
	}
	rep.Status = "completed"

	claims, deduped := service.DeduplicateFirstPassClaims(sampleOut.samples, p.spansEnabled())
	rep.DeduplicatedOut = deduped
	rep.CheckedClaims = len(claims)
	if len(claims) == 0 {
		rep.CheckStatus = "skipped"
		return rep, nil
	}

	runID, execAttempt := "", 0
	if execution != nil {
		runID, execAttempt = execution.Job.RunID, execution.ExecutionAttempt
	}
	checkCfg := p.verifyAgentConfigForRun(ctx, base.CloneRootDir, owner, repo, runID, execAttempt)
	if checkCfg.WallClock <= 0 {
		checkCfg.WallClock = base.WallClock
		if checkCfg.WallClock <= 0 {
			checkCfg.WallClock = 3 * time.Minute
		}
	}
	if checkCfg.MaxTurns <= 0 {
		checkCfg.MaxTurns = base.MaxTurns
		if checkCfg.MaxTurns <= 0 {
			checkCfg.MaxTurns = 40
		}
	}
	if checkCfg.LogsDir == "" {
		checkCfg.LogsDir = base.LogsDir
	}
	if checkCfg.GitHubToken == "" {
		checkCfg.GitHubToken = base.GitHubToken
	}
	checkCfg.BasePin = base.BasePin
	rep.CheckModel = checkCfg.Model

	reported := service.FirstPassReportedFindings(merge.Findings)
	checkStart := time.Now().UTC()
	checkRes, checkErr := runFirstPassCheckFn(ctx, checkCfg, p.agentSpawner, service.FirstPassCheckInput{
		Owner: owner, Repo: repo, DefaultBranch: baseRef, PRNumber: number,
		HeadSHA: sha, WorkDir: sharedDir, Diff: diff, Claims: claims, Reported: reported, Slots: p.ensembleSlots,
	})
	checkEnd := time.Now().UTC()
	if checkRes != nil {
		rep.CheckInputTokens = checkRes.InputTokens
		rep.CheckOutputTokens = checkRes.OutputTokens
		rep.CheckCostUSD = checkRes.CostUSD
		rep.CheckDurationMS = checkRes.DurationMS
		if checkRes.ServedModel != "" {
			rep.CheckModel = checkRes.ServedModel
		}
	}
	if rep.CheckDurationMS <= 0 {
		rep.CheckDurationMS = checkEnd.Sub(checkStart).Milliseconds()
	}
	p.recordAuxStageAttempt(execution, true, firstPassCheckAttemptEvent(checkCfg, checkRes, checkStart, checkEnd, checkErr, isWallClockTimeout(ctx, checkErr) || errors.Is(checkErr, context.DeadlineExceeded)))
	if checkErr != nil {
		rep.CheckStatus = "failed"
		rep.CheckError = checkErr.Error()
		log.Printf("[LITE-FP %s/%s#%d] checker failed, continuing without first-pass findings: %v", owner, repo, number, checkErr)
		return rep, nil
	}
	rep.CheckStatus = "completed"

	accepted, rejected := service.EvaluateFirstPassDecisions(claims, checkRes.Decisions, p.spansEnabled())
	rep.Accepted = len(accepted)
	rep.Rejected = len(claims) - len(accepted)

	twinOf := service.FirstPassTwins(claims, checkRes.Decisions, reported)
	twins, added := mergeFirstPassIntoEnsemble(merge, accepted, twinOf, p.spansEnabled())
	rep.Twins = twins
	rep.Added = added
	if added > 0 {
		refreshMergeVerdict(merge)
	}
	return rep, rejected
}

// refreshMergeVerdict keeps the merge's summary unless the findings added
// since it was written call for another verdict.
func refreshMergeVerdict(merge *ensemble.MergeResult) {
	verdict := ensemble.VerdictFor(merge.Findings)
	if merge.Summary != nil && merge.Summary.Verdict == verdict {
		return
	}
	summary := types.SummaryBlock{}
	if merge.Summary != nil {
		summary = *merge.Summary
	}
	// An approve upshot says nothing was found, which no longer holds.
	if summary.Verdict == "approve" {
		summary.Upshot = ""
	}
	summary.Verdict = verdict
	merge.Summary = &summary
}

// A claim the checker named a finder finding's twin (twinOf, by claim id),
// or failing that one NearDuplicate matches, adds support instead of a finding.
func mergeFirstPassIntoEnsemble(merge *ensemble.MergeResult, accepted []types.LineComment, twinOf map[string]string, recordLineage bool) (twins, added int) {
	if merge == nil || len(accepted) == 0 {
		return 0, 0
	}
	ensembleCount := len(merge.Findings)
	if len(merge.Support) < ensembleCount {
		padded := make([]int, ensembleCount)
		copy(padded, merge.Support)
		merge.Support = padded
	}
	boosted := make(map[int]bool, ensembleCount)
	for _, fp := range accepted {
		twinIdx := -1
		if named := twinOf[fp.ID]; named != "" {
			for i := 0; i < ensembleCount; i++ {
				if merge.Findings[i].ID == named {
					twinIdx = i
					break
				}
			}
		}
		for i := 0; twinIdx < 0 && i < ensembleCount; i++ {
			if service.NearDuplicate(merge.Findings[i], fp) {
				twinIdx = i
			}
		}
		if twinIdx >= 0 {
			twins++
			if !boosted[twinIdx] {
				boosted[twinIdx] = true
				merge.Support[twinIdx]++
				merge.Findings[twinIdx].Support = merge.Support[twinIdx]
			}
			if recordLineage && fp.LineageID != "" {
				merge.Findings[twinIdx].AddLineageParent(fp.LineageID)
				merge.Findings[twinIdx].AppendLineageEvent("first_pass_merge", types.LineageActionClustered, "first_pass_twin")
			}
			continue
		}
		added++
		fp.Support = 1
		merge.Findings = append(merge.Findings, fp)
		merge.Support = append(merge.Support, 1)
	}
	return twins, added
}

func firstPassCheckAttemptEvent(cfg service.AgentConfig, res *service.FirstPassCheckResult, started, completed time.Time, err error, timedOut bool) service.ProviderAttemptEvent {
	event := service.ProviderAttemptEvent{
		Stage: "first_pass_check", InvocationNumber: 1, AttemptNumber: 1,
		Provider: providerForBackend(cfg.Backend), Backend: cfg.Backend,
		RequestedModel: cfg.Model, ResolvedModel: cfg.Model, Effort: cfg.Effort,
		StartedAt: &started, CompletedAt: &completed, DurationMS: completed.Sub(started).Milliseconds(),
		Status: "completed", StopReason: "completed", MatcherVersion: "v1",
	}
	if res != nil {
		event.PrimaryServedModel = res.ServedModel
		event.AssistantTurns = res.AssistantTurns
		event.InputTokens = res.InputTokens
		event.CachedInputTokens = res.CachedInputTokens
		event.OutputTokens = res.OutputTokens
		event.ReasoningOutputTokens = res.ReasoningOutputTokens
		event.TotalTokens = res.InputTokens + res.OutputTokens
		event.CostUSD = res.CostUSD
		event.ToolCalls = res.ToolCalls
		event.SubSpans = append([]payload.Span(nil), res.Spans...)
		if res.DurationMS > 0 {
			event.DurationMS = res.DurationMS
		}
	}
	if err != nil {
		event.Status = "failed"
		event.StopReason = "error"
		event.ErrorCode = "first_pass_check_failed"
		event.ErrorSummary = err.Error()
		if timedOut {
			event.StopReason = "wall_clock_timeout"
			event.ErrorCode = "deadline_exceeded"
		}
	}
	return event
}
