package poller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"sort"
	"strings"
	"time"

	"pr-review-server/pkg/reviewer/ensemble"
	"pr-review-server/pkg/reviewer/llm"
	"pr-review-server/pkg/reviewer/payload"
	"pr-review-server/pkg/reviewer/runconfig"
	"pr-review-server/pkg/reviewer/service"
	"pr-review-server/pkg/reviewer/types"
)

// Straggler and relaunch policy for ensemble runs. Slow runs catch no more
// defects than fast ones in replay, so once enough runs are valid the review
// stops waiting at ensembleStragglerFactor times the first valid run's
// duration (never sooner than ensembleStragglerFloor). A run that fails
// within ensembleRelaunchWindow is relaunched once, up to ensembleMaxRelaunches
// per review.
const (
	ensembleStragglerFactor = 2
	ensembleStragglerFloor  = 120 * time.Second
	ensembleMaxRelaunches   = 2
	ensembleCancelDrain     = 30 * time.Second
)

var ensembleRelaunchWindow = 60 * time.Second

// ensembleFallbackMergeModel writes the merge when the configured merge model
// fails; the deterministic merge follows if both do.
const ensembleFallbackMergeModel = runconfig.EnsembleModel

// EnsembleRun is one agent run's outcome, for telemetry.
type EnsembleRun struct {
	Invocation     int     `json:"invocation"`
	Status         string  `json:"status"` // valid, valid_unmerged, parse_fallback, failed, cancelled
	Error          string  `json:"error,omitempty"`
	ErrorClass     string  `json:"error_class,omitempty"`
	DurationMS     int64   `json:"duration_ms"`
	Findings       int     `json:"findings"`
	CostUSD        float64 `json:"cost_usd"`
	InputTokens    int64   `json:"input_tokens"`
	OutputTokens   int64   `json:"output_tokens"`
	AssistantTurns int     `json:"assistant_turns,omitempty"`
	Relaunch       bool    `json:"relaunch,omitempty"`
	Merged         bool    `json:"merged"`
	BudgetUnits    int     `json:"budget_units"`
	ServedModel    string  `json:"served_model,omitempty"`
	RequestedFrom  string  `json:"requested_model,omitempty"`
	// Comments are the run's own findings, kept in the sidecar so a merge
	// can be compared with the runs it merged.
	Comments []ensembleComment `json:"comments,omitempty"`
}

type ensembleComment struct {
	ID        string `json:"id,omitempty"`
	File      string `json:"file"`
	Line      int    `json:"line"`
	Severity  string `json:"severity"`
	Comment   string `json:"comment"`
	LineageID string `json:"lineage_id,omitempty"`
}

// EnsembleReport is the review-level account of an ensemble run.
type EnsembleReport struct {
	Runs         []EnsembleRun        `json:"runs"`
	Launched     int                  `json:"launched"`
	Valid        int                  `json:"valid"`
	Merged       int                  `json:"merged"`
	Relaunches   int                  `json:"relaunches"`
	StopReason   string               `json:"stop_reason"` // quorum, straggler_cutoff, all_finished, fallback
	QuorumMS     int64                `json:"quorum_ms"`
	Fallback     string               `json:"fallback,omitempty"`
	Merge        ensemble.MergeResult `json:"merge"`
	MergeModel   string               `json:"merge_model"`
	TotalCostUSD float64              `json:"total_cost_usd"`
	FirstPass    *LiteFirstPassReport `json:"first_pass,omitempty"`
	Verify       *VerifyReport        `json:"verify,omitempty"`
	Gate         *GateReport          `json:"gate,omitempty"`
	Rewrite      *RewriteReport       `json:"rewrite,omitempty"`
}

type ensembleOutcome struct {
	invocation int
	relaunch   bool
	invoked    bool
	review     *service.AgentReview
	err        error
	started    time.Time
	finished   time.Time
}

var errEnsembleTooFewValid = errors.New("ensemble: too few valid runs")

// ensembleErrorClassCheckout marks a run that failed before a model was called.
const ensembleErrorClassCheckout = "checkout"

