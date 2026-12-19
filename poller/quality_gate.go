package poller

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"pr-review-server/pkg/grader"
	"pr-review-server/pkg/publisher"
	"pr-review-server/pkg/reviewer/ensemble"
	"pr-review-server/pkg/reviewer/payload"
	"pr-review-server/pkg/reviewer/service"
	"pr-review-server/pkg/reviewer/types"
)

const (
	gateModeShadow = "shadow"
	gateModeOn     = "on"
)

// GateReport is what the quality gate did on one review.
type GateReport struct {
	Mode             string            `json:"mode"`
	Status           string            `json:"status"`
	Skip             string            `json:"skip,omitempty"`
	Graded           int               `json:"graded"`
	Grades           map[string]int    `json:"grades"`
	FindingDecisions map[string]string `json:"finding_decisions,omitempty"`
	Dropped          int               `json:"dropped"`
	Demoted          int               `json:"demoted"`
	Lowered          int               `json:"lowered,omitempty"`
	Folded           int               `json:"folded,omitempty"`
	Retried          bool              `json:"retried,omitempty"`
	CostUSD          float64           `json:"cost_usd"`
	DurationMS       int64             `json:"duration_ms"`
	Error            string            `json:"error,omitempty"`
}

// gateItem is one decision as logged for review in shadow mode.
type gateItem struct {
	LineageID string `json:"lineage_id,omitempty"`
	File      string `json:"file"`
	Line      int    `json:"line"`
	Severity  string `json:"severity"`
	Grade     string `json:"grade"`
	Category  string `json:"category"`
	Reason    string `json:"reason"`
	Headline  string `json:"headline"`
}

var (
	gateRunFn      = service.RunAgentGrade
	gateBackground = make(chan struct{}, 4)
	gateSpendMu    sync.Mutex
	gateSpendDay   string
	gateSpend      float64
)

func gateSpent(day string, add float64) float64 {
	gateSpendMu.Lock()
	defer gateSpendMu.Unlock()
	if gateSpendDay != day {
		gateSpendDay, gateSpend = day, 0
	}
	gateSpend += add
	return gateSpend
}

// gateTimeoutAllowance is the time on mode adds to an ensemble review.
func (p *Poller) gateTimeoutAllowance() time.Duration {
	if p.cfg == nil || p.cfg.QualityGate != gateModeOn {
		return 0
	}
	return time.Duration(p.cfg.GraderWallClockSec) * time.Second
}

