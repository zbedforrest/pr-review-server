package poller

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"pr-review-server/config"
	"pr-review-server/db"
	"pr-review-server/github"
	"pr-review-server/pkg/reviewer/html"
	"pr-review-server/pkg/reviewer/payload"
	"pr-review-server/pkg/reviewer/service"
	"pr-review-server/pkg/reviewer/types"
	"pr-review-server/pkg/reviewer/verify"
)

func TestReviewSpansOffSwitchLeavesSidecarAndDBUnchanged(t *testing.T) {
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	end := now.Add(5 * time.Second)

	baseResult := func() *ReviewResult {
		return &ReviewResult{
			Comments: []types.LineComment{{
				FilePath:    "main.go",
				LineNumber:  12,
				Importance:  "CRITICAL",
				CommentBody: "nil dereference in handler",
			}},
			Diff: "diff --git a/main.go b/main.go\n",
			ReviewRun: &payload.ReviewRunInfo{
				RunID:       "run-off-check",
				HTMLPath:    "runs/acme/example/7/abc1234/run-off-check.html",
				JSONPath:    "runs/acme/example/7/abc1234/run-off-check.json",
				StartedAt:   now,
				CompletedAt: end,
				DurationMS:  5000,
				Models: []payload.ModelUse{{
					Stage:          "agent",
					Provider:       "anthropic",
					RequestedModel: "claude-fable-5-1",
					ServedModel:    "claude-fable-5-1",
				}},
			},
		}
	}

	baseline, err := buildReviewSidecar("acme", "example", 7, "abc1234567890", baseResult())
	require.NoError(t, err)

	for _, envVal := range []string{"", "off"} {
		t.Run("REVIEW_SPANS="+envVal, func(t *testing.T) {
			t.Setenv("REVIEW_SPANS", envVal)
			cfg := config.Load()
			require.False(t, cfg.ReviewSpans)

			database, err := db.NewGormSQLite(":memory:")
			require.NoError(t, err)
			defer database.Close()

			p := &Poller{cfg: cfg, db: database}
			job := customReviewJob(t, "run-off-"+envVal+"-1")
			job.PR.Owner = "acme"
			job.PR.Repo = "example"
			exec, err := p.beginReviewExecution(job)
			require.NoError(t, err)

			agentCfg := p.agentConfigForExecution(exec, "")
			assert.False(t, agentCfg.RecordSpans)
			assert.Nil(t, agentCfg.LogSink)
			assert.NotNil(t, agentCfg.FailureLogSink)

			err = p.providerAttemptObserver(exec)(service.ProviderAttemptEvent{
				Stage:                 "agent",
				InvocationNumber:      1,
				AttemptNumber:         1,
				Provider:              "anthropic",
				Backend:               service.AgentBackendClaude,
				RequestedModel:        "claude-fable-5-1",
				PrimaryServedModel:    "claude-fable-5-1",
				Status:                "completed",
				InputTokens:           500,
				CachedInputTokens:     200,
				OutputTokens:          80,
				ReasoningOutputTokens: 30,
				CostUSD:               0.02,
				ToolCalls:             2,
				StartedAt:             &now,
				CompletedAt:           &end,
				DurationMS:            5000,
			})
			require.NoError(t, err)

			rr := baseResult()
			if p.spansEnabled() {
				rr.Spans = exec.buildSpans(end)
			}
			got, err := buildReviewSidecar("acme", "example", 7, "abc1234567890", rr)
			require.NoError(t, err)
			assert.True(t, bytes.Equal(baseline, got), "sidecar JSON must be byte-identical when REVIEW_SPANS is off")
			assert.NotContains(t, string(got), `"spans"`)

			attempts, err := database.ListReviewStageAttempts(job.RunID)
			require.NoError(t, err)
			require.Len(t, attempts, 1)
			assert.Empty(t, attempts[0].DetailJSON)
		})
	}
}

func TestReviewSpansOnWritesOTelSidecarAndPersistsDetailJSON(t *testing.T) {
	t.Setenv("REVIEW_SPANS", "on")
	cfg := config.Load()
	require.True(t, cfg.ReviewSpans)

	database, err := db.NewGormSQLite(":memory:")
	require.NoError(t, err)
	defer database.Close()

	p := &Poller{cfg: cfg, db: database}
	job := customReviewJob(t, "run-on-check-1")
	job.PR.Owner = "acme"
	job.PR.Repo = "example"
	exec, err := p.beginReviewExecution(job)
	require.NoError(t, err)

	agentCfg := p.agentConfigForExecution(exec, "")
	assert.True(t, agentCfg.RecordSpans)
	assert.NotNil(t, agentCfg.LogSink)
	assert.Nil(t, agentCfg.FailureLogSink)

	t0 := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	t1 := t0.Add(2 * time.Second)
	t2 := t0.Add(5 * time.Second)
	exec.RunStartedAt = t0

	obs := p.providerAttemptObserver(exec)
	require.NoError(t, obs(service.ProviderAttemptEvent{
		Stage:                 "agent",
		InvocationNumber:      1,
		AttemptNumber:         1,
		Provider:              "anthropic",
		Backend:               service.AgentBackendClaude,
		RequestedModel:        "claude-fable-5-1",
		PrimaryServedModel:    "claude-fable-5-1-20260101",
		Status:                "completed",
		StopReason:            "completed",
		InputTokens:           1000,
		CachedInputTokens:     600,
		OutputTokens:          200,
		ReasoningOutputTokens: 70,
		CostUSD:               0.05,
		ToolCalls:             1,
		StartedAt:             &t0,
		CompletedAt:           &t1,
		DurationMS:            2000,
		SubSpans: []payload.Span{
			{
				ID:                    "turn-1",
				Kind:                  "turn",
				Start:                 t0,
				End:                   t0.Add(time.Second),
				Status:                "completed",
				ResponseModel:         "claude-fable-5-1-20260101",
				InputTokens:           1000,
				CacheReadInputTokens:  600,
				OutputTokens:          200,
				ReasoningOutputTokens: 40,
			},
			{
				ID:          "tool-1",
				ParentID:    "turn-1",
				Kind:        "tool",
				ToolName:    "Read",
				Command:     "acme/example/main.go",
				OutputBytes: 128,
				Start:       t0.Add(time.Second),
				End:         t1,
				Status:      "completed",
				ToolCalls:   1,
			},
		},
	}))
	require.NoError(t, obs(service.ProviderAttemptEvent{
		Stage:                 "ensemble_merge",
		InvocationNumber:      1,
		AttemptNumber:         1,
		Provider:              "openrouter",
		Backend:               "openrouter_api",
		RequestedModel:        "anthropic/claude-opus-5.5",
		PrimaryServedModel:    "anthropic/claude-opus-5.5",
		Status:                "completed",
		StopReason:            "completed",
		InputTokens:           400,
		CachedInputTokens:     100,
		OutputTokens:          90,
		ReasoningOutputTokens: 20,
		CostUSD:               0.01,
		GenerationIDs:         []string{"gen-acme-1"},
		StartedAt:             &t1,
		CompletedAt:           &t2,
		DurationMS:            3000,
	}))

	rr := &ReviewResult{
		Spans: exec.buildSpans(t2),
	}
	sidecarBytes, err := buildReviewSidecar("acme", "example", 7, "abc1234567890", rr)
	require.NoError(t, err)

	var raw map[string]any
	require.NoError(t, json.Unmarshal(sidecarBytes, &raw))
	rawSpans, ok := raw["spans"].([]any)
	require.True(t, ok, "top-level spans field must be present when REVIEW_SPANS=on")
	require.Len(t, rawSpans, 5)

	sidecarText := string(sidecarBytes)
	for _, attr := range []string{
		`"gen_ai.request.model"`,
		`"gen_ai.response.model"`,
		`"gen_ai.usage.input_tokens"`,
		`"gen_ai.usage.cache_read.input_tokens"`,
		`"gen_ai.usage.output_tokens"`,
		`"gen_ai.usage.reasoning.output_tokens"`,
		`"tool_name"`,
		`"kind"`,
	} {
		assert.Contains(t, sidecarText, attr)
	}

	attempts, err := database.ListReviewStageAttempts(job.RunID)
	require.NoError(t, err)
	require.Len(t, attempts, 2)
	for _, attempt := range attempts {
		assert.NotEmpty(t, attempt.DetailJSON)
		var persisted []payload.Span
		require.NoError(t, json.Unmarshal([]byte(attempt.DetailJSON), &persisted))
		assert.NotEmpty(t, persisted)
	}
}

