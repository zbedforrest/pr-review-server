package poller

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"log"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"pr-review-server/gcs"
	"pr-review-server/pkg/reviewer/payload"
	"pr-review-server/pkg/reviewer/service"
)

func (p *Poller) spansEnabled() bool {
	return p != nil && p.cfg != nil && p.cfg.ReviewSpans
}

func (p *Poller) reviewSpansURL(exec *reviewExecution) string {
	if !p.spansEnabled() || exec == nil || exec.Job.RunID == "" {
		return ""
	}
	pr := exec.Job.PR
	return "/reviews/spans/" + gcs.ReviewRunFileName(pr.Owner, pr.Repo, pr.Number, pr.CommitSHA, exec.Job.RunID)
}

func (p *Poller) transcriptPolicy() string {
	if p == nil || p.cfg == nil || p.cfg.ReviewTranscripts == "" {
		return "failed"
	}
	return p.cfg.ReviewTranscripts
}

func (p *Poller) transcriptSinkEnabled() bool {
	return p.spansEnabled() || p.transcriptPolicy() != "failed"
}

func sanitizeCost(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
		return 0
	}
	return v
}

type finderSpanOverride struct {
	status     string
	stopReason string
	start      time.Time
	end        time.Time
}

func spanStatusFromAttemptEvent(ev service.ProviderAttemptEvent) string {
	if ev.Stage == "first_pass" && ev.Status == "failed" && ev.StopReason == "cancelled" {
		return "cancelled"
	}
	if ev.Stage != "agent" || ev.Status != "failed" {
		return ev.Status
	}
	switch ev.StopReason {
	case "cancelled":
		return "cancelled"
	case "wall_clock_timeout":
		return "timeout"
	}
	switch ev.ErrorCode {
	case "context_canceled":
		return "cancelled"
	case "deadline_exceeded":
		return "timeout"
	}
	return ev.Status
}

func stageSpanStatus(ctx context.Context, err error) string {
	if err == nil {
		return "completed"
	}
	if errors.Is(err, service.ErrAgentWallClockTimeout) || errors.Is(err, service.ErrCloneTimeout) ||
		errors.Is(err, context.DeadlineExceeded) ||
		(ctx != nil && (errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(context.Cause(ctx), errReviewRunBudgetExceeded))) {
		return "timeout"
	}
	if errors.Is(err, context.Canceled) || (ctx != nil && errors.Is(ctx.Err(), context.Canceled)) {
		return "cancelled"
	}
	return "failed"
}

func (e *reviewExecution) recordStageSpan(sp payload.Span) {
	if e == nil {
		return
	}
	e.attemptsMu.Lock()
	defer e.attemptsMu.Unlock()
	e.stageSpans = append(e.stageSpans, sp)
}

func (p *Poller) recordStageSpan(e *reviewExecution, sp payload.Span) {
	if !p.spansEnabled() || e == nil {
		return
	}
	e.recordStageSpan(sp)
}

func (p *Poller) recordAgentPrepSpans(e *reviewExecution, review *service.AgentReview, invocation int) {
	if !p.spansEnabled() || e == nil || review == nil {
		return
	}
	record := func(stage string, start time.Time, durationMS int64) {
		if start.IsZero() {
			return
		}
		if durationMS < 0 {
			durationMS = 0
		}
		s := start.UTC()
		e.recordStageSpan(payload.Span{
			Stage:      stage,
			Invocation: invocation,
			Start:      s,
			End:        s.Add(time.Duration(durationMS) * time.Millisecond),
			Status:     "completed",
		})
	}
	record("agent_clone", review.CloneStartedAt, review.CloneDurationMS)
	record("agent_diff", review.DiffStartedAt, review.DiffDurationMS)
	record("gates", review.GatesStartedAt, review.GatesDurationMS)
	record("agent_prompt", review.PromptStartedAt, review.PromptDurationMS)
}