// runEnsembleAgent runs one agent of an ensemble, runFallbackAgent the
// fallback profile's single agent, and prepareEnsembleCheckout makes the
// worktree the ensemble's runs share; tests replace all three.
var (
	runEnsembleAgent        = service.RunAgentReview
	runFallbackAgent        = service.RunAgentReview
	prepareEnsembleCheckout = service.PrepareSharedCheckout
)

// runEnsembleStage runs the ensemble and returns its merged review in the
// shape of a single agent's output, so the rest of the pipeline is unchanged.
// With too few valid runs it runs the fallback profile's single agent.
func (p *Poller) runEnsembleStage(ctx context.Context, execution *reviewExecution, base service.AgentConfig, result *service.ReviewResult) (*service.AgentReview, error) {
	pr := execution.Job.PR
	ens := execution.Job.Config.Effective.Ensemble
	started := time.Now()
	review, report, err := p.runEnsembleAgentsWithResult(ctx, execution, ens, base, pr.Owner, pr.Repo, result.BaseRef, pr.Number, pr.CommitSHA, result)
	defer func() { execution.Ensemble = &report }()
	p.recordEnsembleFinderOutcomes(report.Runs, base.Model)
	if errors.Is(err, errEnsembleTooFewValid) {
		report.StopReason, report.Fallback = "fallback", ens.FallbackProfile
		logEnsembleReport(pr.Owner, pr.Repo, pr.Number, report)
		fallback, ferr := p.ensembleFallbackConfig(execution.Job.Config, base)
		if ferr != nil {
			return nil, fmt.Errorf("%w: fallback config: %w", errEnsembleTooFewValid, ferr)
		}
		fallback.Invocation = report.Launched + 1
		out, runErr := runFallbackAgent(ctx, fallback, p.agentSpawner, pr.Owner, pr.Repo, result.BaseRef, pr.Number, pr.CommitSHA, result.Comments)
		if runErr != nil {
			return nil, fmt.Errorf("%w: fallback failed: %w", errEnsembleTooFewValid, runErr)
		}
		p.recordAgentPrepSpans(execution, out, fallback.Invocation)
		out.CostUSD += report.TotalCostUSD
		out.DurationMS = time.Since(started).Milliseconds()
		if runconfig.LiteHygieneEnabled() && ens.MinSupportCritical > 1 {
			report.Merge.Report.SupportDowngraded += capLoneRunCriticals(out.Comments)
		}
		if g := p.qualityGateReview(ctx, execution, base, result, out); g != nil {
			report.Gate = g
			if g.Mode == gateModeOn {
				out.CostUSD += g.CostUSD
			}
		}
		if r := p.rewriteReview(ctx, execution, base, out); r != nil {
			report.Rewrite = r
			if r.Mode == gateModeOn {
				out.CostUSD += r.CostUSD
			}
		}
		return out, nil
	}
	if err != nil {
		return nil, err
	}
	logEnsembleReport(pr.Owner, pr.Repo, pr.Number, report)
	if v := p.verifyEnsembleReview(ctx, execution, base, result, review); v != nil {
		report.Verify = v
		if v.Sync {
			logVerify(execution.Job, *v)
			cost := v.AgentCostUSD
			if v.Call != nil {
				cost += v.Call.CostUSD
			}
			report.TotalCostUSD += cost
			review.CostUSD += cost
		}
	}
	if g := p.qualityGateReview(ctx, execution, base, result, review); g != nil {
		report.Gate = g
		if g.Mode == gateModeOn {
			report.TotalCostUSD += g.CostUSD
			review.CostUSD += g.CostUSD
		}
	}
	if r := p.rewriteReview(ctx, execution, base, review); r != nil {
		report.Rewrite = r
		if r.Mode == gateModeOn {
			report.TotalCostUSD += r.CostUSD
			review.CostUSD += r.CostUSD
		}
	}
	refs := service.ResolvePriorRefs(review.Comments, base.PriorFindings)
	if shown := len(service.VisiblePriorFindings(base.PriorFindings)); shown > 0 || refs.Unlisted > 0 {
		log.Printf("[ENSEMBLE] %s/%s#%d prior findings: shown=%d prior_ids=%d related=%d unlisted=%d duplicate=%d",
			pr.Owner, pr.Repo, pr.Number, shown, refs.PriorIDs, refs.Related, refs.Unlisted, refs.Duplicate)
	}
	return review, nil
}