func TestSpansNoDoubleCounting(t *testing.T) {
	t0 := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	t1 := t0.Add(time.Second)
	t2 := t0.Add(2 * time.Second)
	t3 := t0.Add(3 * time.Second)

	cases := []struct {
		name          string
		events        []service.ProviderAttemptEvent
		wantIn        int64
		wantCached    int64
		wantOut       int64
		wantReasoning int64
		wantCost      float64
		wantTools     int
	}{
		{
			name: "claude stage with turn tokens residual reasoning and tool sub-spans",
			events: []service.ProviderAttemptEvent{{
				Stage: "agent", InvocationNumber: 1, AttemptNumber: 1,
				Status: "completed", RequestedModel: "claude-fable-5-1", PrimaryServedModel: "claude-fable-5-1",
				InputTokens: 1000, CachedInputTokens: 600, OutputTokens: 200, ReasoningOutputTokens: 80,
				CostUSD: 0.05, ToolCalls: 2, StartedAt: &t0, CompletedAt: &t2,
				SubSpans: []payload.Span{
					{ID: "turn-1", Kind: "turn", InputTokens: 400, CacheReadInputTokens: 200, OutputTokens: 80, ReasoningOutputTokens: 20, Start: t0, End: t1, Status: "completed"},
					{ID: "tool-1", ParentID: "turn-1", Kind: "tool", ToolName: "Read", ToolCalls: 1, Start: t1, End: t1, Status: "completed"},
					{ID: "turn-2", Kind: "turn", InputTokens: 600, CacheReadInputTokens: 400, OutputTokens: 120, ReasoningOutputTokens: 30, Start: t1, End: t2, Status: "completed"},
					{ID: "tool-2", ParentID: "turn-2", Kind: "tool", ToolName: "Grep", ToolCalls: 1, Start: t2, End: t2, Status: "completed"},
				},
			}},
			wantIn: 1000, wantCached: 600, wantOut: 200, wantReasoning: 80, wantCost: 0.05, wantTools: 2,
		},
		{
			name: "codex stage with zero-token turns and run totals on stage span",
			events: []service.ProviderAttemptEvent{{
				Stage: "agent", InvocationNumber: 1, AttemptNumber: 1,
				Status: "completed", RequestedModel: "openai/gpt-5.6-sol", PrimaryServedModel: "openai/gpt-5.6-sol",
				InputTokens: 5000, CachedInputTokens: 3000, OutputTokens: 400, ReasoningOutputTokens: 150,
				CostUSD: 0.02, ToolCalls: 2, StartedAt: &t0, CompletedAt: &t2,
				SubSpans: []payload.Span{
					{ID: "turn-1", Kind: "turn", Start: t0, End: t1, Status: "completed"},
					{ID: "tool-1", ParentID: "turn-1", Kind: "tool", ToolName: "command_execution", ToolCalls: 1, Start: t1, End: t1, Status: "completed"},
					{ID: "turn-2", Kind: "turn", Start: t1, End: t2, Status: "completed"},
					{ID: "tool-2", ParentID: "turn-2", Kind: "tool", ToolName: "command_execution", ToolCalls: 1, Start: t2, End: t2, Status: "completed"},
				},
			}},
			wantIn: 5000, wantCached: 3000, wantOut: 400, wantReasoning: 150, wantCost: 0.02, wantTools: 2,
		},
		{
			name: "capped sub-spans preserve exact residual on stage span",
			events: []service.ProviderAttemptEvent{{
				Stage: "agent", InvocationNumber: 1, AttemptNumber: 1,
				Status: "completed", InputTokens: 900, CachedInputTokens: 500, OutputTokens: 300, ReasoningOutputTokens: 90,
				CostUSD: 0.10, ToolCalls: 5, StartedAt: &t0, CompletedAt: &t2,
				SubSpans: []payload.Span{
					{ID: "turn-1", Kind: "turn", InputTokens: 200, CacheReadInputTokens: 100, OutputTokens: 50, ReasoningOutputTokens: 10, Start: t0, End: t1, Status: "completed"},
					{ID: "tool-1", ParentID: "turn-1", Kind: "tool", ToolName: "Read", ToolCalls: 1, Start: t1, End: t2, Status: "completed"},
				},
			}},
			wantIn: 900, wantCached: 500, wantOut: 300, wantReasoning: 90, wantCost: 0.10, wantTools: 5,
		},
		{
			name: "multi-stage review sums exactly across all stages",
			events: []service.ProviderAttemptEvent{
				{
					Stage: "first_pass", InvocationNumber: 1, AttemptNumber: 1, Status: "completed",
					InputTokens: 100, OutputTokens: 20, CostUSD: 0.01, StartedAt: &t0, CompletedAt: &t1,
				},
				{
					Stage: "agent", InvocationNumber: 1, AttemptNumber: 1, Status: "completed",
					InputTokens: 300, CachedInputTokens: 150, OutputTokens: 60, ReasoningOutputTokens: 25,
					CostUSD: 0.04, ToolCalls: 1, StartedAt: &t1, CompletedAt: &t2,
					SubSpans: []payload.Span{
						{ID: "turn-1", Kind: "turn", InputTokens: 300, CacheReadInputTokens: 150, OutputTokens: 60, ReasoningOutputTokens: 25, Start: t1, End: t2, Status: "completed"},
						{ID: "tool-1", ParentID: "turn-1", Kind: "tool", ToolName: "Read", ToolCalls: 1, Start: t1, End: t2, Status: "completed"},
					},
				},
				{
					Stage: "quality_gate", InvocationNumber: 1, AttemptNumber: 1, Status: "completed",
					InputTokens: 200, CachedInputTokens: 50, OutputTokens: 40, ReasoningOutputTokens: 10,
					CostUSD: 0.03, ToolCalls: 1, StartedAt: &t2, CompletedAt: &t3,
					SubSpans: []payload.Span{
						{ID: "turn-1", Kind: "turn", InputTokens: 200, CacheReadInputTokens: 50, OutputTokens: 40, ReasoningOutputTokens: 10, Start: t2, End: t3, Status: "completed"},
						{ID: "tool-1", ParentID: "turn-1", Kind: "tool", ToolName: "Grep", ToolCalls: 1, Start: t2, End: t3, Status: "completed"},
					},
				},
			},
			wantIn: 600, wantCached: 200, wantOut: 120, wantReasoning: 35, wantCost: 0.08, wantTools: 2,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			exec := &reviewExecution{RunStartedAt: t0}
			for _, ev := range tc.events {
				exec.recordProviderAttempt(ev)
			}
			spans := exec.buildSpans(t3)
			require.NotEmpty(t, spans)
			assert.Equal(t, "review_run", spans[0].Stage)
			assert.Zero(t, spans[0].InputTokens)
			assert.Zero(t, spans[0].CostUSD)
			assert.Zero(t, spans[0].ToolCalls)

			var gotIn, gotCached, gotOut, gotReasoning int64
			var gotCost float64
			var gotTools int
			for _, sp := range spans {
				gotIn += sp.InputTokens
				gotCached += sp.CacheReadInputTokens
				gotOut += sp.OutputTokens
				gotReasoning += sp.ReasoningOutputTokens
				gotCost += sp.CostUSD
				gotTools += sp.ToolCalls
			}
			assert.Equal(t, tc.wantIn, gotIn)
			assert.Equal(t, tc.wantCached, gotCached)
			assert.Equal(t, tc.wantOut, gotOut)
			assert.Equal(t, tc.wantReasoning, gotReasoning)
			assert.InDelta(t, tc.wantCost, gotCost, 1e-9)
			assert.Equal(t, tc.wantTools, gotTools)
		})
	}
}