func (e *reviewExecution) reconcileEnsembleFinderSpans(all []ensembleOutcome, launchStarted map[int]time.Time, cancelled map[int]bool, parentDeadline bool, finishedAt time.Time) {
	if e == nil {
		return
	}
	e.attemptsMu.Lock()
	defer e.attemptsMu.Unlock()
	if e.finderSpanOverrides == nil {
		e.finderSpanOverrides = make(map[int]finderSpanOverride)
	}
	seen := make(map[int]bool, len(all))
	for _, o := range all {
		seen[o.invocation] = true
		if o.err == nil && o.review != nil {
			continue
		}
		var status, stopReason string
		switch {
		case parentDeadline && !cancelled[o.invocation] && (!o.invoked || errors.Is(o.err, context.Canceled)):
			status, stopReason = "timeout", "wall_clock_timeout"
		case !o.invoked || cancelled[o.invocation] || errors.Is(o.err, context.Canceled):
			status, stopReason = "cancelled", "cancelled"
		case errors.Is(o.err, service.ErrAgentWallClockTimeout) || errors.Is(o.err, service.ErrCloneTimeout) ||
			errors.Is(o.err, context.DeadlineExceeded):
			status, stopReason = "timeout", "wall_clock_timeout"
		default:
			status, stopReason = "failed", "error"
		}
		e.finderSpanOverrides[o.invocation] = finderSpanOverride{
			status:     status,
			stopReason: stopReason,
			start:      o.started.UTC(),
			end:        o.finished.UTC(),
		}
	}
	for inv, started := range launchStarted {
		if seen[inv] {
			continue
		}
		status, stopReason := "cancelled", "cancelled"
		if parentDeadline {
			status, stopReason = "timeout", "wall_clock_timeout"
		}
		e.finderSpanOverrides[inv] = finderSpanOverride{
			status:     status,
			stopReason: stopReason,
			start:      started.UTC(),
			end:        finishedAt.UTC(),
		}
	}
}

func spansFromAttemptEvent(parentID string, ev service.ProviderAttemptEvent) []payload.Span {
	inv := ev.InvocationNumber
	if inv <= 0 {
		inv = 1
	}
	att := ev.AttemptNumber
	if att <= 0 {
		att = 1
	}
	stageID := fmt.Sprintf("%s:i%d:a%d", ev.Stage, inv, att)

	var childIn, childCached, childOut, childReasoning int64
	var childCost float64
	var childTools int
	for _, sub := range ev.SubSpans {
		childIn += sub.InputTokens
		childCached += sub.CacheReadInputTokens
		childOut += sub.OutputTokens
		childReasoning += sub.ReasoningOutputTokens
		childCost += sanitizeCost(sub.CostUSD)
		childTools += sub.ToolCalls
	}

	requested := ev.RequestedModel
	if requested == "" {
		requested = ev.ResolvedModel
	}
	var start, end time.Time
	if ev.StartedAt != nil {
		start = ev.StartedAt.UTC()
	}
	if ev.CompletedAt != nil {
		end = ev.CompletedAt.UTC()
	}

	status := spanStatusFromAttemptEvent(ev)
	stopReason := ev.StopReason
	if ev.Stage == "agent" && ev.Status == "failed" {
		switch status {
		case "cancelled":
			stopReason = "cancelled"
		case "timeout":
			stopReason = "wall_clock_timeout"
		}
	}

	stageSpan := payload.Span{
		ID:                    stageID,
		ParentID:              parentID,
		Stage:                 ev.Stage,
		Invocation:            inv,
		Attempt:               att,
		Start:                 start,
		End:                   end,
		Status:                status,
		StopReason:            stopReason,
		RequestModel:          requested,
		ResponseModel:         ev.PrimaryServedModel,
		InputTokens:           max(int64(0), ev.InputTokens-childIn),
		CacheReadInputTokens:  max(int64(0), ev.CachedInputTokens-childCached),
		OutputTokens:          max(int64(0), ev.OutputTokens-childOut),
		ReasoningOutputTokens: max(int64(0), ev.ReasoningOutputTokens-childReasoning),
		CostUSD:               max(0.0, sanitizeCost(ev.CostUSD)-childCost),
		AssistantTurns:        ev.AssistantTurns,
		ToolCalls:             max(0, ev.ToolCalls-childTools),
		GenerationIDs:         append([]string(nil), ev.GenerationIDs...),
	}

	out := make([]payload.Span, 0, 1+len(ev.SubSpans))
	out = append(out, stageSpan)
	for _, sub := range ev.SubSpans {
		sub.ID = stageID + "/" + sub.ID
		if sub.ParentID == "" {
			sub.ParentID = stageID
		} else {
			sub.ParentID = stageID + "/" + sub.ParentID
		}
		sub.Stage = ev.Stage
		sub.Invocation = inv
		sub.Attempt = att
		sub.CostUSD = sanitizeCost(sub.CostUSD)
		out = append(out, sub)
	}
	return out
}