// capLoneRunCriticals applies the ensemble's support rule to the fallback
// run, which by construction has support 1 behind every CRITICAL.
func capLoneRunCriticals(comments []types.LineComment) int {
	downgraded := 0
	for i := range comments {
		if comments[i].FilePath != "SUMMARY" && comments[i].FilePath != "CHECK" && strings.EqualFold(strings.TrimSpace(comments[i].Importance), "CRITICAL") {
			comments[i].Importance = "MEDIUM"
			comments[i].AppendLineageEvent("ensemble_merge", types.LineageActionDemoted, "lone_run_critical")
			downgraded++
		}
	}
	return downgraded
}

// ensembleFallbackConfig is the single-agent config of the run's fallback
// profile, keeping the run's clone, credentials and observers. A wall clock
// the caller chose carries over as given, and a max_turns the caller chose
// caps the fallback's own (the two backends count turns in different units,
// so it never raises it).
func (p *Poller) ensembleFallbackConfig(run runconfig.Snapshot, base service.AgentConfig) (service.AgentConfig, error) {
	if run.Effective.Ensemble == nil {
		return base, errors.New("run has no ensemble")
	}
	eff, err := runconfig.Expand(run.Effective.Ensemble.FallbackProfile, runconfig.Effective{})
	if err != nil {
		return base, err
	}
	if run.Sources["agent.max_turns"] == runconfig.SourceRequest && run.Effective.Agent.MaxTurns < eff.Agent.MaxTurns {
		eff.Agent.MaxTurns = run.Effective.Agent.MaxTurns
	}
	cfg := base
	cfg.SharedCheckout = ""
	cfg.Backend, cfg.Model, cfg.Effort = eff.Agent.Backend, eff.Agent.Model, eff.Agent.Effort
	cfg.Tools, cfg.Prompt, cfg.MaxTurns = eff.Agent.Tools, eff.Agent.Prompt, eff.Agent.MaxTurns
	if run.Sources["agent.wall_clock_seconds"] == runconfig.SourceRequest {
		cfg.WallClock = time.Duration(run.Effective.Agent.WallClockSeconds) * time.Second
		cfg.CappedDiffWallClock, cfg.SizeWallClock = 0, nil
	} else {
		cfg.WallClock = time.Duration(eff.Agent.WallClockSeconds) * time.Second
		cfg.CappedDiffWallClock = time.Duration(runconfig.CappedDiffWallClockSeconds(eff)) * time.Second
		cfg.SizeWallClock = sizeWallClock(eff, p.wallClockCeiling())
	}
	cfg.Invocation = 0
	return cfg, nil
}

func (p *Poller) runEnsembleAgents(ctx context.Context, ens *runconfig.Ensemble, base service.AgentConfig, owner, repo, baseRef string, number int, sha string) (*service.AgentReview, EnsembleReport, error) {
	return p.runEnsembleAgentsForExecution(ctx, nil, ens, base, owner, repo, baseRef, number, sha)
}

func (p *Poller) runEnsembleAgentsForExecution(ctx context.Context, execution *reviewExecution, ens *runconfig.Ensemble, base service.AgentConfig, owner, repo, baseRef string, number int, sha string) (*service.AgentReview, EnsembleReport, error) {
	return p.runEnsembleAgentsWithResult(ctx, execution, ens, base, owner, repo, baseRef, number, sha, nil)
}