// qualityGateReview grades every finding a publish-bound Lite (ensemble)
// review is about to post with the grader rubric, including the fallback
// run's review. In on mode a BAD grade keeps the finding off GitHub (a
// CRITICAL is posted as a LOW note instead); shadow mode only records. On
// mode also grades a dashboard-only review when VerifyDashboardRuns is set,
// within a share of the budget, so its merge confidence counts the same
// findings a posted review's would. Any failure leaves the review as it was,
// and every outcome logs a [GATE] line.
func (p *Poller) qualityGateReview(ctx context.Context, execution *reviewExecution, base service.AgentConfig, result *service.ReviewResult, review *service.AgentReview) *GateReport {
	if p.cfg == nil || (p.cfg.QualityGate != gateModeShadow && p.cfg.QualityGate != gateModeOn) {
		return nil
	}
	rep := &GateReport{Mode: p.cfg.QualityGate, Grades: map[string]int{}}
	job := execution.Job
	skip := func(why string) *GateReport {
		rep.Status, rep.Skip = "skipped", why
		log.Printf("[GATE %s/%s#%d] {\"mode\":%q,\"status\":\"skipped\",\"skip\":%q}", job.PR.Owner, job.PR.Repo, job.PR.Number, rep.Mode, why)
		return rep
	}
	budget := p.cfg.QualityGateBudgetUSD
	if !p.reviewPublishBound(job) {
		if rep.Mode != gateModeOn || !p.cfg.VerifyDashboardRuns {
			return skip("not_publish_bound")
		}
		budget *= verifyUnpostedBudgetShare
	}
	prior, posted := gatePriors(p.priorFindingsFor(job.PR.Owner, job.PR.Repo, job.PR.Number, job.PR.Author))
	var items []grader.Item
	var index []int
	for i, c := range review.Comments {
		if c.FilePath == "SUMMARY" || c.FilePath == "CHECK" || c.Inactive || c.Verification.Suppresses() {
			continue
		}
		kind := grader.KindSummaryNote
		if !strings.EqualFold(strings.TrimSpace(c.Importance), "LOW") {
			kind = grader.KindInline
		}
		items = append(items, grader.Item{ID: "F" + strconv.Itoa(len(items)+1), Kind: kind, File: c.FilePath, Line: c.LineNumber, Severity: strings.ToLower(c.Importance), Comment: c.CommentBody,
			AlreadyPosted: posted[payload.Fingerprint(c.FilePath, c.LineNumber, c.CommentBody)]})
		index = append(index, i)
	}
	if len(items) == 0 {
		return skip("no_findings")
	}
	day := time.Now().UTC().Format("2006-01-02")
	if budget > 0 && gateSpent(day, 0) >= budget {
		return skip("over_budget")
	}
	in := service.GradeAgentInput{Owner: job.PR.Owner, Repo: job.PR.Repo, PRNumber: job.PR.Number, DefaultBranch: result.BaseRef,
		HeadSHA: job.PR.CommitSHA, Title: result.PRTitle, Body: result.PRBody, Items: items, Prior: prior}
	if review.Scope != nil {
		in.BaseSHA = review.Scope.MergeBase
	}
	cfg := p.verifyAgentConfigForRun(ctx, base.CloneRootDir, job.PR.Owner, job.PR.Repo, job.RunID, execution.ExecutionAttempt)
	cfg.Backend, cfg.Model = service.AgentBackendClaude, p.cfg.GraderModel
	cfg.WallClock = time.Duration(p.cfg.GraderWallClockSec) * time.Second
	cfg.MaxTurns = p.cfg.GraderMaxTurns

	if rep.Mode == gateModeShadow {
		// The background run gets its own report and findings, so nothing it
		// writes is shared with the review the caller keeps publishing.
		r := GateReport{Mode: rep.Mode, Grades: map[string]int{}}
		comments := append([]types.LineComment(nil), review.Comments...)
		run := gateRunFn
		select {
		case gateBackground <- struct{}{}:
			go func() {
				defer func() { <-gateBackground }()
				gctx, cancel := context.WithTimeout(context.Background(), cfg.WallClock)
				defer cancel()
				p.runGate(gctx, execution, run, cfg, in, comments, index, &r, day, false)
			}()
			rep.Status = "pending"
		default:
			return skip("busy")
		}
		return rep
	}
	if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) < cfg.WallClock {
		return skip("deadline")
	}
	gctx, cancel := context.WithTimeout(ctx, cfg.WallClock)
	defer cancel()
	p.runGate(gctx, execution, gateRunFn, cfg, in, review.Comments, index, rep, day, true)
	return rep
}

// A first-pass finding the gate calls a duplicate repeats one the report
// already lists, so it is folded away instead of listed twice.
const gateCategoryDuplicate = "duplicate"

var gateBatchIDRe = regexp.MustCompile(`\bF\d+\b`)

// gateReason names the findings a grade refers to by location: the batch
// ids exist only inside one grading call.
func gateReason(reason string, items []grader.Item) string {
	locations := make(map[string]string, len(items))
	for _, it := range items {
		locations[it.ID] = it.File
		if it.Line > 0 {
			locations[it.ID] = it.File + ":" + strconv.Itoa(it.Line)
		}
	}
	return gateBatchIDRe.ReplaceAllStringFunc(reason, func(id string) string {
		if loc, ok := locations[id]; ok {
			return loc
		}
		return id
	})
}