func (e *reviewExecution) buildSpans(completedAt time.Time) (spans []payload.Span) {
	if e == nil {
		return nil
	}
	defer func() {
		if r := recover(); r != nil {
			log.Printf("[SPANS] WARN: build spans panicked for run %s: %v", e.Job.RunID, r)
			spans = nil
		}
	}()

	e.attemptsMu.Lock()
	events := make([]service.ProviderAttemptEvent, 0, len(e.providerAttempts))
	for _, ev := range e.providerAttempts {
		events = append(events, ev)
	}
	stageSpans := append([]payload.Span(nil), e.stageSpans...)
	overrides := make(map[int]finderSpanOverride, len(e.finderSpanOverrides))
	for inv, ov := range e.finderSpanOverrides {
		overrides[inv] = ov
	}
	e.attemptsMu.Unlock()

	sort.SliceStable(events, func(i, j int) bool {
		var si, sj time.Time
		if events[i].StartedAt != nil {
			si = *events[i].StartedAt
		}
		if events[j].StartedAt != nil {
			sj = *events[j].StartedAt
		}
		if !si.Equal(sj) {
			if si.IsZero() {
				return false
			}
			if sj.IsZero() {
				return true
			}
			return si.Before(sj)
		}
		li, lj := providerStageOrder(events[i].Stage), providerStageOrder(events[j].Stage)
		if li != lj {
			return li < lj
		}
		if events[i].InvocationNumber != events[j].InvocationNumber {
			return events[i].InvocationNumber < events[j].InvocationNumber
		}
		return events[i].AttemptNumber < events[j].AttemptNumber
	})

	const rootID = "run"
	spans = make([]payload.Span, 0, 1+len(events)+len(stageSpans)+len(overrides))
	spans = append(spans, payload.Span{
		ID:     rootID,
		Stage:  "review_run",
		Start:  e.RunStartedAt.UTC(),
		End:    completedAt.UTC(),
		Status: "completed",
	})
	seenFinderInv := make(map[int]bool, len(overrides))
	usedIDs := map[string]int{rootID: 1}
	uniqueID := func(base string) string {
		if base == "" {
			base = "stage"
		}
		usedIDs[base]++
		if usedIDs[base] == 1 {
			return base
		}
		return fmt.Sprintf("%s#%d", base, usedIDs[base])
	}
	for _, ev := range events {
		var override *finderSpanOverride
		if ev.Stage == "agent" {
			inv := ev.InvocationNumber
			if inv <= 0 {
				inv = 1
			}
			if ov, ok := overrides[inv]; ok {
				seenFinderInv[inv] = true
				override = &ov
				if ev.StartedAt == nil && !ov.start.IsZero() {
					s := ov.start.UTC()
					ev.StartedAt = &s
				}
				if ev.CompletedAt == nil && !ov.end.IsZero() {
					end := ov.end.UTC()
					if ev.StartedAt != nil && end.Before(*ev.StartedAt) {
						end = ev.StartedAt.UTC()
					}
					ev.CompletedAt = &end
				}
			}
		}
		built := spansFromAttemptEvent(rootID, ev)
		if override != nil && override.status != "" {
			if built[0].Status != override.status {
				built[0].Status = override.status
				built[0].StopReason = override.stopReason
			} else if built[0].StopReason == "" && override.stopReason != "" {
				built[0].StopReason = override.stopReason
			}
		}
		for _, sp := range built {
			usedIDs[sp.ID]++
		}
		spans = append(spans, built...)
	}
	if len(overrides) > len(seenFinderInv) {
		missingInvs := make([]int, 0, len(overrides)-len(seenFinderInv))
		for inv := range overrides {
			if !seenFinderInv[inv] {
				missingInvs = append(missingInvs, inv)
			}
		}
		sort.Ints(missingInvs)
		for _, inv := range missingInvs {
			ov := overrides[inv]
			start := ov.start.UTC()
			end := ov.end.UTC()
			if !start.IsZero() && (end.IsZero() || end.Before(start)) {
				end = start
			}
			spans = append(spans, payload.Span{
				ID:         uniqueID(fmt.Sprintf("agent:i%d:a1", inv)),
				ParentID:   rootID,
				Stage:      "agent",
				Invocation: inv,
				Attempt:    1,
				Start:      start,
				End:        end,
				Status:     ov.status,
				StopReason: ov.stopReason,
			})
		}
	}
	for _, sp := range stageSpans {
		if !sp.Start.IsZero() {
			sp.Start = sp.Start.UTC()
		}
		if !sp.End.IsZero() {
			sp.End = sp.End.UTC()
		}
		if !sp.Start.IsZero() && !sp.End.IsZero() && sp.End.Before(sp.Start) {
			sp.End = sp.Start
		}
		if sp.ParentID == "" {
			sp.ParentID = rootID
		}
		if sp.Status == "" {
			sp.Status = "completed"
		}
		baseID := sp.ID
		if baseID == "" {
			if sp.Invocation > 0 {
				baseID = fmt.Sprintf("%s:i%d", sp.Stage, sp.Invocation)
			} else {
				baseID = sp.Stage
			}
		}
		sp.ID = uniqueID(baseID)
		spans = append(spans, sp)
	}
	for _, sp := range spans[1:] {
		if !sp.Start.IsZero() && (spans[0].Start.IsZero() || sp.Start.Before(spans[0].Start)) {
			spans[0].Start = sp.Start
		}
		if !sp.End.IsZero() && (spans[0].End.IsZero() || sp.End.After(spans[0].End)) {
			spans[0].End = sp.End
		}
	}
	return spans
}

