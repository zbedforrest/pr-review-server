package poller

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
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

	stageSpan := payload.Span{
		ID:                    stageID,
		ParentID:              parentID,
		Stage:                 ev.Stage,
		Invocation:            inv,
		Attempt:               att,
		Start:                 start,
		End:                   end,
		Status:                ev.Status,
		StopReason:            ev.StopReason,
		RequestModel:          requested,
		ResponseModel:         ev.PrimaryServedModel,
		InputTokens:           max(int64(0), ev.InputTokens-childIn),
		CacheReadInputTokens:  max(int64(0), ev.CachedInputTokens-childCached),
		OutputTokens:          max(int64(0), ev.OutputTokens-childOut),
		ReasoningOutputTokens: max(int64(0), ev.ReasoningOutputTokens-childReasoning),
		CostUSD:               max(0.0, sanitizeCost(ev.CostUSD)-childCost),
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
	spans = make([]payload.Span, 0, 1+len(events))
	spans = append(spans, payload.Span{
		ID:     rootID,
		Stage:  "review_run",
		Start:  e.RunStartedAt.UTC(),
		End:    completedAt.UTC(),
		Status: "completed",
	})
	for _, ev := range events {
		spans = append(spans, spansFromAttemptEvent(rootID, ev)...)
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
