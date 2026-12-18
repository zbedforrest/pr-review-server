package service

import (
	"bytes"
	"context"
	"io"
	"strings"
	"testing"
	"time"

	"pr-review-server/github"
	"pr-review-server/pkg/reviewer/payload"
)

func TestStreamSpans_Claude(t *testing.T) {
	cases := []struct {
		name           string
		stream         string
		wantTurns      int
		wantTools      int
		wantSubAgent   bool
		wantIn         int64
		wantCached     int64
		wantOut        int64
		wantReasoning  int64
		wantToolCalls  int
		wantResultCost float64
		wantResultReas int64
	}{
		{
			name: "multi turn with tools subagent and deduped message chunks",
			stream: strings.Join([]string{
				`{"type":"system","subtype":"init","timestamp":"2026-12-17T10:00:00Z","model":"claude-fable-5-1"}`,
				`{"type":"system","subtype":"thinking_tokens","timestamp":"2026-12-17T10:00:01Z","estimated_tokens_delta":40}`,
				`{"type":"assistant","timestamp":"2026-12-17T10:00:02Z","message":{"id":"msg_1","model":"claude-fable-5-1","usage":{"input_tokens":100,"cache_read_input_tokens":200,"cache_creation_input_tokens":50,"output_tokens":30},"content":[{"type":"thinking","thinking":"check acme/example"}]}}`,
				`{"type":"assistant","timestamp":"2026-12-17T10:00:03Z","message":{"id":"msg_1","model":"claude-fable-5-1","usage":{"input_tokens":100,"cache_read_input_tokens":200,"cache_creation_input_tokens":50,"output_tokens":60},"content":[{"type":"tool_use","id":"tu_1","name":"Read","input":{"file_path":"acme/example/main.go"}}]}}`,
				`{"type":"user","timestamp":"2026-12-17T10:00:04Z","message":{"content":[{"type":"tool_result","tool_use_id":"tu_1","content":"package main\nfunc f() {}\n"}]}}`,
				`{"type":"assistant","timestamp":"2026-12-17T10:00:05Z","message":{"id":"msg_2","model":"claude-fable-5-1","usage":{"input_tokens":120,"cache_read_input_tokens":300,"output_tokens":40},"content":[{"type":"tool_use","id":"tu_2","name":"Agent","input":{"description":"inspect callers in acme/example"}}]}}`,
				`{"type":"assistant","timestamp":"2026-12-17T10:00:06Z","parent_tool_use_id":"tu_2","message":{"id":"msg_sub1","model":"claude-fable-5-1","usage":{"input_tokens":50,"cache_read_input_tokens":10,"output_tokens":20},"content":[{"type":"tool_use","id":"tu_sub1","name":"Grep","input":{"pattern":"Handle"}}]}}`,
				`{"type":"user","timestamp":"2026-12-17T10:00:07Z","parent_tool_use_id":"tu_2","message":{"content":[{"type":"tool_result","tool_use_id":"tu_sub1","content":"main.go:10:func Handle()"}]}}`,
				`{"type":"user","timestamp":"2026-12-17T10:00:08Z","message":{"content":[{"type":"tool_result","tool_use_id":"tu_2","content":"done"}]}}`,
				`{"type":"assistant","timestamp":"2026-12-17T10:00:09Z","message":{"id":"msg_3","model":"claude-fable-5-1","usage":{"input_tokens":80,"cache_read_input_tokens":400,"output_tokens":50},"content":[{"type":"text","text":"[]"}]}}`,
				`{"type":"result","subtype":"success","timestamp":"2026-12-17T10:00:10Z","result":"[]","total_cost_usd":0.042,"usage":{"input_tokens":350,"cache_read_input_tokens":910,"cache_creation_input_tokens":50,"output_tokens":170},"modelUsage":{"claude-fable-5-1":{"thinkingTokens":75}}}`,
			}, "\n") + "\n",
			wantTurns:      3,
			wantTools:      2,
			wantSubAgent:   true,
			wantIn:         1250,
			wantCached:     900,
			wantOut:        150,
			wantReasoning:  40,
			wantToolCalls:  2,
			wantResultCost: 0.042,
			wantResultReas: 75,
		},
		{
			name: "tool error and unclosed tool",
			stream: strings.Join([]string{
				`{"type":"assistant","timestamp":"2026-12-17T10:00:01Z","message":{"id":"msg_1","model":"claude-fable-5-1","usage":{"input_tokens":50,"output_tokens":10},"content":[{"type":"tool_use","id":"tu_err","name":"Bash","input":{"command":"git status"}},{"type":"tool_use","id":"tu_open","name":"Read","input":{"file_path":"README.md"}}]}}`,
				`{"type":"user","timestamp":"2026-12-17T10:00:02Z","message":{"content":[{"type":"tool_result","tool_use_id":"tu_err","is_error":true,"content":"denied"}]}}`,
				`{"type":"result","subtype":"error_during_execution","is_error":true,"timestamp":"2026-12-17T10:00:03Z","result":"aborted"}`,
			}, "\n") + "\n",
			wantTurns:     1,
			wantTools:     2,
			wantIn:        50,
			wantOut:       10,
			wantToolCalls: 0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			proc := &fakeProcess{stdout: bytes.NewBufferString(tc.stream), stderr: &bytes.Buffer{}, killCh: make(chan struct{})}
			var logBuf bytes.Buffer
			rec := newTurnRecorder(time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC), "")
			res, err := parseAgentStreamWithRecorder(proc, &logBuf, 20, rec)
			if err != nil {
				t.Fatalf("parseAgentStreamWithRecorder: %v", err)
			}
			var turns, tools, toolCalls int
			var inTok, cachedTok, outTok, reasTok int64
			sawSubAgent := false
			byID := map[string]payload.Span{}
			for _, sp := range res.spans {
				byID[sp.ID] = sp
				switch sp.Kind {
				case "turn":
					turns++
					inTok += sp.InputTokens
					cachedTok += sp.CacheReadInputTokens
					outTok += sp.OutputTokens
					reasTok += sp.ReasoningOutputTokens
				case "tool":
					tools++
					if sp.ToolName == "" {
						t.Errorf("tool span %s missing tool_name", sp.ID)
					}
					toolCalls += sp.ToolCalls
				case "subagent_turn":
					if sp.InputTokens != 0 || sp.CacheReadInputTokens != 0 || sp.OutputTokens != 0 || sp.ReasoningOutputTokens != 0 {
						t.Errorf("subagent_turn %s must not carry token usage: %+v", sp.ID, sp)
					}
					if sp.ResponseModel == "" || sp.Start.IsZero() || sp.End.IsZero() {
						t.Errorf("subagent_turn %s should retain model and timing: %+v", sp.ID, sp)
					}
				case "subagent_tool":
					if sp.ToolName == "" || sp.ToolCalls != 0 {
						t.Errorf("subagent_tool %s unexpected tool_name=%q tool_calls=%d", sp.ID, sp.ToolName, sp.ToolCalls)
					}
				default:
					t.Errorf("unexpected sub-span kind %q", sp.Kind)
				}
			}
			for _, sp := range res.spans {
				if sp.Kind == "subagent_turn" && strings.HasPrefix(sp.ParentID, "tool-") {
					if _, ok := byID[sp.ParentID]; ok {
						sawSubAgent = true
					}
				}
			}
			if turns != tc.wantTurns || tools != tc.wantTools {
				t.Fatalf("turns=%d tools=%d want turns=%d tools=%d", turns, tools, tc.wantTurns, tc.wantTools)
			}
			if sawSubAgent != tc.wantSubAgent {
				t.Errorf("sawSubAgent=%v want %v", sawSubAgent, tc.wantSubAgent)
			}
			if inTok != tc.wantIn || cachedTok != tc.wantCached || outTok != tc.wantOut || reasTok != tc.wantReasoning {
				t.Errorf("tokens in=%d cached=%d out=%d reasoning=%d want %d/%d/%d/%d",
					inTok, cachedTok, outTok, reasTok, tc.wantIn, tc.wantCached, tc.wantOut, tc.wantReasoning)
			}
			if toolCalls != tc.wantToolCalls {
				t.Errorf("toolCalls=%d want %d", toolCalls, tc.wantToolCalls)
			}
			if res.costUSD != tc.wantResultCost {
				t.Errorf("costUSD=%v want %v", res.costUSD, tc.wantResultCost)
			}
			if res.reasoningOutputTokens != tc.wantResultReas {
				t.Errorf("reasoningOutputTokens=%d want %d", res.reasoningOutputTokens, tc.wantResultReas)
			}
		})
	}
}