func attemptDetailJSON(ev service.ProviderAttemptEvent) string {
	if ev.Status == "started" {
		return ""
	}
	spans := spansFromAttemptEvent("run", ev)
	body, err := json.Marshal(spans)
	if err != nil {
		log.Printf("[SPANS] WARN: encode attempt detail for %s/%d/%d: %v", ev.Stage, ev.InvocationNumber, ev.AttemptNumber, err)
		return ""
	}
	return string(body)
}

func shouldPersistTranscript(policy, runID, logPath, outcome string) bool {
	if outcome != "completed" {
		return true
	}
	switch policy {
	case "all":
		return true
	case "", "failed":
		return false
	}
	if strings.HasPrefix(policy, "sample:") {
		n, err := strconv.Atoi(strings.TrimPrefix(policy, "sample:"))
		if err != nil || n <= 0 {
			return false
		}
		key := runID
		if key == "" {
			key = logPath
		}
		h := fnv.New64a()
		_, _ = h.Write([]byte(key))
		return h.Sum64()%uint64(n) == 0
	}
	return false
}

func transcriptObjectName(runID string, execAttempt int, stage string, invocation, attempt int, logPath string) string {
	if stage == "" {
		stage = "agent"
	}
	if invocation <= 0 {
		invocation = 1
	}
	if runID == "" {
		base := strings.TrimSuffix(filepath.Base(logPath), filepath.Ext(logPath))
		if base == "" {
			base = fmt.Sprintf("%s-i%d", stage, invocation)
		}
		return fmt.Sprintf("agent-logs/no-run/%s.jsonl.gz", base)
	}
	if execAttempt <= 0 {
		execAttempt = 1
	}
	if attempt > 1 {
		return fmt.Sprintf("agent-logs/%s/e%d/%s-i%d-a%d.jsonl.gz", runID, execAttempt, stage, invocation, attempt)
	}
	return fmt.Sprintf("agent-logs/%s/e%d/%s-i%d.jsonl.gz", runID, execAttempt, stage, invocation)
}

func (p *Poller) agentLogSink(runID string, execAttempt, attempt int) func(logPath, stage string, invocation int, outcome string) {
	return func(logPath, stage string, invocation int, outcome string) {
		if !shouldPersistTranscript(p.transcriptPolicy(), runID, logPath, outcome) {
			return
		}
		p.persistAgentTranscript(runID, execAttempt, logPath, stage, invocation, attempt, outcome)
	}
}