// runGate runs the grader and records each grade on its finding; apply
// changes what posts. Shadow runs pass a copy of the report and never apply,
// so they only log.
func (p *Poller) runGate(ctx context.Context, exec *reviewExecution, run func(context.Context, service.AgentConfig, service.Spawner, service.GradeAgentInput) (*service.GradeAgentResult, error), cfg service.AgentConfig, in service.GradeAgentInput, comments []types.LineComment, index []int, rep *GateReport, day string, apply bool) {
	started := time.Now()
	attemptStart := started.UTC()
	res, err := run(ctx, cfg, p.agentSpawner, in)
	attemptEnd := time.Now().UTC()
	if res != nil {
		rep.CostUSD = res.CostUSD
		gateSpent(day, res.CostUSD)
	}
	p.recordAuxStageAttempt(exec, apply, qualityGateAttemptEvent(cfg, 1, res, attemptStart, attemptEnd, err, isWallClockTimeout(ctx, err)))
	// A failed grader run posts every finding ungated, so one more try is
	// worth it while the review's deadline still allows.
	if err != nil && ctx.Err() == nil {
		rep.Retried = true
		retryCfg := cfg
		if p.transcriptSinkEnabled() {
			runID, execAttempt := "", 0
			if exec != nil {
				runID, execAttempt = exec.Job.RunID, exec.ExecutionAttempt
			}
			retryCfg.LogSink = p.agentLogSink(runID, execAttempt, 2)
		}
		retryStart := time.Now().UTC()
		res, err = run(ctx, retryCfg, p.agentSpawner, in)
		retryEnd := time.Now().UTC()
		if res != nil {
			rep.CostUSD += res.CostUSD
			gateSpent(day, res.CostUSD)
		}
		p.recordAuxStageAttempt(exec, apply, qualityGateAttemptEvent(cfg, 2, res, retryStart, retryEnd, err, isWallClockTimeout(ctx, err)))
	}
	rep.DurationMS = time.Since(started).Milliseconds()
	if err != nil {
		rep.Status, rep.Error = "error", err.Error()
		logGate(in, *rep, nil)
		return
	}
	byID := make(map[string]grader.Grade, len(res.Grades))
	for _, g := range grader.ResolveDuplicates(in.Items, res.Grades) {
		byID[g.ID] = g
	}
	var logged []gateItem
	var folds []int
	recordLineage := p.spansEnabled()
	for k, it := range in.Items {
		g, ok := byID[it.ID]
		c := comments[index[k]]
		if !ok {
			if apply && recordLineage && c.LineageID != "" {
				c.AppendLineageEvent("quality_gate", types.LineageActionKept, "ungraded")
				comments[index[k]] = c
			}
			continue
		}
		rep.Graded++
		rep.Grades[g.Grade]++
		item := gateItem{File: c.FilePath, Line: c.LineNumber, Severity: c.Importance, Grade: g.Grade, Category: g.Category, Reason: g.Reason, Headline: gateHeadline(c.CommentBody)}
		if recordLineage {
			item.LineageID = c.LineageID
		}
		logged = append(logged, item)
		if !apply {
			continue
		}
		v := c.Verification
		if v == nil {
			v = &types.Verification{Status: types.VerifySkipped}
		}
		prevImp := c.Importance
		v.Gate, v.GateCategory, v.GateReason, v.GateApplied = g.Grade, g.Category, gateReason(g.Reason, in.Items), true
		var action, reason string
		if g.Grade == grader.GradeBad {
			if strings.EqualFold(strings.TrimSpace(c.Importance), "CRITICAL") {
				v.GateDemoted = true
				c.Importance = "LOW"
				rep.Demoted++
				action = types.LineageActionDemoted
			} else {
				rep.Dropped++
				action = types.LineageActionDropped
				if c.Provenance == payload.ProvenanceCheckedFirstPass && g.Category == gateCategoryDuplicate {
					folds = append(folds, k)
				}
			}
			if recordLineage && c.LineageID != "" {
				reason = gateBadReason(g)
			}
		} else if lower := gateLoweredSeverity(g, c.Importance); lower != "" {
			v.GateLoweredFrom = strings.ToUpper(strings.TrimSpace(c.Importance))
			c.Importance = lower
			rep.Lowered++
			action, reason = types.LineageActionDemoted, g.Category
		} else if recordLineage && c.LineageID != "" {
			if strings.EqualFold(strings.TrimSpace(prevImp), "LOW") && publisher.GateEndorsesInline(v) {
				action, reason = types.LineageActionPromoted, "grade_good"
			} else {
				action, reason = types.LineageActionKept, gateKeepReason(g)
			}
		}
		c.Verification = v
		if recordLineage && c.LineageID != "" {
			c.AppendLineageEvent("quality_gate", action, reason)
			if rep.FindingDecisions == nil {
				rep.FindingDecisions = map[string]string{}
			}
			rep.FindingDecisions[c.LineageID] = action
		}
		comments[index[k]] = c
	}
	rep.Folded = foldGateDuplicates(in.Items, byID, comments, index, folds)
	rep.Status = "applied"
	if !apply {
		rep.Status = "recorded"
	}
	logGate(in, *rep, logged)
}

// foldGateDuplicates folds each first-pass duplicate into the finding it
// repeats once every severity is final, and returns how many it folded. One
// that outranks its survivor stays listed, so a MEDIUM never hides in a LOW.
func foldGateDuplicates(items []grader.Item, grades map[string]grader.Grade, comments []types.LineComment, index, folds []int) int {
	position := make(map[string]int, len(items))
	for k, it := range items {
		position[it.ID] = index[k]
	}
	folded := 0
	boosted := map[int]bool{}
	for _, k := range folds {
		c := &comments[index[k]]
		target := strings.TrimSpace(grades[items[k].ID].DuplicateOf)
		if at, ok := position[target]; ok && !strings.EqualFold(target, grader.DuplicateOfPrior) {
			survivor := &comments[at]
			if ensemble.ImportanceRank(c.Importance) > ensemble.ImportanceRank(survivor.Importance) {
				continue
			}
			c.MergedInto = gateMergeTarget(*survivor)
			if survivor.Provenance != payload.ProvenanceCheckedFirstPass && !boosted[at] {
				boosted[at] = true
				survivor.Support++
			}
		}
		c.State, c.Inactive, c.MergeBasis = service.StateMerged, true, "quality_gate"
		folded++
	}
	return folded
}