func TestSpansSubAgentUsageTreeSumMatchesEventTotals(t *testing.T) {
	t0 := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	t1 := t0.Add(time.Second)
	t2 := t0.Add(2 * time.Second)
	t3 := t0.Add(3 * time.Second)

	exec := &reviewExecution{RunStartedAt: t0}
	exec.recordProviderAttempt(service.ProviderAttemptEvent{
		Stage: "agent", InvocationNumber: 1, AttemptNumber: 1,
		Status: "completed", RequestedModel: "claude-fable-5-1", PrimaryServedModel: "claude-fable-5-1",
		InputTokens: 1000, CachedInputTokens: 500, OutputTokens: 200, ReasoningOutputTokens: 60,
		CostUSD: 0.05, ToolCalls: 2, StartedAt: &t0, CompletedAt: &t3,
		SubSpans: []payload.Span{
			{ID: "turn-1", Kind: "turn", InputTokens: 500, CacheReadInputTokens: 250, OutputTokens: 90, ReasoningOutputTokens: 40, Start: t0, End: t1, Status: "completed"},
			{ID: "tool-1", ParentID: "turn-1", Kind: "tool", ToolName: "Agent", ToolCalls: 1, Start: t1, End: t2, Status: "completed"},
			{ID: "turn-2", ParentID: "tool-1", Kind: "subagent_turn", ResponseModel: "claude-fable-5-1", Start: t1, End: t2, Status: "completed"},
			{ID: "tool-2", ParentID: "turn-2", Kind: "subagent_tool", ToolName: "Grep", Start: t1, End: t2, Status: "completed"},
			{ID: "turn-3", Kind: "turn", InputTokens: 300, CacheReadInputTokens: 150, OutputTokens: 60, Start: t2, End: t3, Status: "completed"},
			{ID: "tool-3", ParentID: "turn-3", Kind: "tool", ToolName: "Read", ToolCalls: 1, Start: t2, End: t3, Status: "completed"},
		},
	})

	spans := exec.buildSpans(t3)
	var stageSpan, subTurnSpan, subToolSpan payload.Span
	var gotIn, gotCached, gotOut, gotReasoning int64
	var gotCost float64
	var gotTools int
	for _, sp := range spans {
		if sp.ID == "agent:i1:a1" {
			stageSpan = sp
		}
		if sp.Kind == "subagent_turn" {
			subTurnSpan = sp
		}
		if sp.Kind == "subagent_tool" {
			subToolSpan = sp
		}
		gotIn += sp.InputTokens
		gotCached += sp.CacheReadInputTokens
		gotOut += sp.OutputTokens
		gotReasoning += sp.ReasoningOutputTokens
		gotCost += sp.CostUSD
		gotTools += sp.ToolCalls
	}

	assert.Equal(t, int64(200), stageSpan.InputTokens)
	assert.Equal(t, int64(100), stageSpan.CacheReadInputTokens)
	assert.Equal(t, int64(50), stageSpan.OutputTokens)
	assert.Equal(t, int64(20), stageSpan.ReasoningOutputTokens)
	assert.Equal(t, "agent:i1:a1/tool-1", subTurnSpan.ParentID)
	assert.Equal(t, "claude-fable-5-1", subTurnSpan.ResponseModel)
	assert.Equal(t, "Grep", subToolSpan.ToolName)

	assert.Equal(t, int64(1000), gotIn)
	assert.Equal(t, int64(500), gotCached)
	assert.Equal(t, int64(200), gotOut)
	assert.Equal(t, int64(60), gotReasoning)
	assert.InDelta(t, 0.05, gotCost, 1e-9)
	assert.Equal(t, 2, gotTools)
}

func TestBuildSpansRootContainsChildren(t *testing.T) {
	runStart := time.Date(2026, 12, 17, 12, 0, 10, 0, time.UTC)
	completedAt := time.Date(2026, 12, 17, 12, 0, 20, 0, time.UTC)
	earlyStart := runStart.Add(-3 * time.Second)
	lateEnd := completedAt.Add(4 * time.Second)

	exec := &reviewExecution{RunStartedAt: runStart}
	exec.recordProviderAttempt(service.ProviderAttemptEvent{
		Stage: "agent", InvocationNumber: 1, AttemptNumber: 1, Status: "completed",
		StartedAt: &earlyStart, CompletedAt: &completedAt,
		SubSpans: []payload.Span{
			{ID: "turn-1", Kind: "turn", Start: earlyStart, End: lateEnd, Status: "completed"},
		},
	})

	spans := exec.buildSpans(completedAt)
	require.GreaterOrEqual(t, len(spans), 2)
	root := spans[0]
	assert.Equal(t, "review_run", root.Stage)
	assert.Equal(t, earlyStart, root.Start)
	assert.Equal(t, lateEnd, root.End)
	for _, sp := range spans[1:] {
		assert.False(t, root.Start.After(sp.Start), "root start %s after child %s start %s", root.Start, sp.ID, sp.Start)
		assert.False(t, sp.End.After(root.End), "child %s end %s after root end %s", sp.ID, sp.End, root.End)
	}
}

func TestTranscriptPolicyAndLocalSink(t *testing.T) {
	t.Run("failed policy", func(t *testing.T) {
		assert.False(t, shouldPersistTranscript("failed", "run-1", "/tmp/a.jsonl", "completed"))
		assert.True(t, shouldPersistTranscript("failed", "run-1", "/tmp/a.jsonl", "failed"))
		assert.True(t, shouldPersistTranscript("failed", "run-1", "/tmp/a.jsonl", "cancelled"))
	})
	t.Run("all policy", func(t *testing.T) {
		assert.True(t, shouldPersistTranscript("all", "run-1", "/tmp/a.jsonl", "completed"))
		assert.True(t, shouldPersistTranscript("all", "run-1", "/tmp/a.jsonl", "failed"))
	})
	t.Run("sample policy", func(t *testing.T) {
		assert.True(t, shouldPersistTranscript("sample:10", "run-1", "/tmp/a.jsonl", "failed"))
		assert.True(t, shouldPersistTranscript("sample:1", "run-1", "/tmp/a.jsonl", "completed"))
		kept := 0
		for i := range 200 {
			id := fmt.Sprintf("run-sample-%d", i)
			first := shouldPersistTranscript("sample:10", id, "", "completed")
			second := shouldPersistTranscript("sample:10", id, "", "completed")
			assert.Equal(t, first, second, "sampling must be deterministic per run id")
			if first {
				kept++
			}
		}
		assert.Greater(t, kept, 0)
		assert.Less(t, kept, 200)
	})

	t.Run("local directory gzip sink execution attempts and retry key", func(t *testing.T) {
		reviewDir := t.TempDir()
		logDir := t.TempDir()
		rawLog := filepath.Join(logDir, "acme__example__pr1__i2.jsonl")
		rawBody := `{"type":"system","subtype":"init","model":"claude-fable-5-1"}` + "\n" + `{"type":"result","result":"[]"}` + "\n"
		require.NoError(t, os.WriteFile(rawLog, []byte(rawBody), 0o600))

		p := &Poller{
			cfg:       &config.Config{ReviewSpans: true, ReviewTranscripts: "all", AgentLogsDir: logDir},
			reviewDir: reviewDir,
		}
		p.agentLogSink("run-acme-42", 1, 1)(rawLog, "agent", 2, "completed")
		p.agentLogSink("run-acme-42", 2, 1)(rawLog, "agent", 2, "completed")
		p.agentLogSink("run-acme-42", 2, 2)(rawLog, "quality_gate", 1, "failed")

		gzPath1 := filepath.Join(reviewDir, "agent-logs", "run-acme-42", "e1", "agent-i2.jsonl.gz")
		gzPath2 := filepath.Join(reviewDir, "agent-logs", "run-acme-42", "e2", "agent-i2.jsonl.gz")
		got1 := readGzipFile(t, gzPath1)
		lines1 := strings.Split(strings.TrimSpace(got1), "\n")
		require.Len(t, lines1, 3)
		assert.Contains(t, lines1[0], `"prism.transcript.meta"`)
		assert.Contains(t, lines1[0], `"run-acme-42"`)
		assert.Contains(t, lines1[0], `"execution_attempt":1`)
		assert.Equal(t, strings.TrimSpace(rawBody), strings.Join(lines1[1:], "\n"))

		got2 := readGzipFile(t, gzPath2)
		assert.Contains(t, strings.Split(strings.TrimSpace(got2), "\n")[0], `"execution_attempt":2`)

		retryPath := filepath.Join(reviewDir, "agent-logs", "run-acme-42", "e2", "quality_gate-i1-a2.jsonl.gz")
		assert.FileExists(t, retryPath)
	})

	t.Run("storage sink and swallowed errors", func(t *testing.T) {
		logDir := t.TempDir()
		rawLog := filepath.Join(logDir, "acme__example__pr1.jsonl")
		require.NoError(t, os.WriteFile(rawLog, []byte(`{"type":"turn.started"}`+"\n"), 0o600))

		store := &transcriptStubStorage{}
		p := &Poller{
			cfg:     &config.Config{ReviewSpans: true, ReviewTranscripts: "all"},
			storage: store,
		}
		p.agentLogSink("run-acme-99", 3, 1)(rawLog, "verify_agent", 3, "completed")
		require.Contains(t, store.saved, "agent-logs/run-acme-99/e3/verify_agent-i3.jsonl.gz")
		assert.Equal(t, "application/gzip", store.contentTypes["agent-logs/run-acme-99/e3/verify_agent-i3.jsonl.gz"])

		// Missing source file and failing sink must log and swallow without panicking.
		store.err = errors.New("storage down")
		assert.NotPanics(t, func() {
			p.agentLogSink("run-acme-99", 3, 1)(rawLog, "agent", 1, "failed")
			p.agentLogSink("run-acme-99", 3, 1)(filepath.Join(logDir, "missing.jsonl"), "agent", 1, "failed")
		})
	})
}