func TestStreamSpans_Codex(t *testing.T) {
	longCmd := "rg --line-number " + strings.Repeat("a", 250)
	cases := []struct {
		name           string
		stream         string
		wantTurns      int
		wantTools      int
		wantToolCalls  int
		wantIn         int64
		wantCached     int64
		wantOut        int64
		wantReasoning  int64
		wantMaxCmdLen  int
		wantOutBytes   int
		wantToolStatus string
	}{
		{
			name: "command and mcp tool with usage",
			stream: strings.Join([]string{
				`{"type":"thread.started","thread_id":"th_acme_1"}`,
				`{"type":"turn.started"}`,
				`{"type":"item.started","item":{"id":"it_1","type":"command_execution","command":"` + longCmd + `"}}`,
				`{"type":"item.completed","item":{"id":"it_1","type":"command_execution","command":"` + longCmd + `","status":"completed","exit_code":0,"aggregated_output":"acme/example/app.go:42:return nil\n"}}`,
				`{"type":"item.started","item":{"id":"it_2","type":"mcp_tool_call","tool":"read_symbol","query":"acme/example"}}`,
				`{"type":"item.completed","item":{"id":"it_2","type":"mcp_tool_call","tool":"read_symbol","status":"completed","aggregated_output":"ok"}}`,
				`{"type":"item.completed","item":{"id":"it_3","type":"agent_message","text":"[]"}}`,
				`{"type":"turn.completed","usage":{"input_tokens":1200,"cached_input_tokens":800,"output_tokens":150,"reasoning_output_tokens":60}}`,
			}, "\n") + "\n",
			wantTurns:      3,
			wantTools:      2,
			wantToolCalls:  2,
			wantIn:         1200,
			wantCached:     800,
			wantOut:        150,
			wantReasoning:  60,
			wantMaxCmdLen:  maxSpanCommandChars,
			wantOutBytes:   len("acme/example/app.go:42:return nil\n"),
			wantToolStatus: "completed",
		},
		{
			name: "sandbox refusal and missing item.started",
			stream: strings.Join([]string{
				`{"type":"turn.started"}`,
				`{"type":"item.completed","item":{"id":"it_bwrap","type":"command_execution","command":"cat /etc/shadow","status":"completed","exit_code":1,"aggregated_output":"bwrap: execvp failed"}}`,
				`{"type":"turn.failed","error":{"message":"aborted"}}`,
			}, "\n") + "\n",
			wantTurns:      1,
			wantTools:      1,
			wantToolCalls:  0,
			wantOutBytes:   len("bwrap: execvp failed"),
			wantToolStatus: "failed",
		},
		{
			name: "non-success item status is preserved",
			stream: strings.Join([]string{
				`{"type":"turn.started"}`,
				`{"type":"item.completed","item":{"id":"it_declined","type":"command_execution","command":"rm -rf acme/example","status":"declined","exit_code":1,"aggregated_output":"refused"}}`,
			}, "\n") + "\n",
			wantTurns:      1,
			wantTools:      1,
			wantToolCalls:  0,
			wantOutBytes:   len("refused"),
			wantToolStatus: "declined",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			proc := &fakeProcess{stdout: bytes.NewBufferString(tc.stream), stderr: &bytes.Buffer{}, killCh: make(chan struct{})}
			var logBuf bytes.Buffer
			rec := newTurnRecorder(time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC), "")
			res, err := parseCodexStreamModelWithRecorder(proc, &logBuf, 20, "", "", rec)
			if err != nil {
				t.Fatalf("parseCodexStreamModelWithRecorder: %v", err)
			}
			var turns, tools, toolCalls int
			firstToolOut := -1
			firstToolStatus := ""
			for _, sp := range res.spans {
				switch sp.Kind {
				case "turn":
					turns++
				case "tool":
					tools++
					if firstToolOut == -1 {
						firstToolOut = sp.OutputBytes
						firstToolStatus = sp.Status
					}
					if tc.wantMaxCmdLen > 0 && len([]rune(sp.Command)) > tc.wantMaxCmdLen {
						t.Errorf("command len %d exceeded cap %d", len([]rune(sp.Command)), tc.wantMaxCmdLen)
					}
				default:
					t.Errorf("unexpected sub-span kind %q", sp.Kind)
				}
				toolCalls += sp.ToolCalls
			}
			if turns != tc.wantTurns || tools != tc.wantTools {
				t.Fatalf("turns=%d tools=%d want turns=%d tools=%d", turns, tools, tc.wantTurns, tc.wantTools)
			}
			if toolCalls != tc.wantToolCalls {
				t.Errorf("toolCalls=%d want %d", toolCalls, tc.wantToolCalls)
			}
			if res.inputTokens != tc.wantIn || res.cachedInputTokens != tc.wantCached || res.outputTokens != tc.wantOut || res.reasoningOutputTokens != tc.wantReasoning {
				t.Errorf("usage in=%d cached=%d out=%d reasoning=%d want %d/%d/%d/%d",
					res.inputTokens, res.cachedInputTokens, res.outputTokens, res.reasoningOutputTokens,
					tc.wantIn, tc.wantCached, tc.wantOut, tc.wantReasoning)
			}
			if firstToolOut != tc.wantOutBytes {
				t.Errorf("first tool output_bytes=%d want %d", firstToolOut, tc.wantOutBytes)
			}
			if firstToolStatus != tc.wantToolStatus {
				t.Errorf("first tool status=%q want %q", firstToolStatus, tc.wantToolStatus)
			}
		})
	}
}