func (p *Poller) runEnsembleAgentsWithResult(ctx context.Context, execution *reviewExecution, ens *runconfig.Ensemble, base service.AgentConfig, owner, repo, baseRef string, number int, sha string, result *service.ReviewResult) (*service.AgentReview, EnsembleReport, error) {
	start := time.Now()
	// One read-only worktree serves every run (the OpenRouter agents run in
	// a read-only sandbox). If it cannot be made, each run clones its own.
	checkoutStart := time.Now().UTC()
	dir, cleanup, checkoutErr := prepareEnsembleCheckout(ctx, base, owner, repo, baseRef, number, sha)
	p.recordStageSpan(execution, payload.Span{
		Stage:  "shared_checkout",
		Start:  checkoutStart,
		End:    time.Now().UTC(),
		Status: stageSpanStatus(ctx, checkoutErr),
	})
	if checkoutErr == nil {
		base.SharedCheckout = dir
		defer func() {
			if cerr := cleanup(); cerr != nil {
				log.Printf("[ENSEMBLE %s/%s#%d] shared checkout cleanup failed: %v", owner, repo, number, cerr)
			}
		}()
	} else {
		log.Printf("[ENSEMBLE %s/%s#%d] shared checkout failed, runs clone their own: %v", owner, repo, number, checkoutErr)
	}
	parentCtx := ctx
	ctx, cancelAll := context.WithCancel(ctx)
	defer cancelAll()
	var fpHandle *liteFirstPassHandle
	if p.liteFirstPassEnabled() {
		fpHandle = p.startLiteFirstPass(parentCtx, execution, base.SharedCheckout, result)
	}
	results := make(chan ensembleOutcome, ens.Runs+ensembleMaxRelaunches)
	cancels := map[int]context.CancelFunc{}
	launchStarted := map[int]time.Time{}
	var report EnsembleReport
	launch := func(invocation int, relaunch bool) {
		runCtx, cancel := context.WithCancel(ctx)
		cancels[invocation] = cancel
		launchStarted[invocation] = time.Now().UTC()
		report.Launched++
		go func() {
			o := ensembleOutcome{invocation: invocation, relaunch: relaunch, started: time.Now()}
			defer func() { o.finished = time.Now(); results <- o }()
			if p.ensembleSlots != nil {
				waitStart := time.Now().UTC()
				var waitErr error
				var acquired bool
				func() {
					defer func() {
						p.recordStageSpan(execution, payload.Span{
							Stage:      "slot_wait",
							Invocation: invocation,
							Start:      waitStart,
							End:        time.Now().UTC(),
							Status:     stageSpanStatus(runCtx, waitErr),
						})
					}()
					select {
					case p.ensembleSlots <- struct{}{}:
						acquired = true
						waitErr = runCtx.Err()
					case <-runCtx.Done():
						waitErr = runCtx.Err()
					}
				}()
				if acquired {
					defer func() { <-p.ensembleSlots }()
				}
				if waitErr != nil {
					o.err = waitErr
					return
				}
			}
			o.invoked = true
			cfg := base
			cfg.Invocation = invocation
			o.review, o.err = runEnsembleAgent(runCtx, cfg, p.agentSpawner, owner, repo, baseRef, number, sha, nil)
		}()
	}
	for i := 1; i <= ens.Runs; i++ {
		launch(i, false)
	}
	next := ens.Runs + 1
	var valid, all []ensembleOutcome
	var cutoff <-chan time.Time
	var firstValidAt time.Time
	pending := report.Launched
	report.StopReason = "all_finished"
wait:
	for pending > 0 {
		select {
		case o := <-results:
			pending--
			all = append(all, o)
			if o.err == nil && o.review != nil && !o.review.ParseFallback {
				valid = append(valid, o)
				if len(valid) == 1 {
					firstValidAt = o.finished.UTC()
					first := o.finished.Sub(start)
					cutoff = time.After(max(ensembleStragglerFloor, ensembleStragglerFactor*first) - first)
				}
				if len(valid) >= ens.Quorum {
					report.StopReason = "quorum"
					break wait
				}
				continue
			}
			if report.Relaunches < ensembleMaxRelaunches && o.finished.Sub(o.started) < ensembleRelaunchWindow && ctx.Err() == nil {
				report.Relaunches++
				launch(next, true)
				next++
				pending++
			}
		case <-cutoff:
			if len(valid) >= ens.MinValid {
				report.StopReason = "straggler_cutoff"
				break wait
			}
		case <-ctx.Done():
			break wait
		}
	}
	quorumEnd := time.Now().UTC()
	report.QuorumMS = time.Since(start).Milliseconds()
	if !firstValidAt.IsZero() {
		quorumStatus := "completed"
		if ctx.Err() != nil && report.StopReason != "quorum" && report.StopReason != "straggler_cutoff" {
			quorumStatus = stageSpanStatus(ctx, ctx.Err())
		} else if len(valid) < ens.MinValid {
			quorumStatus = "failed"
		}
		p.recordStageSpan(execution, payload.Span{
			Stage:      "quorum_wait",
			Start:      firstValidAt,
			End:        quorumEnd,
			Status:     quorumStatus,
			StopReason: report.StopReason,
		})
	}
	parentDeadline := report.StopReason != "quorum" && report.StopReason != "straggler_cutoff" &&
		(errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(context.Cause(ctx), errReviewRunBudgetExceeded))
	drainStart := time.Now().UTC()
	cancelled := map[int]bool{}
	for inv, cancel := range cancels {
		if !containsInvocation(all, inv) {
			if !parentDeadline {
				cancelled[inv] = true
			}
			cancel()
		}
	}
	drainPending := pending
	all = drainEnsemble(results, all, pending)
	drainEnd := time.Now().UTC()
	if drainPending > 0 {
		drainStatus := "completed"
		if len(all) < report.Launched {
			drainStatus = "timeout"
		}
		p.recordStageSpan(execution, payload.Span{
			Stage:  "ensemble_drain",
			Start:  drainStart,
			End:    drainEnd,
			Status: drainStatus,
		})
	}
	if p.spansEnabled() && execution != nil {
		for _, o := range all {
			if o.review != nil {
				p.recordAgentPrepSpans(execution, o.review, o.invocation)
			}
		}
		execution.reconcileEnsembleFinderSpans(all, launchStarted, cancelled, parentDeadline, drainEnd)
	}
	report.Valid = len(valid)
	sort.Slice(valid, func(a, b int) bool { return valid[a].invocation < valid[b].invocation })
	if len(valid) > ens.Quorum {
		valid = valid[:ens.Quorum]
	}
	if len(valid) < ens.MinValid {
		if fpHandle != nil {
			fpHandle.cancel()
			<-fpHandle.done
		}
		report.Runs, report.TotalCostUSD = ensembleRuns(all, nil, cancelled, parentDeadline, execution, p.spansEnabled())
		if ctx.Err() != nil {
			return nil, report, ctx.Err()
		}
		return nil, report, errEnsembleTooFewValid
	}
	report.Merged = len(valid)
	report.Runs, report.TotalCostUSD = ensembleRuns(all, valid, cancelled, parentDeadline, execution, p.spansEnabled())
	runs := make([][]types.LineComment, len(valid))
	for i, o := range valid {
		runs[i] = o.review.Comments
	}
	merge, model, mergeCost := p.mergeEnsemble(ctx, execution, ens, runs)
	if p.liteFirstPassEnabled() || p.publishSupportBarEnabled() {
		for i := range merge.Findings {
			if i < len(merge.Support) {
				merge.Findings[i].Support = merge.Support[i]
			}
		}
	}
	var fpRejected []types.LineComment
	if fpHandle != nil {
		diff := base.APIDiff
		if result != nil && result.Diff != "" {
			diff = result.Diff
		}
		var fpRep *LiteFirstPassReport
		fpRep, fpRejected = p.finishLiteFirstPass(parentCtx, execution, fpHandle, base, base.SharedCheckout, owner, repo, baseRef, number, sha, diff, &merge)
		report.FirstPass = fpRep
		if fpRep != nil {
			report.TotalCostUSD += fpRep.CostUSD + fpRep.CheckCostUSD
		}
	}
	report.Merge, report.MergeModel = merge, model
	report.TotalCostUSD += mergeCost
	out := ensembleReview(valid, merge, report, time.Since(start))
	if len(fpRejected) > 0 {
		out.DroppedFindings = append(out.DroppedFindings, fpRejected...)
	}
	if report.FirstPass != nil {
		out.InputTokens += report.FirstPass.InputTokens + report.FirstPass.CheckInputTokens
		out.OutputTokens += report.FirstPass.OutputTokens + report.FirstPass.CheckOutputTokens
	}
	return out, report, nil
}

