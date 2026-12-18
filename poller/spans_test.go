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
	"pr-review-server/pkg/reviewer/html"
	"pr-review-server/pkg/reviewer/payload"
	"pr-review-server/pkg/reviewer/service"
	"pr-review-server/pkg/reviewer/types"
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

	verifyCfg := p.verifyAgentConfigForRun(context.Background(), t.TempDir(), job.RunID, exec.ExecutionAttempt)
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