func TestStreamSpans_BoundedCapAndOffSwitch(t *testing.T) {
	rec := newTurnRecorder(time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC), "")
	base := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	for i := range maxAgentSubSpans + 50 {
		rec.ObserveClaude(map[string]any{
			"type":      "assistant",
			"timestamp": base.Add(time.Duration(i) * time.Millisecond).Format(time.RFC3339Nano),
			"message":   map[string]any{"model": "claude-fable-5-1", "content": []any{}},
		}, base)
	}
	spans := rec.Finish(base)
	if len(spans) != maxAgentSubSpans {
		t.Fatalf("len(spans)=%d want cap %d", len(spans), maxAgentSubSpans)
	}

	proc := &fakeProcess{
		stdout: bytes.NewBufferString(`{"type":"assistant","message":{"model":"claude-fable-5-1","content":[]}}` + "\n" + `{"type":"result","result":"[]"}` + "\n"),
		stderr: &bytes.Buffer{},
		killCh: make(chan struct{}),
	}
	res, err := parseAgentStream(proc, &bytes.Buffer{}, 5)
	if err != nil {
		t.Fatalf("parseAgentStream: %v", err)
	}
	if len(res.spans) != 0 {
		t.Fatalf("expected nil/empty spans when recorder is off, got %d", len(res.spans))
	}
}

