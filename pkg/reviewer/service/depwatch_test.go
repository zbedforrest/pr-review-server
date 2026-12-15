package service

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"pr-review-server/pkg/depwatch"
	"pr-review-server/pkg/depwatch/depwatchtest"
)

func TestAgentErrorCode(t *testing.T) {
	for want, err := range map[string]error{
		"":                   nil,
		"deadline_exceeded":  fmt.Errorf("agent: %w (8m0s)", ErrAgentWallClockTimeout),
		"context_canceled":   fmt.Errorf("agent: %w", context.Canceled),
		"clone_timeout":      fmt.Errorf("agent: %w: prep budget exhausted", ErrCloneTimeout),
		"clone_failed":       fmt.Errorf("agent: %w: exit status 128", ErrCloneFailed),
		"agent_failed":       errors.New("agent: lite run executed no tool, so it read nothing beyond the prompt"),
		"provider_error":     errors.New("agent: CLI reported error in stream: 429 rate limited"),
		"process_exit_error": errors.New("agent: codex exited with error: exit status 1"),
		"max_turns_exceeded": errors.New("agent: max-turns reached"),
	} {
		if got := AgentErrorCode(err); got != want {
			t.Errorf("AgentErrorCode(%v) = %q, want %q", err, got, want)
		}
	}
}

func TestAgentRunsAreCountedUnderClaudeCLIAndTheirFetchUnderGitClone(t *testing.T) {
	w := depwatchtest.Install(t)
	if _, err, _ := runReply(t, `{"decision":"abstain","reply":""}`); err != nil {
		t.Fatal(err)
	}

	bare, sha := setupLocalBareRepo(t)
	cloneRoot := t.TempDir()
	seedAgentCache(t, cloneRoot, "acme", "example", bare)
	turn := `{"type":"assistant","message":{"model":"claude-fable-5-1","content":[{"type":"text","text":"looking"}]}}` + "\n"
	spawner := &fakeSpawner{proc: &fakeProcess{stdout: bytes.NewBufferString(strings.Repeat(turn, 3)), stderr: &bytes.Buffer{}, killCh: make(chan struct{})}}
	cfg := AgentConfig{CloneRootDir: cloneRoot, LogsDir: t.TempDir(), WallClock: time.Minute, MaxTurns: 2, Model: "claude-fable-5-1"}
	if _, err := RunAgentReply(context.Background(), cfg, spawner, replyInput(sha)); err == nil {
		t.Fatal("a run past its turn budget succeeded")
	}

	if s := depwatchtest.Stats(w, depwatch.ClaudeCLI); s.Calls != 2 || s.Failures != 1 || depwatchtest.Codes(w, depwatch.ClaudeCLI) != "max_turns_exceeded 1" {
		t.Fatalf("claude_cli = %+v", s)
	}
	if s := depwatchtest.Stats(w, depwatch.GitClone); s.Calls < 2 || s.Failures != 0 {
		t.Fatalf("git_clone = %+v", s)
	}
}

func TestRecordAgentCallLeavesOpenRouterRunsToTheirCallerAndSkipsOurOwnCancel(t *testing.T) {
	w := depwatchtest.Install(t)
	failed := errors.New("agent: codex exited with error: exit status 1")
	var none error
	recordAgentCall(AgentBackendOpenRouter, "", "review", time.Now(), &failed, context.Background())
	recordAgentCall(AgentBackendOpenRouter, depwatch.OpenRouterVerify, "verify", time.Now(), &failed, context.Background())
	recordAgentCall(AgentBackendClaude, "", "review", time.Now(), &none, context.Background())
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	recordAgentCall(AgentBackendClaude, "", "review", time.Now(), &failed, cancelled)

	if s := depwatchtest.Stats(w, depwatch.ClaudeCLI); s.Calls != 1 || s.Failures != 0 {
		t.Fatalf("claude_cli = %+v", s)
	}
	if s := depwatchtest.Stats(w, depwatch.OpenRouterVerify); s.Calls != 1 || depwatchtest.Codes(w, depwatch.OpenRouterVerify) != "process_exit_error 1" {
		t.Fatalf("openrouter_verify = %+v", s)
	}
	if len(w.Snapshot(time.Hour)) != 2 {
		t.Fatalf("snapshot = %+v", w.Snapshot(time.Hour))
	}
}

func TestRecordCheckoutSplitsTimeoutFromFailure(t *testing.T) {
	w := depwatchtest.Install(t)
	expired, cancel := context.WithTimeout(context.Background(), 0)
	defer cancel()
	cancelled, stop := context.WithCancel(context.Background())
	stop()
	recordCheckout(context.Background(), "fetch", time.Now(), nil)
	recordCheckout(context.Background(), "fetch", time.Now(), errors.New("exit status 128"))
	recordCheckout(expired, "fetch", time.Now(), errors.New("signal: killed"))
	recordCheckout(cancelled, "fetch", time.Now(), errors.New("signal: killed"))
	if s := depwatchtest.Stats(w, depwatch.GitClone); s.Calls != 3 || depwatchtest.Codes(w, depwatch.GitClone) != "failed 1, timeout 1" {
		t.Fatalf("git_clone = %+v", s)
	}
}