func TestTranscriptsIndependentOfReviewSpans(t *testing.T) {
	t.Setenv("REVIEW_SPANS", "off")
	t.Setenv("REVIEW_TRANSCRIPTS", "all")
	cfg := config.Load()
	require.False(t, cfg.ReviewSpans)
	require.Equal(t, "all", cfg.ReviewTranscripts)

	database, err := db.NewGormSQLite(":memory:")
	require.NoError(t, err)
	defer database.Close()

	reviewDir := t.TempDir()
	logDir := t.TempDir()
	cfg.AgentLogsDir = logDir

	p := &Poller{cfg: cfg, db: database, reviewDir: reviewDir}
	job := customReviewJob(t, "run-transcripts-only-1")
	job.PR.Owner = "acme"
	job.PR.Repo = "example"
	exec, err := p.beginReviewExecution(job)
	require.NoError(t, err)
	exec.ExecutionAttempt = 2

	agentCfg := p.agentConfigForExecution(exec, "")
	assert.False(t, agentCfg.RecordSpans)
	assert.NotNil(t, agentCfg.LogSink)
	assert.Nil(t, agentCfg.FailureLogSink)

	verifyCfg := p.verifyAgentConfigForRun(context.Background(), t.TempDir(), job.PR.Owner, job.PR.Repo, job.RunID, exec.ExecutionAttempt)
	assert.False(t, verifyCfg.RecordSpans)
	assert.NotNil(t, verifyCfg.LogSink)
	assert.Nil(t, verifyCfg.FailureLogSink)

	rawLog := filepath.Join(logDir, "acme__example__pr7.jsonl")
	require.NoError(t, os.WriteFile(rawLog, []byte(`{"type":"result","result":"[]"}`+"\n"), 0o600))
	agentCfg.LogSink(rawLog, "agent", 1, "completed")
	assert.FileExists(t, filepath.Join(reviewDir, "agent-logs", job.RunID, "e2", "agent-i1.jsonl.gz"))

	rr := &ReviewResult{}
	if p.spansEnabled() {
		rr.Spans = exec.buildSpans(time.Now().UTC())
	}
	sidecar, err := buildReviewSidecar("acme", "example", 7, "abc1234567890", rr)
	require.NoError(t, err)
	assert.NotContains(t, string(sidecar), `"spans"`)
}

func TestH2NonProviderStageSpans(t *testing.T) {
	t0 := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	p := &Poller{cfg: &config.Config{ReviewSpans: true}}
	exec := &reviewExecution{
		Job: ReviewJob{
			RunID: "run-h2-stages-1",
			PR:    github.PullRequest{Owner: "acme", Repo: "example", Number: 12, CommitSHA: "abc1234567890"},
		},
		RunStartedAt: t0,
	}

	p.recordStageSpan(exec, payload.Span{Stage: "fetch_inputs", Start: t0, End: t0.Add(200 * time.Millisecond), Status: "completed"})
	p.recordStageSpan(exec, payload.Span{Stage: "shared_checkout", Start: t0.Add(200 * time.Millisecond), End: t0.Add(900 * time.Millisecond), Status: "completed"})
	p.recordStageSpan(exec, payload.Span{Stage: "slot_wait", Invocation: 1, Start: t0.Add(900 * time.Millisecond), End: t0.Add(950 * time.Millisecond), Status: "completed"})
	p.recordAgentPrepSpans(exec, &service.AgentReview{
		CloneStartedAt:   t0.Add(950 * time.Millisecond),
		CloneDurationMS:  40,
		DiffStartedAt:    t0.Add(990 * time.Millisecond),
		DiffDurationMS:   20,
		GatesStartedAt:   t0.Add(1010 * time.Millisecond),
		GatesDurationMS:  30,
		PromptStartedAt:  t0.Add(1040 * time.Millisecond),
		PromptDurationMS: 10,
	}, 0)
	p.recordStageSpan(exec, payload.Span{Stage: "quorum_wait", Start: t0.Add(2 * time.Second), End: t0.Add(3 * time.Second), Status: "completed", StopReason: "quorum"})
	p.recordStageSpan(exec, payload.Span{Stage: "ensemble_drain", Start: t0.Add(3 * time.Second), End: t0.Add(3200 * time.Millisecond), Status: "completed"})
	p.recordStageSpan(exec, payload.Span{Stage: "verify_packet_build", Start: t0.Add(3300 * time.Millisecond), End: t0.Add(3500 * time.Millisecond), Status: "completed"})
	p.recordStageSpan(exec, payload.Span{Stage: "artifact_save", Start: t0.Add(4120 * time.Millisecond), End: t0.Add(4200 * time.Millisecond), Status: "completed"})

	spans := exec.buildSpans(t0.Add(4200 * time.Millisecond))
	require.Len(t, spans, 12)
	root := spans[0]
	assert.Equal(t, "run", root.ID)
	assert.Equal(t, "review_run", root.Stage)
	assert.Equal(t, t0, root.Start)
	assert.Equal(t, t0.Add(4200*time.Millisecond), root.End)

	seenIDs := map[string]bool{root.ID: true}
	byStage := map[string]payload.Span{}
	for _, sp := range spans[1:] {
		assert.False(t, seenIDs[sp.ID], "duplicate span id %s", sp.ID)
		seenIDs[sp.ID] = true
		assert.Equal(t, "run", sp.ParentID, "span %s parent", sp.ID)
		assert.False(t, sp.Start.IsZero(), "span %s start", sp.ID)
		assert.False(t, sp.End.IsZero(), "span %s end", sp.ID)
		assert.False(t, sp.End.Before(sp.Start), "span %s end before start", sp.ID)
		assert.NotEmpty(t, sp.Status, "span %s status", sp.ID)
		assert.Zero(t, sp.CostUSD)
		assert.Zero(t, sp.InputTokens)
		byStage[sp.Stage] = sp
	}
	for _, want := range []string{
		"fetch_inputs", "shared_checkout", "slot_wait",
		"agent_clone", "agent_diff", "gates", "agent_prompt",
		"quorum_wait", "ensemble_drain", "verify_packet_build",
		"artifact_save",
	} {
		require.Contains(t, byStage, want)
		assert.Equal(t, "completed", byStage[want].Status)
	}
	assert.Equal(t, "quorum", byStage["quorum_wait"].StopReason)
}