func TestRecordSpansDoesNotAlterAgentArgs(t *testing.T) {
	for _, cfg := range []AgentConfig{
		{Backend: AgentBackendClaude, Model: "claude-fable-5-1", Effort: "medium"},
		{Backend: AgentBackendOpenRouter, Model: "openai/gpt-5.6-sol", Effort: "high", OpenRouterAPIKey: "sk-or-test"},
	} {
		offCfg := cfg
		offCfg.RecordSpans = false
		onCfg := cfg
		onCfg.RecordSpans = true
		rtOff, err := resolveAgentRuntime(offCfg)
		if err != nil {
			t.Fatalf("resolveAgentRuntime off: %v", err)
		}
		rtOn, err := resolveAgentRuntime(onCfg)
		if err != nil {
			t.Fatalf("resolveAgentRuntime on: %v", err)
		}
		prompt := "Review acme/example PR #1"
		gotOff := strings.Join(rtOff.args(prompt), "\x00")
		gotOn := strings.Join(rtOn.args(prompt), "\x00")
		if gotOff != gotOn {
			t.Errorf("backend %s args changed when RecordSpans=true", cfg.Backend)
		}
	}
}

func TestStreamSpans_RedactsCredentialInCommand(t *testing.T) {
	const secret = "sk-acme-secret-token-9876543210"
	base := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)

	t.Run("claude redacts before truncation", func(t *testing.T) {
		rawCmd := strings.Repeat("x", 190) + " " + secret + " tail"
		stream := `{"type":"assistant","timestamp":"2026-12-17T10:00:01Z","message":{"id":"m1","model":"claude-fable-5-1","content":[{"type":"tool_use","id":"tu1","name":"Bash","input":{"command":"` + rawCmd + `"}}]}}` + "\n"
		proc := &fakeProcess{stdout: bytes.NewBufferString(stream), stderr: &bytes.Buffer{}, killCh: make(chan struct{})}
		res, err := parseAgentStreamWithRecorder(proc, &bytes.Buffer{}, 5, newTurnRecorder(base, secret))
		if err != nil {
			t.Fatalf("parseAgentStreamWithRecorder: %v", err)
		}
		var cmd string
		for _, sp := range res.spans {
			if sp.Kind == "tool" {
				cmd = sp.Command
			}
		}
		if strings.Contains(cmd, "sk-acme") {
			t.Fatalf("credential leaked in Claude tool command: %q", cmd)
		}
		if !strings.Contains(cmd, "***") {
			t.Fatalf("expected redaction marker in Claude tool command: %q", cmd)
		}
		if len([]rune(cmd)) > maxSpanCommandChars {
			t.Fatalf("command length %d exceeded cap %d", len([]rune(cmd)), maxSpanCommandChars)
		}
	})

	t.Run("codex redacts command", func(t *testing.T) {
		stream := `{"type":"turn.started"}` + "\n" +
			`{"type":"item.started","item":{"id":"it1","type":"command_execution","command":"curl -H 'Authorization: Bearer ` + secret + `' https://acme.example"}}` + "\n" +
			`{"type":"item.completed","item":{"id":"it1","type":"command_execution","command":"curl -H 'Authorization: Bearer ` + secret + `' https://acme.example","status":"completed","exit_code":0}}` + "\n"
		proc := &fakeProcess{stdout: bytes.NewBufferString(stream), stderr: &bytes.Buffer{}, killCh: make(chan struct{})}
		res, err := parseCodexStreamModelWithRecorder(proc, &bytes.Buffer{}, 5, "", "", newTurnRecorder(base, secret))
		if err != nil {
			t.Fatalf("parseCodexStreamModelWithRecorder: %v", err)
		}
		var cmd string
		for _, sp := range res.spans {
			if sp.Kind == "tool" {
				cmd = sp.Command
			}
		}
		if strings.Contains(cmd, secret) {
			t.Fatalf("credential leaked in Codex tool command: %q", cmd)
		}
		if !strings.Contains(cmd, "Bearer ***") {
			t.Fatalf("expected redacted token in Codex tool command: %q", cmd)
		}
	})

	t.Run("empty credential is a no-op", func(t *testing.T) {
		rawCmd := "git diff acme/example"
		rec := newTurnRecorder(base, "")
		rec.ObserveClaude(map[string]any{
			"type": "assistant",
			"message": map[string]any{
				"id":      "m1",
				"content": []any{map[string]any{"type": "tool_use", "id": "tu1", "name": "Bash", "input": map[string]any{"command": rawCmd}}},
			},
		}, base)
		spans := rec.Finish(base)
		var cmd string
		for _, sp := range spans {
			if sp.Kind == "tool" {
				cmd = sp.Command
			}
		}
		if cmd != rawCmd {
			t.Fatalf("command=%q want %q", cmd, rawCmd)
		}
	})
}