func (p *Poller) persistAgentTranscript(runID string, execAttempt int, logPath, stage string, invocation, attempt int, outcome string) {
	objectName := transcriptObjectName(runID, execAttempt, stage, invocation, attempt, logPath)
	defer func() {
		if r := recover(); r != nil {
			log.Printf("[AGENT] WARN: persist transcript %s panicked: %v", objectName, r)
		}
	}()

	src, err := os.Open(logPath)
	if err != nil {
		log.Printf("[AGENT] WARN: persist transcript %s: %v", objectName, err)
		return
	}
	defer src.Close()

	meta, err := json.Marshal(struct {
		Type             string    `json:"type"`
		RunID            string    `json:"run_id,omitempty"`
		ExecutionAttempt int       `json:"execution_attempt,omitempty"`
		Stage            string    `json:"stage"`
		Invocation       int       `json:"invocation"`
		Attempt          int       `json:"attempt,omitempty"`
		Outcome          string    `json:"outcome"`
		RecordedAt       time.Time `json:"recorded_at"`
	}{
		Type:             "prism.transcript.meta",
		RunID:            runID,
		ExecutionAttempt: execAttempt,
		Stage:            stage,
		Invocation:       invocation,
		Attempt:          attempt,
		Outcome:          outcome,
		RecordedAt:       time.Now().UTC(),
	})
	if err != nil {
		log.Printf("[AGENT] WARN: persist transcript %s: %v", objectName, err)
		return
	}

	writeGzip := func(dst io.Writer) error {
		gz := gzip.NewWriter(dst)
		if _, err := gz.Write(meta); err != nil {
			_ = gz.Close()
			return err
		}
		if _, err := gz.Write([]byte{'\n'}); err != nil {
			_ = gz.Close()
			return err
		}
		if _, err := io.Copy(gz, src); err != nil {
			_ = gz.Close()
			return err
		}
		return gz.Close()
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	switch {
	case p.storage != nil:
		var buf bytes.Buffer
		if err := writeGzip(&buf); err != nil {
			log.Printf("[AGENT] WARN: persist transcript %s: %v", objectName, err)
			return
		}
		if err := p.storage.SaveReviewSidecar(ctx, objectName, "application/gzip", buf.Bytes()); err != nil {
			log.Printf("[AGENT] WARN: persist transcript %s: %v", objectName, err)
			return
		}
	case p.gcsClient != nil && p.gcsClient.BucketName() != "":
		if err := p.gcsClient.UploadImmutableStream(ctx, objectName, "application/gzip", writeGzip); err != nil {
			log.Printf("[AGENT] WARN: persist transcript gs://%s/%s: %v", p.gcsClient.BucketName(), objectName, err)
			return
		}
	default:
		root := p.reviewDir
		if root == "" && p.cfg != nil {
			root = p.cfg.AgentLogsDir
		}
		if root == "" {
			log.Printf("[AGENT] WARN: persist transcript %s: no storage or local directory configured", objectName)
			return
		}
		localPath := filepath.Join(root, filepath.FromSlash(objectName))
		if err := os.MkdirAll(filepath.Dir(localPath), 0o755); err != nil {
			log.Printf("[AGENT] WARN: persist transcript %s: %v", localPath, err)
			return
		}
		dst, err := os.Create(localPath)
		if err != nil {
			log.Printf("[AGENT] WARN: persist transcript %s: %v", localPath, err)
			return
		}
		if err := writeGzip(dst); err != nil {
			_ = dst.Close()
			_ = os.Remove(localPath)
			log.Printf("[AGENT] WARN: persist transcript %s: %v", localPath, err)
			return
		}
		if err := dst.Close(); err != nil {
			_ = os.Remove(localPath)
			log.Printf("[AGENT] WARN: persist transcript %s: %v", localPath, err)
			return
		}
	}
}

func (e *reviewExecution) stageObserver(ctx context.Context) func(payload.Span) {
	return func(sp payload.Span) {
		if sp.Status == "cancelled" && errors.Is(context.Cause(ctx), errReviewRunBudgetExceeded) {
			sp.Status = "timeout"
		}
		e.recordStageSpan(sp)
	}
}