// mergeEnsemble merges with the configured model, then the fallback model,
// then deterministically; it returns the result, the model that wrote it, and
// the combined cost of all author calls attempted.
func (p *Poller) mergeEnsemble(ctx context.Context, execution *reviewExecution, ens *runconfig.Ensemble, runs [][]types.LineComment) (ensemble.MergeResult, string, float64) {
	opts := ensemble.Options{
		RecordLineage: p.spansEnabled(),
		MergeAttempt:  1,
	}
	if runconfig.LiteHygieneEnabled() {
		opts.MinSupportCritical = ens.MinSupportCritical
	}
	if p.cfg.OpenRouterAPIKey == "" {
		return ensemble.Merge(ctx, runs, nil, opts), "deterministic", 0
	}
	var last ensemble.MergeResult
	totalCost := 0.0
	attempt := 0
	for _, m := range []string{ens.MergeModel, ensembleFallbackMergeModel} {
		if m == "" {
			continue
		}
		attempt++
		opts.MergeAttempt = attempt
		started := time.Now().UTC()
		client := llm.NewOpenRouterClient(p.cfg.OpenRouterAPIKey, p.cfg.OpenRouterBaseURL, m, false)
		last = ensemble.Merge(ctx, runs, &ensemble.LLMAuthor{Client: client, Model: m}, opts)
		completed := time.Now().UTC()
		totalCost += last.Call.CostUSD
		if last.Method == "author" || last.AuthorErr != "" {
			p.recordAuxStageAttempt(execution, true, ensembleMergeAttemptEvent(m, attempt, last, started, completed, last.AuthorTimedOut || isWallClockTimeout(ctx, nil)))
		}
		if last.Method == "author" || last.AuthorErr == "" {
			return last, m, totalCost
		}
		log.Printf("[ENSEMBLE] merge author %s failed: %s", m, last.AuthorErr)
	}
	return last, "deterministic", totalCost
}