func TestStreamSpans_ClaudeInitSetsFirstTurnStart(t *testing.T) {
	spawnAt := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	initAt := time.Date(2026, 12, 17, 10, 0, 5, 0, time.UTC)
	turnEnd := time.Date(2026, 12, 17, 10, 0, 7, 0, time.UTC)

	stream := strings.Join([]string{
		`{"type":"system","subtype":"init","timestamp":"` + initAt.Format(time.RFC3339Nano) + `","model":"claude-fable-5-1"}`,
		`{"type":"assistant","timestamp":"` + turnEnd.Format(time.RFC3339Nano) + `","message":{"id":"m1","model":"claude-fable-5-1","usage":{"input_tokens":100,"output_tokens":20},"content":[{"type":"text","text":"[]"}]}}`,
		`{"type":"result","subtype":"success","timestamp":"` + turnEnd.Format(time.RFC3339Nano) + `","result":"[]"}`,
	}, "\n") + "\n"

	proc := &fakeProcess{stdout: bytes.NewBufferString(stream), stderr: &bytes.Buffer{}, killCh: make(chan struct{})}
	res, err := parseAgentStreamWithRecorder(proc, &bytes.Buffer{}, 5, newTurnRecorder(spawnAt, ""))
	if err != nil {
		t.Fatalf("parseAgentStreamWithRecorder: %v", err)
	}
	if len(res.spans) != 1 {
		t.Fatalf("len(spans)=%d want 1", len(res.spans))
	}
	if !res.spans[0].Start.Equal(initAt) {
		t.Errorf("first turn start=%s want init time %s", res.spans[0].Start, initAt)
	}
	if !res.spans[0].End.Equal(turnEnd) {
		t.Errorf("first turn end=%s want %s", res.spans[0].End, turnEnd)
	}
}

func assertSpanContainment(t *testing.T, spans []payload.Span) {
	t.Helper()
	byID := make(map[string]payload.Span, len(spans))
	for _, sp := range spans {
		byID[sp.ID] = sp
	}
	checked := 0
	for _, child := range spans {
		if child.ParentID == "" {
			continue
		}
		parent, ok := byID[child.ParentID]
		if !ok {
			continue
		}
		checked++
		if parent.Start.After(child.Start) {
			t.Errorf("span %s start %s precedes parent %s start %s", child.ID, child.Start, parent.ID, parent.Start)
		}
		if child.End.After(parent.End) {
			t.Errorf("span %s end %s exceeds parent %s end %s", child.ID, child.End, parent.ID, parent.End)
		}
	}
	if checked == 0 {
		t.Fatal("expected at least one child span with a parent in the recorder")
	}
}