// gateMergeTarget names a finding the way MergedInto does: its id, else its
// file:line.
func gateMergeTarget(c types.LineComment) string {
	if c.ID != "" {
		return c.ID
	}
	if c.LineNumber > 0 {
		return c.FilePath + ":" + strconv.Itoa(c.LineNumber)
	}
	return c.FilePath
}

// gatePriors turns the "already raised" block into the grader's earlier
// points, and returns the fingerprints already on the ledger so an item that
// is one of them is not graded a duplicate of itself.
func gatePriors(priors []service.PriorFinding) ([]grader.Prior, map[string]bool) {
	out := make([]grader.Prior, 0, len(priors))
	posted := make(map[string]bool, len(priors))
	for _, pf := range priors {
		if pf.SettledOnPR == 0 {
			posted[pf.ID] = true
		}
		g := grader.Prior{State: pf.State, File: pf.File, Headline: pf.Headline, Verdicts: pf.Verdicts}
		if pf.LineFrom > 0 {
			g.Lines = fmt.Sprintf("%d-%d", pf.LineFrom, pf.LineTo)
		}
		if pf.SettledOnPR != 0 {
			g.State = fmt.Sprintf("settled on #%d", pf.SettledOnPR)
			if pf.Reason != "" {
				g.Verdicts = append(g.Verdicts, "author: "+pf.Reason)
			}
		}
		out = append(out, g)
	}
	return out, posted
}

func gateHeadline(body string) string {
	line := strings.TrimSpace(strings.SplitN(strings.TrimSpace(body), "\n", 2)[0])
	if r := []rune(line); len(r) > 140 {
		return string(r[:140])
	}
	return line
}

func gateBadReason(g grader.Grade) string {
	if g.Category != "" && g.Category != "-" {
		return g.Category
	}
	return "grade_bad"
}

func gateKeepReason(g grader.Grade) string {
	if g.Category != "" && g.Category != "-" {
		return g.Category
	}
	return strings.ToLower(g.Grade)
}

func logGate(in service.GradeAgentInput, rep GateReport, items []gateItem) {
	body, _ := json.Marshal(struct {
		GateReport
		Items []gateItem `json:"items,omitempty"`
	}{rep, items})
	log.Printf("[GATE %s/%s#%d] %s", in.Owner, in.Repo, in.PRNumber, body)
}

// GateSeverityAdjustEnv lets the gate lower a finding it grades OK as
// overstated-severity ("true", "1", "on", "yes"); off by default.
const GateSeverityAdjustEnv = "QUALITY_GATE_SEVERITY_ADJUST"

// gateLoweredSeverity is the severity one step below a finding the gate kept
// but called overstated, so the pill matches the gate's own note; empty
// when nothing changes.
func gateLoweredSeverity(g grader.Grade, importance string) string {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(GateSeverityAdjustEnv))) {
	case "true", "1", "on", "yes":
	default:
		return ""
	}
	if g.Grade != grader.GradeOK || g.Category != "overstated-severity" {
		return ""
	}
	switch strings.ToUpper(strings.TrimSpace(importance)) {
	case "CRITICAL":
		return "MEDIUM"
	case "MEDIUM":
		return "LOW"
	}
	return ""
}

func qualityGateAttemptEvent(cfg service.AgentConfig, attemptNumber int, res *service.GradeAgentResult, started, completed time.Time, err error, timedOut bool) service.ProviderAttemptEvent {
	event := service.ProviderAttemptEvent{
		Stage: "quality_gate", InvocationNumber: 1, AttemptNumber: attemptNumber,
		Provider: providerForBackend(cfg.Backend), Backend: cfg.Backend,
		RequestedModel: cfg.Model, ResolvedModel: cfg.Model, Effort: cfg.Effort,
		StartedAt: &started, CompletedAt: &completed, DurationMS: completed.Sub(started).Milliseconds(),
		Status: "completed", StopReason: "completed", MatcherVersion: "v1",
	}
	if res != nil {
		event.PrimaryServedModel = res.Model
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
		event.ErrorCode = "quality_gate_failed"
		event.ErrorSummary = err.Error()
		if timedOut {
			event.StopReason = "wall_clock_timeout"
			event.ErrorCode = "deadline_exceeded"
		}
	}
	return event
}