func ensembleMergeAttemptEvent(model string, attemptNumber int, res ensemble.MergeResult, started, completed time.Time, timedOut bool) service.ProviderAttemptEvent {
	requested := res.Call.RequestedModel
	if requested == "" {
		requested = model
	}
	durationMS := res.Call.Latency.Milliseconds()
	if durationMS <= 0 {
		durationMS = completed.Sub(started).Milliseconds()
	}
	event := service.ProviderAttemptEvent{
		Stage: "ensemble_merge", InvocationNumber: 1, AttemptNumber: attemptNumber,
		Provider: "openrouter", Backend: "openrouter_api",
		RequestedModel: requested, ResolvedModel: requested,
		PrimaryServedModel:    res.Call.ServedModel,
		InputTokens:           int64(res.Call.PromptTokens),
		CachedInputTokens:     int64(res.Call.CachedTokens),
		OutputTokens:          int64(res.Call.CompletionTokens),
		ReasoningOutputTokens: int64(res.Call.ReasoningTokens),
		TotalTokens:           int64(res.Call.PromptTokens + res.Call.CompletionTokens),
		CostUSD:               res.Call.CostUSD,
		StartedAt:             &started, CompletedAt: &completed, DurationMS: durationMS,
		Status: "completed", StopReason: "completed", MatcherVersion: "v1",
	}
	if res.Call.GenerationID != "" {
		event.GenerationIDs = []string{res.Call.GenerationID}
	}
	if res.AuthorErr != "" {
		event.Status = "failed"
		event.StopReason = "error"
		event.ErrorCode = "ensemble_merge_failed"
		event.ErrorSummary = res.AuthorErr
		if timedOut {
			event.StopReason = "wall_clock_timeout"
			event.ErrorCode = "deadline_exceeded"
		}
	}
	return event
}