func TestStreamSpans_Containment(t *testing.T) {
	t0 := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)

	t.Run("claude nested tools subagent and unclosed tool", func(t *testing.T) {
		rec := newTurnRecorder(t0, "")
		rec.ObserveClaude(map[string]any{
			"type": "system", "subtype": "init", "timestamp": t0.Add(time.Second).Format(time.RFC3339Nano),
		}, t0.Add(time.Second))
		rec.ObserveClaude(map[string]any{
			"type": "assistant", "timestamp": t0.Add(3 * time.Second).Format(time.RFC3339Nano),
			"message": map[string]any{
				"id": "m1", "model": "claude-fable-5-1",
				"usage": map[string]any{"input_tokens": 100, "output_tokens": 20},
				"content": []any{
					map[string]any{"type": "tool_use", "id": "tu_agent", "name": "Agent", "input": map[string]any{"description": "check acme/example"}},
				},
			},
		}, t0.Add(3*time.Second))
		rec.ObserveClaude(map[string]any{
			"type": "assistant", "parent_tool_use_id": "tu_agent",
			"timestamp": t0.Add(4 * time.Second).Format(time.RFC3339Nano),
			"message": map[string]any{
				"id": "m_sub", "model": "claude-fable-5-1",
				"content": []any{
					map[string]any{"type": "tool_use", "id": "tu_grep", "name": "Grep", "input": map[string]any{"pattern": "Run"}},
				},
			},
		}, t0.Add(4*time.Second))
		rec.ObserveClaude(map[string]any{
			"type": "user", "parent_tool_use_id": "tu_agent",
			"timestamp": t0.Add(6 * time.Second).Format(time.RFC3339Nano),
			"message": map[string]any{
				"content": []any{
					map[string]any{"type": "tool_result", "tool_use_id": "tu_grep", "content": "acme/example/app.go:1"},
				},
			},
		}, t0.Add(6*time.Second))
		rec.ObserveClaude(map[string]any{
			"type": "user", "timestamp": t0.Add(8 * time.Second).Format(time.RFC3339Nano),
			"message": map[string]any{
				"content": []any{
					map[string]any{"type": "tool_result", "tool_use_id": "tu_agent", "content": "done"},
				},
			},
		}, t0.Add(8*time.Second))
		rec.ObserveClaude(map[string]any{
			"type": "assistant", "timestamp": t0.Add(9 * time.Second).Format(time.RFC3339Nano),
			"message": map[string]any{
				"id": "m2", "model": "claude-fable-5-1",
				"content": []any{
					map[string]any{"type": "tool_use", "id": "tu_dangling", "name": "Read", "input": map[string]any{"file_path": "acme/example/app.go"}},
				},
			},
		}, t0.Add(9*time.Second))

		spans := rec.Finish(t0.Add(12 * time.Second))
		assertSpanContainment(t, spans)

		byID := map[string]payload.Span{}
		for _, sp := range spans {
			byID[sp.ID] = sp
		}
		if !byID["turn-1"].End.Equal(t0.Add(8 * time.Second)) {
			t.Errorf("turn-1 end=%s want %s", byID["turn-1"].End, t0.Add(8*time.Second))
		}
		if !byID["turn-2"].End.Equal(t0.Add(6 * time.Second)) {
			t.Errorf("subagent turn-2 end=%s want %s", byID["turn-2"].End, t0.Add(6*time.Second))
		}
		if !byID["turn-3"].End.Equal(t0.Add(12 * time.Second)) {
			t.Errorf("turn-3 end=%s want Finish time %s", byID["turn-3"].End, t0.Add(12*time.Second))
		}
	})

	t.Run("codex tools and unclosed tool", func(t *testing.T) {
		rec := newTurnRecorder(t0, "")
		rec.ObserveCodex(map[string]any{"type": "turn.started"}, t0.Add(time.Second))
		rec.ObserveCodex(map[string]any{
			"type": "item.started",
			"item": map[string]any{"id": "it1", "type": "command_execution", "command": "git diff acme/example"},
		}, t0.Add(3*time.Second))
		rec.ObserveCodex(map[string]any{
			"type": "item.completed",
			"item": map[string]any{"id": "it1", "type": "command_execution", "command": "git diff acme/example", "status": "completed", "exit_code": float64(0)},
		}, t0.Add(7*time.Second))
		rec.ObserveCodex(map[string]any{
			"type": "item.started",
			"item": map[string]any{"id": "it2", "type": "command_execution", "command": "rg foo acme/example"},
		}, t0.Add(9*time.Second))

		spans := rec.Finish(t0.Add(15 * time.Second))
		assertSpanContainment(t, spans)

		byID := map[string]payload.Span{}
		for _, sp := range spans {
			byID[sp.ID] = sp
		}
		if !byID["turn-1"].End.Equal(t0.Add(7 * time.Second)) {
			t.Errorf("turn-1 end=%s want %s", byID["turn-1"].End, t0.Add(7*time.Second))
		}
		if !byID["turn-2"].End.Equal(t0.Add(15 * time.Second)) {
			t.Errorf("turn-2 end=%s want Finish time %s", byID["turn-2"].End, t0.Add(15*time.Second))
		}
	})

	t.Run("codex turn.started clears parent for item.completed without item.started", func(t *testing.T) {
		rec := newTurnRecorder(t0, "")
		rec.ObserveCodex(map[string]any{"type": "turn.started"}, t0.Add(time.Second))
		rec.ObserveCodex(map[string]any{
			"type": "item.started",
			"item": map[string]any{"id": "it1", "type": "command_execution", "command": "git status"},
		}, t0.Add(2*time.Second))
		rec.ObserveCodex(map[string]any{
			"type": "item.completed",
			"item": map[string]any{"id": "it1", "type": "command_execution", "command": "git status", "status": "completed", "exit_code": float64(0)},
		}, t0.Add(3*time.Second))
		rec.ObserveCodex(map[string]any{"type": "turn.started"}, t0.Add(4*time.Second))
		rec.ObserveCodex(map[string]any{
			"type": "item.completed",
			"item": map[string]any{"id": "it2", "type": "command_execution", "command": "git diff acme/example", "status": "completed", "exit_code": float64(0)},
		}, t0.Add(6*time.Second))

		spans := rec.Finish(t0.Add(7 * time.Second))
		assertSpanContainment(t, spans)

		byID := map[string]payload.Span{}
		for _, sp := range spans {
			byID[sp.ID] = sp
		}
		if byID["tool-1"].ParentID != "turn-1" {
			t.Errorf("tool-1 parent=%q want turn-1", byID["tool-1"].ParentID)
		}
		if byID["tool-2"].ParentID != "turn-2" {
			t.Errorf("tool-2 parent=%q want fresh turn-2", byID["tool-2"].ParentID)
		}
		if !byID["turn-2"].Start.Equal(t0.Add(4*time.Second)) || !byID["turn-2"].End.Equal(t0.Add(6*time.Second)) {
			t.Errorf("turn-2 bounds=[%s, %s] want [%s, %s]", byID["turn-2"].Start, byID["turn-2"].End, t0.Add(4*time.Second), t0.Add(6*time.Second))
		}
	})
}