func TestH2EnsembleAndVerifyNonProviderSpansEndToEnd(t *testing.T) {
	t0 := time.Now().UTC()
	withFakeRuns(t, map[int]fakeRun{})
	runEnsembleAgent = func(ctx context.Context, cfg service.AgentConfig, _ service.Spawner, _, _, _ string, _ int, _ string, _ []types.LineComment) (*service.AgentReview, error) {
		if cfg.Invocation == 5 {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		time.Sleep(time.Duration(cfg.Invocation*5) * time.Millisecond)
		now := time.Now().UTC()
		return &service.AgentReview{
			Comments:         finding("a.go", cfg.Invocation),
			CostUSD:          0.03,
			RequestedModel:   "openai/gpt-5.6-sol",
			DiffStartedAt:    now,
			DiffDurationMS:   4,
			PromptStartedAt:  now.Add(4 * time.Millisecond),
			PromptDurationMS: 2,
		}, nil
	}

	p := &Poller{cfg: &config.Config{ReviewSpans: true}, ensembleSlots: make(chan struct{}, 5)}
	exec := &reviewExecution{
		Job:          ReviewJob{RunID: "run-h2-ens-1", PR: github.PullRequest{Owner: "acme", Repo: "example", Number: 7, CommitSHA: "abc1234"}},
		RunStartedAt: t0,
	}
	_, report, err := p.runEnsembleAgentsForExecution(context.Background(), exec, ensembleCfg(), service.AgentConfig{Model: "openai/gpt-5.6-sol"}, "acme", "example", "main", 7, "abc1234")
	require.NoError(t, err)
	assert.Equal(t, "quorum", report.StopReason)

	origGit := newVerifyGit
	newVerifyGit = func(string) verify.Git { return stubGit{} }
	t.Cleanup(func() { newVerifyGit = origGit })
	origComp := newVerifyCompleter
	newVerifyCompleter = func(_, _, _ string) verify.Completer {
		return &stubCompleter{reply: `[{"key":"F1","status":"keep","reason":"confirmed"}]`}
	}
	t.Cleanup(func() { newVerifyCompleter = origComp })
	p.cfg.VerifyPacketCall = true
	p.cfg.OpenRouterAPIKey = "test-key"
	p.cfg.VerifyModel = "anthropic/claude-fable-5.1"
	rep := &VerifyReport{Mode: verifyModeOn, Sync: true, PublishBound: true, Findings: 1}
	_ = p.runVerify(context.Background(), verifyTarget{Owner: "acme", Repo: "example", Number: 7, Exec: exec}, verify.Input{
		Head: "abc1234",
		Findings: []verify.Finding{{
			Key:     "F1",
			Comment: types.LineComment{FilePath: "a.go", LineNumber: 1, Importance: "MEDIUM", CommentBody: "bug"},
		}},
	}, rep)

	spans := exec.buildSpans(time.Now().UTC())
	stageCounts := map[string]int{}
	for _, sp := range spans[1:] {
		stageCounts[sp.Stage]++
		assert.Equal(t, "run", sp.ParentID)
		assert.False(t, sp.Start.IsZero(), "span %s missing start", sp.ID)
		assert.False(t, sp.End.IsZero(), "span %s missing end", sp.ID)
		assert.NotEmpty(t, sp.Status, "span %s missing status", sp.ID)
	}
	assert.Equal(t, 1, stageCounts["shared_checkout"])
	assert.Equal(t, 5, stageCounts["slot_wait"])
	assert.Equal(t, 1, stageCounts["quorum_wait"])
	assert.Equal(t, 1, stageCounts["ensemble_drain"])
	assert.Equal(t, 1, stageCounts["verify_packet_build"])
	assert.Equal(t, 4, stageCounts["agent_diff"])
	assert.Equal(t, 4, stageCounts["agent_prompt"])
	assert.Zero(t, stageCounts["agent_clone"])
}

func TestH6CancelledFailedTimeoutFindersRecordedHonestly(t *testing.T) {
	origRelaunch := ensembleRelaunchWindow
	ensembleRelaunchWindow = time.Second
	t.Cleanup(func() { ensembleRelaunchWindow = origRelaunch })

	t0 := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	exec := &reviewExecution{
		Job:          ReviewJob{RunID: "run-h6-1", PR: github.PullRequest{Owner: "acme", Repo: "example", Number: 9, CommitSHA: "def5678"}},
		RunStartedAt: t0,
	}

	withFakeRuns(t, map[int]fakeRun{})
	runEnsembleAgent = func(ctx context.Context, cfg service.AgentConfig, _ service.Spawner, _, _, _ string, _ int, _ string, _ []types.LineComment) (*service.AgentReview, error) {
		inv := cfg.Invocation
		s := t0.Add(time.Duration(inv) * 100 * time.Millisecond)
		switch inv {
		case 3:
			time.Sleep(5 * time.Millisecond)
			end := s.Add(2 * time.Second)
			exec.recordProviderAttempt(service.ProviderAttemptEvent{
				Stage: "agent", InvocationNumber: 3, AttemptNumber: 1,
				Provider: "openrouter", Backend: service.AgentBackendOpenRouter,
				RequestedModel: "openai/gpt-5.6-sol", PrimaryServedModel: "openai/gpt-5.6-sol",
				Status: "failed", StopReason: "wall_clock_timeout", ErrorCode: "deadline_exceeded",
				AssistantTurns: 4, BudgetUnitsUsed: 6,
				InputTokens: 6000, CachedInputTokens: 3000, OutputTokens: 500, ReasoningOutputTokens: 120,
				CostUSD: 0.045, ToolCalls: 2, StartedAt: &s, CompletedAt: &end, DurationMS: 2000,
				SubSpans: []payload.Span{
					{ID: "turn-1", Kind: "turn", Start: s, End: s.Add(time.Second), Status: "completed"},
					{ID: "tool-1", ParentID: "turn-1", Kind: "tool", ToolName: "command_execution", ToolCalls: 1, Start: s.Add(time.Second), End: end, Status: "completed"},
				},
			})
			return nil, fmt.Errorf("agent: %w", service.ErrAgentWallClockTimeout)
		case 5:
			<-ctx.Done()
			end := s.Add(1500 * time.Millisecond)
			exec.recordProviderAttempt(service.ProviderAttemptEvent{
				Stage: "agent", InvocationNumber: 5, AttemptNumber: 1,
				Provider: "openrouter", Backend: service.AgentBackendOpenRouter,
				RequestedModel: "openai/gpt-5.6-sol", PrimaryServedModel: "openai/gpt-5.6-sol",
				Status: "failed", StopReason: "cancelled", ErrorCode: "context_canceled",
				AssistantTurns: 2, BudgetUnitsUsed: 3,
				InputTokens: 4000, CachedInputTokens: 2000, OutputTokens: 300, ReasoningOutputTokens: 80,
				CostUSD: 0.032, ToolCalls: 1, StartedAt: &s, CompletedAt: &end, DurationMS: 1500,
				SubSpans: []payload.Span{
					{ID: "turn-1", Kind: "turn", Start: s, End: s.Add(time.Second), Status: "completed"},
					{ID: "tool-1", ParentID: "turn-1", Kind: "tool", ToolName: "command_execution", ToolCalls: 0, Start: s.Add(time.Second), End: end, Status: "incomplete"},
				},
			})
			return nil, ctx.Err()
		case 6:
			time.Sleep(5 * time.Millisecond)
			return nil, fmt.Errorf("agent: %w: network down", service.ErrCloneFailed)
		default:
			time.Sleep(time.Duration(inv*10) * time.Millisecond)
			end := s.Add(time.Second)
			exec.recordProviderAttempt(service.ProviderAttemptEvent{
				Stage: "agent", InvocationNumber: inv, AttemptNumber: 1,
				Provider: "openrouter", Backend: service.AgentBackendOpenRouter,
				RequestedModel: "openai/gpt-5.6-sol", PrimaryServedModel: "openai/gpt-5.6-sol",
				Status: "completed", StopReason: "completed",
				AssistantTurns: 3, BudgetUnitsUsed: 4,
				InputTokens: 2000, CachedInputTokens: 1000, OutputTokens: 200, ReasoningOutputTokens: 50,
				CostUSD: 0.03, ToolCalls: 1, StartedAt: &s, CompletedAt: &end, DurationMS: 1000,
			})
			return &service.AgentReview{
				Comments:        finding("a.go", 10),
				CostUSD:         0.03,
				InputTokens:     2000,
				OutputTokens:    200,
				AssistantTurns:  3,
				BudgetUnitsUsed: 4,
				RequestedModel:  "openai/gpt-5.6-sol",
				ServedModel:     "openai/gpt-5.6-sol",
			}, nil
		}
	}

	p := &Poller{cfg: &config.Config{ReviewSpans: true}, ensembleSlots: make(chan struct{}, 10)}
	review, report, err := p.runEnsembleAgentsForExecution(context.Background(), exec, ensembleCfg(), service.AgentConfig{Model: "openai/gpt-5.6-sol"}, "acme", "example", "main", 9, "def5678")
	require.NoError(t, err)
	assert.Equal(t, "quorum", report.StopReason)
	assert.Equal(t, 4, report.Valid)
	assert.Equal(t, 4, report.Merged)
	assert.Len(t, review.Comments, 2)

	runsByInv := map[int]EnsembleRun{}
	for _, r := range report.Runs {
		runsByInv[r.Invocation] = r
	}
	assert.Equal(t, "valid", runsByInv[1].Status)
	require.Len(t, runsByInv[1].Comments, 1)
	assert.Equal(t, "A-1", runsByInv[1].Comments[0].ID)
	assert.Equal(t, 3, runsByInv[1].AssistantTurns)

	assert.Equal(t, "failed", runsByInv[3].Status)
	assert.InDelta(t, 0.045, runsByInv[3].CostUSD, 1e-9)
	assert.Equal(t, int64(6000), runsByInv[3].InputTokens)
	assert.Equal(t, int64(500), runsByInv[3].OutputTokens)
	assert.Equal(t, 4, runsByInv[3].AssistantTurns)
	assert.Equal(t, 6, runsByInv[3].BudgetUnits)
	assert.Equal(t, "openai/gpt-5.6-sol", runsByInv[3].ServedModel)

	assert.Equal(t, "cancelled", runsByInv[5].Status)
	assert.InDelta(t, 0.032, runsByInv[5].CostUSD, 1e-9)
	assert.Equal(t, int64(4000), runsByInv[5].InputTokens)
	assert.Equal(t, int64(300), runsByInv[5].OutputTokens)
	assert.Equal(t, 2, runsByInv[5].AssistantTurns)
	assert.Equal(t, 3, runsByInv[5].BudgetUnits)
	assert.Equal(t, "openai/gpt-5.6-sol", runsByInv[5].ServedModel)

	assert.InDelta(t, 4*0.03+0.045+0.032, report.TotalCostUSD, 1e-9)

	spans := exec.buildSpans(t0.Add(5 * time.Second))
	byID := map[string]payload.Span{}
	var sumIn, sumCached, sumOut, sumReason int64
	var sumCost float64
	var sumTools, sumTurns int
	for _, sp := range spans {
		byID[sp.ID] = sp
		sumIn += sp.InputTokens
		sumCached += sp.CacheReadInputTokens
		sumOut += sp.OutputTokens
		sumReason += sp.ReasoningOutputTokens
		sumCost += sp.CostUSD
		sumTools += sp.ToolCalls
		sumTurns += sp.AssistantTurns
	}

	assert.Equal(t, "timeout", byID["agent:i3:a1"].Status)
	assert.Equal(t, "wall_clock_timeout", byID["agent:i3:a1"].StopReason)
	assert.Equal(t, 4, byID["agent:i3:a1"].AssistantTurns)
	assert.InDelta(t, 0.045, byID["agent:i3:a1"].CostUSD, 1e-9)
	assert.Contains(t, byID, "agent:i3:a1/turn-1")
	assert.Contains(t, byID, "agent:i3:a1/tool-1")

	assert.Equal(t, "cancelled", byID["agent:i5:a1"].Status)
	assert.Equal(t, "cancelled", byID["agent:i5:a1"].StopReason)
	assert.Equal(t, 2, byID["agent:i5:a1"].AssistantTurns)
	assert.InDelta(t, 0.032, byID["agent:i5:a1"].CostUSD, 1e-9)
	assert.Contains(t, byID, "agent:i5:a1/turn-1")
	assert.Contains(t, byID, "agent:i5:a1/tool-1")
	assert.Equal(t, "incomplete", byID["agent:i5:a1/tool-1"].Status)

	assert.Equal(t, "failed", byID["agent:i6:a1"].Status)
	assert.Equal(t, "run", byID["agent:i6:a1"].ParentID)

	assert.Equal(t, int64(4*2000+6000+4000), sumIn)
	assert.Equal(t, int64(4*1000+3000+2000), sumCached)
	assert.Equal(t, int64(4*200+500+300), sumOut)
	assert.Equal(t, int64(4*50+120+80), sumReason)
	assert.InDelta(t, 4*0.03+0.045+0.032, sumCost, 1e-9)
	assert.Equal(t, 4*1+2+1, sumTools)
	assert.Equal(t, 4*3+4+2, sumTurns)
}

func TestStatusRemapLimitedToAgentAndOverridesWin(t *testing.T) {
	t0 := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	t1 := t0.Add(time.Second)

	exec := &reviewExecution{RunStartedAt: t0}
	for _, stage := range []string{"verify", "verify_agent", "quality_gate", "ensemble_merge", "publish_rewrite"} {
		ev := service.ProviderAttemptEvent{
			Stage: stage, InvocationNumber: 1, AttemptNumber: 1,
			Status: "failed", StopReason: "wall_clock_timeout", ErrorCode: "deadline_exceeded",
			StartedAt: &t0, CompletedAt: &t1,
		}
		exec.recordProviderAttempt(ev)

		var detail []payload.Span
		require.NoError(t, json.Unmarshal([]byte(attemptDetailJSON(ev)), &detail))
		require.Len(t, detail, 1)
		assert.Equal(t, "failed", detail[0].Status, "stage %s attempt detail must keep failed", stage)
		assert.Equal(t, "wall_clock_timeout", detail[0].StopReason)
	}

	exec.recordProviderAttempt(service.ProviderAttemptEvent{
		Stage: "agent", InvocationNumber: 1, AttemptNumber: 1,
		Status: "failed", StopReason: "cancelled", ErrorCode: "context_canceled",
		StartedAt: &t0, CompletedAt: &t1,
	})
	exec.recordProviderAttempt(service.ProviderAttemptEvent{
		Stage: "agent", InvocationNumber: 2, AttemptNumber: 1,
		Status: "failed", StopReason: "process_error", ErrorCode: "process_exit_error",
		StartedAt: &t0, CompletedAt: &t1,
	})
	exec.recordProviderAttempt(service.ProviderAttemptEvent{
		Stage: "agent", InvocationNumber: 3, AttemptNumber: 1,
		Status: "failed", StopReason: "wall_clock_timeout", ErrorCode: "deadline_exceeded",
		StartedAt: &t0, CompletedAt: &t1,
	})
	exec.recordProviderAttempt(service.ProviderAttemptEvent{
		Stage: "agent", InvocationNumber: 4, AttemptNumber: 1,
		Status: "failed", StopReason: "spawn_error", ErrorCode: "spawn_failed",
		StartedAt: &t0, CompletedAt: &t1,
	})
	exec.finderSpanOverrides = map[int]finderSpanOverride{
		1: {status: "failed", stopReason: "error"},
		2: {status: "cancelled", stopReason: "cancelled"},
		3: {status: "cancelled", stopReason: "cancelled"},
		4: {status: "failed", stopReason: "error"},
	}

	byID := map[string]payload.Span{}
	for _, sp := range exec.buildSpans(t1) {
		byID[sp.ID] = sp
	}
	for _, stage := range []string{"verify", "verify_agent", "quality_gate", "ensemble_merge", "publish_rewrite"} {
		sp := byID[stage+":i1:a1"]
		assert.Equal(t, "failed", sp.Status, "stage %s span must keep failed", stage)
		assert.Equal(t, "wall_clock_timeout", sp.StopReason)
	}
	assert.Equal(t, "failed", byID["agent:i1:a1"].Status)
	assert.Equal(t, "error", byID["agent:i1:a1"].StopReason)
	assert.Equal(t, "cancelled", byID["agent:i2:a1"].Status)
	assert.Equal(t, "cancelled", byID["agent:i2:a1"].StopReason)
	assert.Equal(t, "cancelled", byID["agent:i3:a1"].Status)
	assert.Equal(t, "cancelled", byID["agent:i3:a1"].StopReason)
	assert.Equal(t, "failed", byID["agent:i4:a1"].Status)
	assert.Equal(t, "spawn_error", byID["agent:i4:a1"].StopReason)
}

func TestH2AndH6OffSwitchEnsembleMatchesBase(t *testing.T) {
	origRelaunch := ensembleRelaunchWindow
	ensembleRelaunchWindow = time.Second
	t.Cleanup(func() { ensembleRelaunchWindow = origRelaunch })

	t0 := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	t1 := t0.Add(2 * time.Second)

	for _, envVal := range []string{"", "off"} {
		t.Run("REVIEW_SPANS="+envVal, func(t *testing.T) {
			t.Setenv("REVIEW_SPANS", envVal)
			t.Setenv("OPENROUTER_API_KEY", "")
			cfg := config.Load()
			require.False(t, cfg.ReviewSpans)

			exec := &reviewExecution{
				Job:          ReviewJob{RunID: "run-off-ens", PR: github.PullRequest{Owner: "acme", Repo: "example", Number: 7, CommitSHA: "abc1234"}},
				RunStartedAt: t0,
			}

			withFakeRuns(t, map[int]fakeRun{})
			runEnsembleAgent = func(ctx context.Context, agentCfg service.AgentConfig, _ service.Spawner, _, _, _ string, _ int, _ string, _ []types.LineComment) (*service.AgentReview, error) {
				inv := agentCfg.Invocation
				s := t0.Add(time.Duration(inv) * 100 * time.Millisecond)
				switch inv {
				case 3:
					time.Sleep(5 * time.Millisecond)
					end := s.Add(time.Second)
					exec.recordProviderAttempt(service.ProviderAttemptEvent{
						Stage: "agent", InvocationNumber: 3, AttemptNumber: 1,
						RequestedModel: "openai/gpt-5.6-sol", PrimaryServedModel: "openai/gpt-5.6-sol",
						Status: "failed", StopReason: "wall_clock_timeout", ErrorCode: "deadline_exceeded",
						InputTokens: 6000, OutputTokens: 500, AssistantTurns: 4, BudgetUnitsUsed: 6, CostUSD: 0.045,
						StartedAt: &s, CompletedAt: &end, DurationMS: 1000,
					})
					return nil, fmt.Errorf("agent: %w", service.ErrAgentWallClockTimeout)
				case 5:
					<-ctx.Done()
					end := s.Add(time.Second)
					exec.recordProviderAttempt(service.ProviderAttemptEvent{
						Stage: "agent", InvocationNumber: 5, AttemptNumber: 1,
						RequestedModel: "openai/gpt-5.6-sol", PrimaryServedModel: "openai/gpt-5.6-sol",
						Status: "failed", StopReason: "cancelled", ErrorCode: "context_canceled",
						InputTokens: 4000, OutputTokens: 300, AssistantTurns: 2, BudgetUnitsUsed: 3, CostUSD: 0.032,
						StartedAt: &s, CompletedAt: &end, DurationMS: 1000,
					})
					return nil, ctx.Err()
				default:
					time.Sleep(time.Duration(inv*5) * time.Millisecond)
					end := s.Add(time.Second)
					exec.recordProviderAttempt(service.ProviderAttemptEvent{
						Stage: "agent", InvocationNumber: inv, AttemptNumber: 1,
						RequestedModel: "openai/gpt-5.6-sol", PrimaryServedModel: "openai/gpt-5.6-sol",
						Status: "completed", StopReason: "completed",
						InputTokens: 1000, OutputTokens: 100, AssistantTurns: 3, BudgetUnitsUsed: 4, CostUSD: 0.03,
						StartedAt: &s, CompletedAt: &end, DurationMS: 1000,
					})
					return &service.AgentReview{
						Comments:         []types.LineComment{{ID: "A-1", FilePath: "main.go", LineNumber: 10, Importance: "MEDIUM", CommentBody: "check nil"}},
						CostUSD:          0.03,
						InputTokens:      1000,
						OutputTokens:     100,
						AssistantTurns:   3,
						BudgetUnitsUsed:  4,
						RequestedModel:   "openai/gpt-5.6-sol",
						ServedModel:      "openai/gpt-5.6-sol",
						DiffStartedAt:    s,
						DiffDurationMS:   4,
						GatesStartedAt:   s.Add(4 * time.Millisecond),
						GatesDurationMS:  3,
						PromptStartedAt:  s.Add(7 * time.Millisecond),
						PromptDurationMS: 2,
					}, nil
				}
			}

			p := &Poller{cfg: cfg, ensembleSlots: make(chan struct{}, 10)}
			review, rep, err := p.runEnsembleAgentsForExecution(context.Background(), exec, ensembleCfg(), service.AgentConfig{Model: "openai/gpt-5.6-sol"}, "acme", "example", "main", 7, "abc1234")
			require.NoError(t, err)
			require.NotNil(t, review)

			assert.Empty(t, exec.stageSpans)
			assert.Empty(t, exec.finderSpanOverrides)
			assert.Equal(t, "quorum", rep.StopReason)
			assert.Equal(t, 4, rep.Valid)
			assert.Equal(t, 4, rep.Merged)
			assert.InDelta(t, 4*0.03, rep.TotalCostUSD, 1e-9)

			expectedRuns := make([]EnsembleRun, 0, len(rep.Runs))
			runsByInv := map[int]EnsembleRun{}
			for _, r := range rep.Runs {
				runsByInv[r.Invocation] = r
				switch r.Invocation {
				case 3:
					assert.Equal(t, "failed", r.Status)
					assert.Zero(t, r.CostUSD)
					assert.Zero(t, r.InputTokens)
					assert.Zero(t, r.OutputTokens)
					assert.Zero(t, r.AssistantTurns)
					assert.Zero(t, r.BudgetUnits)
					assert.Empty(t, r.ServedModel)
					assert.Empty(t, r.RequestedFrom)
					expectedRuns = append(expectedRuns, EnsembleRun{
						Invocation: 3, Status: "failed", Error: r.Error, DurationMS: r.DurationMS,
					})
				case 5:
					assert.Equal(t, "cancelled", r.Status)
					assert.Zero(t, r.CostUSD)
					assert.Zero(t, r.InputTokens)
					assert.Zero(t, r.OutputTokens)
					assert.Zero(t, r.AssistantTurns)
					assert.Zero(t, r.BudgetUnits)
					assert.Empty(t, r.ServedModel)
					assert.Empty(t, r.RequestedFrom)
					expectedRuns = append(expectedRuns, EnsembleRun{
						Invocation: 5, Status: "cancelled", DurationMS: r.DurationMS,
					})
				default:
					assert.Equal(t, "valid", r.Status)
					assert.Zero(t, r.AssistantTurns)
					require.Len(t, r.Comments, 1)
					assert.Empty(t, r.Comments[0].ID)
					expectedRuns = append(expectedRuns, EnsembleRun{
						Invocation: r.Invocation, Status: "valid", DurationMS: r.DurationMS, Findings: 1,
						CostUSD: 0.03, InputTokens: 1000, OutputTokens: 100, Relaunch: r.Invocation == 6, Merged: true, BudgetUnits: 4,
						ServedModel: "openai/gpt-5.6-sol", RequestedFrom: "openai/gpt-5.6-sol",
						Comments: []ensembleComment{{File: "main.go", Line: 10, Severity: "MEDIUM", Comment: "check nil"}},
					})
				}
			}
			require.Contains(t, runsByInv, 3)
			require.Contains(t, runsByInv, 5)

			legacyRep := EnsembleReport{
				Runs: expectedRuns, Launched: rep.Launched, Valid: 4, Merged: 4, Relaunches: 1,
				StopReason: "quorum", QuorumMS: rep.QuorumMS, Merge: rep.Merge, MergeModel: rep.MergeModel,
				TotalCostUSD: 4 * 0.03,
			}
			assert.Equal(t, legacyRep, rep)

			rr := &ReviewResult{
				Comments: review.Comments,
				ReviewRun: &payload.ReviewRunInfo{
					RunID:        "run-off-ens",
					HTMLPath:     "runs/acme/example/7/abc1234/run-off-ens.html",
					JSONPath:     "runs/acme/example/7/abc1234/run-off-ens.json",
					StartedAt:    t0,
					CompletedAt:  t1,
					DurationMS:   2000,
					StageTimings: exec.stageTimings(t0.Add(time.Second), t1),
					Models:       []payload.ModelUse{{Stage: "agent", Provider: "openrouter", RequestedModel: "openai/gpt-5.6-sol"}},
					Ensemble:     rep.sidecar(),
				},
			}
			if p.spansEnabled() {
				rr.Spans = exec.buildSpans(t1)
			}
			gotBody, err := buildReviewSidecar("acme", "example", 7, "abc1234", rr)
			require.NoError(t, err)
			assert.NotContains(t, string(gotBody), `"spans"`)
			assert.NotContains(t, string(gotBody), `"assistant_turns"`)

			legacyBody, err := buildReviewSidecar("acme", "example", 7, "abc1234", &ReviewResult{
				Comments: review.Comments,
				ReviewRun: &payload.ReviewRunInfo{
					RunID:        "run-off-ens",
					HTMLPath:     "runs/acme/example/7/abc1234/run-off-ens.html",
					JSONPath:     "runs/acme/example/7/abc1234/run-off-ens.json",
					StartedAt:    t0,
					CompletedAt:  t1,
					DurationMS:   2000,
					StageTimings: exec.stageTimings(t0.Add(time.Second), t1),
					Models:       []payload.ModelUse{{Stage: "agent", Provider: "openrouter", RequestedModel: "openai/gpt-5.6-sol"}},
					Ensemble:     legacyRep.sidecar(),
				},
			})
			require.NoError(t, err)
			assert.True(t, bytes.Equal(legacyBody, gotBody), "sidecar JSON must match base format when REVIEW_SPANS is off")
		})
	}
}

func TestAttemptDetailJSONSanitizesNaNCost(t *testing.T) {
	detail := attemptDetailJSON(service.ProviderAttemptEvent{
		Stage: "agent", InvocationNumber: 1, AttemptNumber: 1, Status: "completed",
		CostUSD: math.NaN(),
	})
	assert.NotEmpty(t, detail)
	var spans []payload.Span
	require.NoError(t, json.Unmarshal([]byte(detail), &spans))
	require.Len(t, spans, 1)
	assert.Equal(t, 0.0, spans[0].CostUSD)
}

func TestReviewSpansOffLeavesReportHTMLByteIdentical(t *testing.T) {
	ts := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	makeInput := func(spansURL string) html.ReportInput {
		return html.ReportInput{
			PRNumber:    7,
			PRURL:       "https://github.com/acme/example/pull/7",
			PRTitle:     "Fix handler",
			PRBody:      "Summary",
			CommitSHA:   "abc1234567890",
			ModelName:   "model-x",
			GeneratedAt: ts,
			Diff:        "diff --git a/main.go b/main.go\n--- a/main.go\n+++ b/main.go\n@@ -1,1 +1,2 @@\n package main\n+var x = 1\n",
			Comments: []types.LineComment{{
				FilePath:    "main.go",
				LineNumber:  2,
				Importance:  "CRITICAL",
				CommentBody: "nil dereference",
			}},
			Stages: []html.StageRecord{{
				Name: "Review", Model: "model-x", Detail: "1 finding", CostUSD: 0.05, DurationMS: 4000,
			}},
			SpansURL: spansURL,
		}
	}

	baseline, err := html.GenerateReportFrom(makeInput(""))
	require.NoError(t, err)

	for _, envVal := range []string{"", "off"} {
		t.Run("REVIEW_SPANS="+envVal, func(t *testing.T) {
			t.Setenv("REVIEW_SPANS", envVal)
			cfg := config.Load()
			require.False(t, cfg.ReviewSpans)

			p := &Poller{cfg: cfg}
			exec := &reviewExecution{
				Job: ReviewJob{
					RunID: "run-off-report-1",
					PR:    customReviewJob(t, "run-off-report-1").PR,
				},
			}
			exec.Job.PR.Owner = "acme"
			exec.Job.PR.Repo = "example"
			exec.Job.PR.Number = 7
			exec.Job.PR.CommitSHA = "abc1234567890"

			spansURL := p.reviewSpansURL(exec)
			assert.Empty(t, spansURL)

			got, err := html.GenerateReportFrom(makeInput(spansURL))
			require.NoError(t, err)
			assert.True(t, bytes.Equal([]byte(baseline), []byte(got)))
			assert.NotContains(t, got, "Timing breakdown")
			assert.NotContains(t, got, "/reviews/spans/")
		})
	}

	t.Run("REVIEW_SPANS=on", func(t *testing.T) {
		t.Setenv("REVIEW_SPANS", "on")
		cfg := config.Load()
		require.True(t, cfg.ReviewSpans)

		p := &Poller{cfg: cfg}
		exec := &reviewExecution{
			Job: ReviewJob{
				RunID: "run-on-report-1",
				PR:    customReviewJob(t, "run-on-report-1").PR,
			},
		}
		exec.Job.PR.Owner = "acme"
		exec.Job.PR.Repo = "example"
		exec.Job.PR.Number = 7
		exec.Job.PR.CommitSHA = "abc1234567890"

		spansURL := p.reviewSpansURL(exec)
		assert.Equal(t, "/reviews/spans/runs/acme/example/7/abc1234/run-on-report-1.html", spansURL)

		got, err := html.GenerateReportFrom(makeInput(spansURL))
		require.NoError(t, err)
		assert.Contains(t, got, `<a href="/reviews/spans/runs/acme/example/7/abc1234/run-on-report-1.html">Timing breakdown</a>`)
	})
}

func readGzipFile(t *testing.T, path string) string {
	t.Helper()
	f, err := os.Open(path)
	require.NoError(t, err)
	defer f.Close()
	r, err := gzip.NewReader(f)
	require.NoError(t, err)
	defer r.Close()
	b, err := io.ReadAll(r)
	require.NoError(t, err)
	return string(b)
}

type transcriptStubStorage struct {
	saved        map[string][]byte
	contentTypes map[string]string
	err          error
}

func (s *transcriptStubStorage) ReviewExists(context.Context, string, string, int, string) (bool, error) {
	return false, nil
}

func (s *transcriptStubStorage) SaveReview(context.Context, string, string, int, string, []byte) (string, error) {
	return "", nil
}

func (s *transcriptStubStorage) SaveReviewSidecar(_ context.Context, filename, contentType string, content []byte) error {
	if s.err != nil {
		return s.err
	}
	if s.saved == nil {
		s.saved = map[string][]byte{}
		s.contentTypes = map[string]string{}
	}
	s.saved[filename] = append([]byte(nil), content...)
	s.contentTypes[filename] = contentType
	return nil
}

func TestFinderFailedBeforeParentDeadlineStaysFailed(t *testing.T) {
	e := &reviewExecution{}
	now := time.Now()
	all := []ensembleOutcome{
		{invocation: 1, invoked: true, err: errors.New("provider error"), started: now, finished: now},
		{invocation: 2, invoked: true, err: context.Canceled, started: now, finished: now},
	}
	e.reconcileEnsembleFinderSpans(all, nil, nil, true, now)
	if got := e.finderSpanOverrides[1].status; got != "failed" {
		t.Fatalf("finder 1 status = %q, want failed", got)
	}
	if got := e.finderSpanOverrides[2].status; got != "timeout" {
		t.Fatalf("finder 2 status = %q, want timeout", got)
	}
}

func TestReviewBudgetExpiryIsATimeoutForStagesAndWaitingFinders(t *testing.T) {
	ctx, cancel := context.WithCancelCause(context.Background())
	cancel(errReviewRunBudgetExceeded)
	if got := stageSpanStatus(ctx, ctx.Err()); got != "timeout" {
		t.Fatalf("stage status = %q, want timeout", got)
	}
	e := &reviewExecution{}
	now := time.Now()
	e.reconcileEnsembleFinderSpans([]ensembleOutcome{{invocation: 1, invoked: false, err: context.Canceled, started: now, finished: now}}, nil, nil, true, now)
	if got := e.finderSpanOverrides[1].status; got != "timeout" {
		t.Fatalf("waiting finder status = %q, want timeout", got)
	}
}

func TestStageObserverMapsBudgetExpiryToTimeout(t *testing.T) {
	ctx, cancel := context.WithCancelCause(context.Background())
	cancel(errReviewRunBudgetExceeded)
	e := &reviewExecution{}
	e.stageObserver(ctx)(payload.Span{Stage: "fetch_inputs", Status: "cancelled"})
	e.stageObserver(context.Background())(payload.Span{Stage: "fetch_inputs", Status: "cancelled"})
	got := e.stageSpans
	if len(got) != 2 || got[0].Status != "timeout" || got[1].Status != "cancelled" {
		t.Fatalf("stage spans = %+v", got)
	}
}