// ensembleReview presents the merge as one agent's output. Run-level fields
// (diff source, cited files, clone) come from the merged runs.
func ensembleReview(valid []ensembleOutcome, merge ensemble.MergeResult, report EnsembleReport, elapsed time.Duration) *service.AgentReview {
	first := valid[0].review
	var inScope, droppedFindings []types.LineComment
	hasLineage := false
	for _, f := range merge.Findings {
		if f.LineageID != "" {
			hasLineage = true
			break
		}
	}
	if hasLineage {
		var droppedScope []types.LineComment
		inScope, droppedScope = service.SplitCommentsInScope(merge.Findings, first.Scope)
		for _, d := range droppedScope {
			if d.LineageID == "" || d.FilePath == "SUMMARY" || d.FilePath == "CHECK" {
				continue
			}
			d.AppendLineageEvent("scope_filter", types.LineageActionDropped, "inherited_path")
			droppedFindings = append(droppedFindings, d)
		}
	} else {
		inScope = service.CommentsInScope(merge.Findings, first.Scope)
	}
	out := &service.AgentReview{
		Comments:          append(append([]types.LineComment(nil), inScope...), types.LineComment{FilePath: "SUMMARY", Summary: merge.Summary}),
		DroppedFindings:   droppedFindings,
		DiffSource:        first.DiffSource,
		Scope:             first.Scope,
		CloneDir:          first.CloneDir,
		LogPath:           first.LogPath,
		RequestedModel:    first.RequestedModel,
		ServedModel:       first.ServedModel,
		Backend:           first.Backend,
		Effort:            first.Effort,
		DurationMS:        elapsed.Milliseconds(),
		CostUSD:           report.TotalCostUSD,
		CitedFileContents: map[string]string{},
	}
	for _, o := range valid {
		r := o.review
		out.InputTokens += r.InputTokens
		out.OutputTokens += r.OutputTokens
		out.AssistantTurns += r.AssistantTurns
		out.BudgetUnitsUsed += r.BudgetUnitsUsed
		out.PrepDurationMS = max(out.PrepDurationMS, r.PrepDurationMS)
		out.DroppedFindings = append(out.DroppedFindings, r.DroppedFindings...)
		for k, v := range r.CitedFileContents {
			out.CitedFileContents[k] = v
		}
	}
	return out
}

// drainEnsemble collects runs still in flight after cancellation, waiting a
// bounded time so their worktrees are cleaned up before the job moves on.
func drainEnsemble(results <-chan ensembleOutcome, all []ensembleOutcome, pending int) []ensembleOutcome {
	deadline := time.After(ensembleCancelDrain)
	for ; pending > 0; pending-- {
		select {
		case o := <-results:
			all = append(all, o)
		case <-deadline:
			return all
		}
	}
	return all
}

// ensembleRuns labels every run: merged ("valid"), valid but finished after
// the quorum ("valid_unmerged"), unparseable ("parse_fallback"), stopped by
// the ensemble ("cancelled", whatever error the cancellation surfaced as),
// or "failed".
func ensembleRuns(all, merged []ensembleOutcome, cancelled map[int]bool, parentDeadline bool, execution *reviewExecution, spansEnabled bool) ([]EnsembleRun, float64) {
	var runs []EnsembleRun
	total := 0.0
	for _, o := range all {
		r := EnsembleRun{Invocation: o.invocation, Relaunch: o.relaunch, DurationMS: o.finished.Sub(o.started).Milliseconds()}
		switch {
		case containsInvocation(merged, o.invocation):
			r.Status, r.Merged = "valid", true
		case o.err == nil && o.review != nil && o.review.ParseFallback:
			r.Status = "parse_fallback"
		case o.err == nil && o.review != nil:
			r.Status = "valid_unmerged"
		case !o.invoked || cancelled[o.invocation] || (!parentDeadline && errors.Is(o.err, context.Canceled)):
			r.Status = "cancelled"
		default:
			r.Status, r.Error = "failed", errString(o.err)
			if errors.Is(o.err, service.ErrCloneFailed) || errors.Is(o.err, service.ErrCloneTimeout) {
				r.ErrorClass = ensembleErrorClassCheckout
			}
		}
		if o.review != nil {
			r.Findings = len(o.review.Comments)
			r.CostUSD, r.InputTokens, r.OutputTokens = o.review.CostUSD, o.review.InputTokens, o.review.OutputTokens
			r.BudgetUnits, r.ServedModel, r.RequestedFrom = o.review.BudgetUnitsUsed, o.review.ServedModel, o.review.RequestedModel
			if spansEnabled {
				r.AssistantTurns = o.review.AssistantTurns
			}
			total += o.review.CostUSD
			for _, c := range o.review.Comments {
				ec := ensembleComment{File: c.FilePath, Line: c.LineNumber, Severity: c.Importance, Comment: c.CommentBody, LineageID: c.LineageID}
				if spansEnabled {
					ec.ID = c.ID
				}
				r.Comments = append(r.Comments, ec)
			}
		} else if spansEnabled {
			if ev, ok := execution.providerAttempt("agent", o.invocation, 1); ok {
				cost := sanitizeCost(ev.CostUSD)
				r.CostUSD = cost
				r.InputTokens = ev.InputTokens
				r.OutputTokens = ev.OutputTokens
				r.AssistantTurns = ev.AssistantTurns
				r.BudgetUnits = ev.BudgetUnitsUsed
				r.ServedModel = ev.PrimaryServedModel
				r.RequestedFrom = ev.RequestedModel
				if r.RequestedFrom == "" {
					r.RequestedFrom = ev.ResolvedModel
				}
				total += cost
			}
		}
		runs = append(runs, r)
	}
	sort.Slice(runs, func(a, b int) bool { return runs[a].Invocation < runs[b].Invocation })
	return runs, total
}