func TestStreamSpans_KilledClaudeRollsUpTurnTokensOnlyWhenSpansOn(t *testing.T) {
	stream := strings.Join([]string{
		`{"type":"system","subtype":"init","timestamp":"2026-12-17T10:00:00Z","model":"claude-fable-5-1"}`,
		`{"type":"system","subtype":"thinking_tokens","timestamp":"2026-12-17T10:00:01Z","estimated_tokens_delta":35}`,
		`{"type":"assistant","timestamp":"2026-12-17T10:00:02Z","message":{"id":"msg_1","model":"claude-fable-5-1","usage":{"input_tokens":100,"cache_read_input_tokens":200,"cache_creation_input_tokens":50,"output_tokens":40},"content":[{"type":"tool_use","id":"tu_1","name":"Read","input":{"file_path":"acme/example/main.go"}}]}}`,
	}, "\n") + "\n"

	procOff := &fakeProcess{stdout: bytes.NewBufferString(stream), stderr: &bytes.Buffer{}, killCh: make(chan struct{})}
	resOff, err := parseAgentStream(procOff, &bytes.Buffer{}, 20)
	if err != nil {
		t.Fatalf("parseAgentStream off: %v", err)
	}
	if resOff.inputTokens != 0 || resOff.outputTokens != 0 || len(resOff.spans) != 0 {
		t.Fatalf("expected zero rolled-up tokens and no spans when off, got in=%d out=%d spans=%d", resOff.inputTokens, resOff.outputTokens, len(resOff.spans))
	}

	procOn := &fakeProcess{stdout: bytes.NewBufferString(stream), stderr: &bytes.Buffer{}, killCh: make(chan struct{})}
	resOn, err := parseAgentStreamWithRecorder(procOn, &bytes.Buffer{}, 20, newTurnRecorder(time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC), ""))
	if err != nil {
		t.Fatalf("parseAgentStreamWithRecorder on: %v", err)
	}
	if resOn.inputTokens != 350 || resOn.cachedInputTokens != 200 || resOn.outputTokens != 40 || resOn.reasoningOutputTokens != 35 {
		t.Fatalf("unexpected rolled-up tokens: in=%d cached=%d out=%d reasoning=%d", resOn.inputTokens, resOn.cachedInputTokens, resOn.outputTokens, resOn.reasoningOutputTokens)
	}
	if len(resOn.spans) != 2 || resOn.spans[1].Status != "incomplete" {
		t.Fatalf("expected turn + incomplete tool span, got %+v", resOn.spans)
	}
}

type stageSpanStubGitHub struct{}

func (stageSpanStubGitHub) GetReviewPR(string, string, string, int) (github.PR, error) {
	var pr github.PR
	pr.Number = 7
	pr.Title = "Fix acme/example handler"
	pr.Head.SHA = "abc1234567890"
	pr.Base.Ref = "main"
	return pr, nil
}
func (stageSpanStubGitHub) GetPRDiff(string, string, string, int) (string, error) {
	return "diff --git a/main.go b/main.go\n@@ -1,1 +1,2 @@\n package main\n+// ok\n", nil
}
func (stageSpanStubGitHub) GetPRFiles(string, string, string, int) ([]github.PRFile, error) {
	return nil, nil
}
func (stageSpanStubGitHub) GetFileContent(string, string, string, string, string) (string, error) {
	return "", nil
}
func (stageSpanStubGitHub) PostLineComment(string, string, string, int, string, string, string, int) error {
	return nil
}
func (stageSpanStubGitHub) PostPRComment(string, string, string, int, string) error { return nil }
func (stageSpanStubGitHub) GetPRComments(string, string, string, int) ([]github.PRComment, error) {
	return nil, nil
}
func (stageSpanStubGitHub) GetCurrentUser(string) (github.User, error) {
	return github.User{Login: "bot"}, nil
}

type recordingLLMStub struct {
	prompts  []string
	response string
}

func (r *recordingLLMStub) GetReview(prompt string) (string, int32, int32, int32, error) {
	r.prompts = append(r.prompts, prompt)
	return r.response, 10, 5, 15, nil
}

func (r *recordingLLMStub) GetReviewStream(prompt string, _ io.Writer) (string, int32, int32, int32, error) {
	return r.GetReview(prompt)
}

func (r *recordingLLMStub) ValidateAPIKey() error { return nil }

func TestPerformReviewFetchInputsStageObserverAndPromptIdentical(t *testing.T) {
	smartOff := &recordingLLMStub{response: `[]`}
	fastOff := &recordingLLMStub{response: `{}`}
	svcOff := NewService(stageSpanStubGitHub{}, smartOff, fastOff)
	_, err := svcOff.PerformReviewWithContext(context.Background(), PerformReviewConfig{
		Owner: "acme", RepoName: "example", PRNumber: 7, NRequests: 1,
	})
	if err != nil {
		t.Fatalf("PerformReviewWithContext off: %v", err)
	}

	var recorded []payload.Span
	smartOn := &recordingLLMStub{response: `[]`}
	fastOn := &recordingLLMStub{response: `{}`}
	svcOn := NewService(stageSpanStubGitHub{}, smartOn, fastOn)
	_, err = svcOn.PerformReviewWithContext(context.Background(), PerformReviewConfig{
		Owner: "acme", RepoName: "example", PRNumber: 7, NRequests: 1,
		StageObserver: func(sp payload.Span) { recorded = append(recorded, sp) },
	})
	if err != nil {
		t.Fatalf("PerformReviewWithContext on: %v", err)
	}

	if len(smartOff.prompts) != 1 || len(smartOn.prompts) != 1 || smartOff.prompts[0] != smartOn.prompts[0] {
		t.Fatalf("first-pass prompt changed when StageObserver was enabled")
	}
	if len(recorded) != 1 || recorded[0].Stage != "fetch_inputs" || recorded[0].Status != "completed" || recorded[0].Start.IsZero() || recorded[0].End.IsZero() {
		t.Fatalf("unexpected recorded stage spans: %+v", recorded)
	}

	var fetchRecorded []payload.Span
	inputs, err := svcOn.FetchPRInputs(context.Background(), PerformReviewConfig{
		Owner: "acme", RepoName: "example", PRNumber: 7, SkipFileContext: true,
		StageObserver: func(sp payload.Span) { fetchRecorded = append(fetchRecorded, sp) },
	})
	if err != nil || inputs == nil {
		t.Fatalf("FetchPRInputs on: inputs=%v err=%v", inputs, err)
	}
	if len(fetchRecorded) != 1 || fetchRecorded[0].Stage != "fetch_inputs" || fetchRecorded[0].Status != "completed" || fetchRecorded[0].Start.IsZero() || fetchRecorded[0].End.IsZero() {
		t.Fatalf("unexpected FetchPRInputs stage spans: %+v", fetchRecorded)
	}
}