func containsInvocation(os []ensembleOutcome, inv int) bool {
	for _, o := range os {
		if o.invocation == inv {
			return true
		}
	}
	return false
}

func logEnsembleReport(owner, repo string, number int, r EnsembleReport) {
	b, _ := json.Marshal(r)
	log.Printf("[ENSEMBLE %s/%s#%d] %s", owner, repo, number, b)
}

// ensembleSidecar is the report as stored in the review sidecar: the merged
// findings themselves are already the sidecar's findings.
type ensembleSidecar struct {
	Runs         []EnsembleRun        `json:"runs"`
	Launched     int                  `json:"launched"`
	Valid        int                  `json:"valid"`
	Merged       int                  `json:"merged"`
	Relaunches   int                  `json:"relaunches"`
	StopReason   string               `json:"stop_reason"`
	QuorumMS     int64                `json:"quorum_ms"`
	Fallback     string               `json:"fallback,omitempty"`
	MergeMethod  string               `json:"merge_method"`
	MergeModel   string               `json:"merge_model"`
	MergeError   string               `json:"merge_error,omitempty"`
	MergeCall    llm.Call             `json:"merge_call"`
	Clusters     int                  `json:"clusters"`
	Guard        ensemble.Report      `json:"guard"`
	Support      []int                `json:"support"`
	TotalCostUSD float64              `json:"total_cost_usd"`
	FirstPass    *LiteFirstPassReport `json:"first_pass,omitempty"`
	Verify       *VerifyReport        `json:"verify,omitempty"`
	Gate         *GateReport          `json:"gate,omitempty"`
	Rewrite      *RewriteReport       `json:"rewrite,omitempty"`
}

// sidecar returns the compact form, or nil (no sidecar field) for a nil report.
func (r *EnsembleReport) sidecar() any {
	if r == nil {
		return nil
	}
	return ensembleSidecar{
		Runs: r.Runs, Launched: r.Launched, Valid: r.Valid, Merged: r.Merged, Relaunches: r.Relaunches,
		StopReason: r.StopReason, QuorumMS: r.QuorumMS, Fallback: r.Fallback,
		MergeMethod: r.Merge.Method, MergeModel: r.MergeModel, MergeError: r.Merge.AuthorErr, MergeCall: r.Merge.Call,
		Clusters: r.Merge.Clusters, Guard: r.Merge.Report, Support: r.Merge.Support, TotalCostUSD: r.TotalCostUSD,
		FirstPass: r.FirstPass, Verify: r.Verify, Gate: r.Gate, Rewrite: r.Rewrite,
	}
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
