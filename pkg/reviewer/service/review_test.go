package service

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"pr-review-server/github"
	"pr-review-server/pkg/reviewer/types"
)

type cancelAfterSpawnSpawner struct {
	proc   *fakeProcess
	cancel context.CancelFunc
}

type staticProcessSpawner struct{ proc SpawnedProcess }

func (s *staticProcessSpawner) Spawn(context.Context, string, []string, string) (SpawnedProcess, error) {
	return s.proc, nil
}

type panicStdoutProcess struct{}

func (*panicStdoutProcess) Stdout() io.Reader { panic("stdout unavailable") }
func (*panicStdoutProcess) Stderr() io.Reader { return strings.NewReader("") }
func (*panicStdoutProcess) Wait() error       { return nil }
func (*panicStdoutProcess) Kill() error       { return nil }

func (s *cancelAfterSpawnSpawner) Spawn(context.Context, string, []string, string) (SpawnedProcess, error) {
	s.cancel()
	return s.proc, nil
}

// MockGithubClient is a mock implementation of the github.Client interface.
type MockGithubClient struct {
	PostPRCommentFunc      func(token, owner, repo string, prNumber int, body string) error
	PostLineCommentFunc    func(token, owner, repo string, prNumber int, commitSHA, body, path string, line int) error
	GetReviewPRFunc        func(token, owner, repo string, prNumber int) (github.PR, error)
	GetPRFilesFunc         func(token, owner, repo string, prNumber int) ([]github.PRFile, error)
	GetFileContentFunc     func(token, owner, repo, path, ref string) (string, error)
	GetPRDiffFunc          func(token, owner, repo string, prNumber int) (string, error)
	GetReleasesFunc        func(token, owner, repo string, nMonthsLookback int) ([]github.Release, error)
	FetchPRsFunc           func(token, owner, repo, state string, nMonthsLookback int) ([]github.PR, error)
	GetPRReviewsFunc       func(token, owner, repo string, prNumber int) ([]github.Review, error)
	GetPRApprovalsFunc     func(token, owner, repo string, prNumber int) (int, error)
	GetUserReviewStateFunc func(token, owner, repo string, prNumber int, username string) (string, error)
	GetPRCommentsFunc      func(token, owner, repo string, prNumber int) ([]github.PRComment, error)
	GetCurrentUserFunc     func(token string) (github.User, error)
}

func TestRunPromptsEmitsStartedAndTerminalEventsForDrawsAndRetries(t *testing.T) {
	var callsMu sync.Mutex
	calls := map[string]int{}
	mockSmartLLM := &MockLLMClient{
		GetReviewFunc: func(prompt string) (string, int32, int32, int32, error) {
			callsMu.Lock()
			calls[prompt]++
			call := calls[prompt]
			callsMu.Unlock()
			if prompt == "retry" && call == 1 {
				return "not json", 11, 7, 18, nil
			}
			return `[{"file_path":"main.go","line_number":1,"comment_body":"ok"}]`, 11, 7, 18, nil
		},
	}

	var eventsMu sync.Mutex
	var events []ProviderAttemptEvent
	observer := func(event ProviderAttemptEvent) error {
		eventsMu.Lock()
		events = append(events, event)
		eventsMu.Unlock()
		return errors.New("telemetry unavailable") // best-effort: review must continue
	}
	service := NewService(&MockGithubClient{}, mockSmartLLM, nil)
	result := service.runPrompts(context.Background(), PerformReviewConfig{AttemptObserver: observer}, []Prompt{
		{Name: "retry", Content: "retry"},
		{Name: "clean", Content: "clean"},
	}, service.parseAIResponse)

	assert.Equal(t, int64(2), result.SuccessCount)
	eventsMu.Lock()
	defer eventsMu.Unlock()
	assert.Len(t, events, 6, "three actual provider calls must each emit started + terminal")
	byKey := map[string][]ProviderAttemptEvent{}
	for _, event := range events {
		key := fmt.Sprintf("%d/%d", event.InvocationNumber, event.AttemptNumber)
		byKey[key] = append(byKey[key], event)
		assert.Equal(t, "first_pass", event.Stage)
		assert.Equal(t, "google", event.Provider)
		assert.Equal(t, "gemini_api", event.Backend)
	}
	assert.Len(t, byKey["1/1"], 2)
	assert.Len(t, byKey["1/2"], 2)
	assert.Len(t, byKey["2/1"], 2)
	for key, lifecycle := range byKey {
		assert.Equal(t, "started", lifecycle[0].Status, key)
		assert.NotNil(t, lifecycle[0].StartedAt, key)
		assert.Nil(t, lifecycle[0].CompletedAt, key)
		assert.Equal(t, "completed", lifecycle[1].Status, key)
		assert.NotNil(t, lifecycle[1].CompletedAt, key)
		assert.Equal(t, int64(11), lifecycle[1].InputTokens, key)
		assert.Equal(t, int64(7), lifecycle[1].OutputTokens, key)
		assert.Equal(t, int64(18), lifecycle[1].TotalTokens, key)
	}
	assert.Equal(t, "parse_error", byKey["1/1"][1].StopReason)
	assert.Equal(t, "response_parse_failed", byKey["1/1"][1].ErrorCode)
	assert.Equal(t, "completed", byKey["1/2"][1].StopReason)
}

func TestRunPromptsUsePerRunFirstPassClientAndIdentity(t *testing.T) {
	response := `[{"file_path":"main.go","line_number":1,"comment_body":"ok"}]`
	var defaultCalls, overrideCalls int64
	defaultClient := &MockLLMClient{
		GetReviewFunc: func(string) (string, int32, int32, int32, error) {
			atomic.AddInt64(&defaultCalls, 1)
			return response, 0, 0, 0, nil
		},
	}
	overrideClient := &MockLLMClient{
		GetReviewFunc: func(string) (string, int32, int32, int32, error) {
			atomic.AddInt64(&overrideCalls, 1)
			return response, 0, 0, 0, nil
		},
	}

	var eventsMu sync.Mutex
	var events []ProviderAttemptEvent
	service := NewService(&MockGithubClient{}, defaultClient, nil)
	result := service.runPrompts(context.Background(), PerformReviewConfig{
		FirstPassClient: overrideClient,
		FirstPass:       &FirstPassInfo{Provider: "anthropic", Backend: "anthropic_api", Model: "claude-opus-5-5"},
		AttemptObserver: func(event ProviderAttemptEvent) error {
			eventsMu.Lock()
			events = append(events, event)
			eventsMu.Unlock()
			return nil
		},
	}, []Prompt{
		{Name: "one", Content: "one"},
		{Name: "two", Content: "two"},
	}, service.parseAIResponse)

	assert.Equal(t, int64(2), result.SuccessCount)
	assert.Zero(t, atomic.LoadInt64(&defaultCalls))
	assert.Equal(t, int64(2), atomic.LoadInt64(&overrideCalls))
	eventsMu.Lock()
	defer eventsMu.Unlock()
	require.NotEmpty(t, events)
	for _, event := range events {
		assert.Equal(t, "anthropic", event.Provider)
		assert.Equal(t, "anthropic_api", event.Backend)
		assert.Equal(t, "claude-opus-5-5", event.RequestedModel)
	}
}

func TestLaunchStaggerGatesOnClaudeFirstPass(t *testing.T) {
	svc := NewService(&MockGithubClient{}, &MockLLMClient{}, nil)
	claudeInfo := &FirstPassInfo{Provider: "anthropic", Backend: "anthropic_api", Model: "claude-opus-5-5", CacheStaggerSec: 8}

	assert.Equal(t, 8*time.Second, svc.launchStagger(PerformReviewConfig{FirstPass: claudeInfo}))
	assert.Equal(t, 250*time.Millisecond, svc.launchStagger(PerformReviewConfig{}),
		"gemini service-wide identity keeps the historical stagger")
	assert.Equal(t, 250*time.Millisecond, svc.launchStagger(PerformReviewConfig{
		FirstPass: &FirstPassInfo{Provider: "anthropic", Backend: "anthropic_api", Model: "claude-opus-5-5"},
	}), "zero stagger disables the cache delay")
	assert.Equal(t, 250*time.Millisecond, svc.launchStagger(PerformReviewConfig{
		FirstPass: &FirstPassInfo{Provider: "google", Backend: "gemini_api", Model: "gemini-3.1-pro-preview", CacheStaggerSec: 8},
	}), "non-claude providers never cache-stagger")
	assert.Equal(t, 250*time.Millisecond, svc.launchStagger(PerformReviewConfig{FirstPass: claudeInfo, Fast: true}),
		"the fast path swaps to the gemini flash client")

	claudeSvc := NewServiceWithFirstPass(&MockGithubClient{}, &MockLLMClient{}, nil,
		FirstPassInfo{Provider: "anthropic", Backend: "anthropic_api", Model: "claude-opus-5-5", CacheStaggerSec: 5})
	assert.Equal(t, 5*time.Second, claudeSvc.launchStagger(PerformReviewConfig{}),
		"service-wide identity applies when no per-run override is set")
}

func TestRunPromptsStaggersClaudeSampleStartsForPromptCache(t *testing.T) {
	response := `[{"file_path":"main.go","line_number":1,"comment_body":"ok"}]`
	client := &MockLLMClient{
		GetReviewFunc: func(string) (string, int32, int32, int32, error) {
			return response, 0, 0, 0, nil
		},
	}

	var eventsMu sync.Mutex
	startedAt := map[int]time.Time{}
	svc := NewService(&MockGithubClient{}, client, nil)
	result := svc.runPrompts(context.Background(), PerformReviewConfig{
		FirstPassClient: client,
		FirstPass:       &FirstPassInfo{Provider: "anthropic", Backend: "anthropic_api", Model: "claude-opus-5-5", CacheStaggerSec: 1},
		AttemptObserver: func(event ProviderAttemptEvent) error {
			if event.Status == "started" {
				eventsMu.Lock()
				startedAt[event.InvocationNumber] = *event.StartedAt
				eventsMu.Unlock()
			}
			return nil
		},
	}, []Prompt{
		{Name: "standard#1", Content: "same prompt"},
		{Name: "standard#2", Content: "same prompt"},
		{Name: "standard#3", Content: "same prompt"},
	}, svc.parseAIResponse)

	assert.Equal(t, int64(3), result.SuccessCount)
	eventsMu.Lock()
	defer eventsMu.Unlock()
	require.Len(t, startedAt, 3)
	// Tolerant lower bounds: the launch loop sleeps a full stagger between
	// samples, so each first_pass_sample started_at trails the previous one.
	assert.GreaterOrEqual(t, startedAt[2].Sub(startedAt[1]), 900*time.Millisecond)
	assert.GreaterOrEqual(t, startedAt[3].Sub(startedAt[2]), 900*time.Millisecond)
}

func TestRunPromptsKeepsShortStaggerForNonClaudeSamples(t *testing.T) {
	response := `[{"file_path":"main.go","line_number":1,"comment_body":"ok"}]`
	client := &MockLLMClient{
		GetReviewFunc: func(string) (string, int32, int32, int32, error) {
			return response, 0, 0, 0, nil
		},
	}

	var eventsMu sync.Mutex
	startedAt := map[int]time.Time{}
	svc := NewService(&MockGithubClient{}, client, nil)
	result := svc.runPrompts(context.Background(), PerformReviewConfig{
		AttemptObserver: func(event ProviderAttemptEvent) error {
			if event.Status == "started" {
				eventsMu.Lock()
				startedAt[event.InvocationNumber] = *event.StartedAt
				eventsMu.Unlock()
			}
			return nil
		},
	}, []Prompt{
		{Name: "standard#1", Content: "same prompt"},
		{Name: "standard#2", Content: "same prompt"},
	}, svc.parseAIResponse)

	assert.Equal(t, int64(2), result.SuccessCount)
	eventsMu.Lock()
	defer eventsMu.Unlock()
	require.Len(t, startedAt, 2)
	assert.Less(t, startedAt[2].Sub(startedAt[1]), 900*time.Millisecond)
}

func TestRunPromptsAbortsBeforeProviderOnDefinitiveObserverFence(t *testing.T) {
	var providerCalls int
	mockSmartLLM := &MockLLMClient{
		GetReviewFunc: func(string) (string, int32, int32, int32, error) {
			providerCalls++
			return `[]`, 0, 0, 0, nil
		},
	}
	service := NewService(&MockGithubClient{}, mockSmartLLM, nil)
	result := service.runPrompts(context.Background(), PerformReviewConfig{
		AttemptObserver: func(event ProviderAttemptEvent) error {
			if event.Status == "started" {
				return fmt.Errorf("%w: lease lost", ErrProviderAttemptAborted)
			}
			return nil
		},
	}, []Prompt{{Name: "fenced", Content: "prompt"}}, service.parseAIResponse)

	assert.Zero(t, providerCalls)
	assert.Zero(t, result.SuccessCount)
	assert.ErrorIs(t, result.FirstError, ErrProviderAttemptAborted)
}

func TestPostProcessingEmitsSeparateClassificationAndSummaryAttempts(t *testing.T) {
	mockFastLLM := &MockLLMClient{
		GetReviewFunc: func(prompt string) (string, int32, int32, int32, error) {
			if strings.Contains(prompt, "comprehensive summary") || strings.Contains(prompt, "testing summary") {
				return "## Summary", 4, 5, 9, nil
			}
			return `{"RC-1":"CRITICAL"}`, 1, 2, 3, nil
		},
	}
	var events []ProviderAttemptEvent
	cfg := PerformReviewConfig{
		Testing: true,
		AttemptObserver: func(event ProviderAttemptEvent) error {
			events = append(events, event)
			return nil
		},
	}
	service := NewService(nil, nil, mockFastLLM)
	data := &PRData{PR: github.PR{Body: "PR body"}, Diff: "diff", FileContext: "context"}
	comments := []types.LineComment{{FilePath: "main.go", LineNumber: 1, CommentBody: "bug"}}

	result, err := service.handlePostReviewProcessing(context.Background(), cfg, data, comments)
	assert.NoError(t, err)
	assert.Len(t, result, 2)
	assert.Len(t, events, 4)
	assert.Equal(t, []string{"classification", "classification", "summary", "summary"}, []string{
		events[0].Stage, events[1].Stage, events[2].Stage, events[3].Stage,
	})
	assert.Equal(t, "started", events[0].Status)
	assert.Equal(t, "completed", events[1].Status)
	assert.Equal(t, int64(1), events[1].InputTokens)
	assert.Equal(t, int64(2), events[1].OutputTokens)
	assert.Equal(t, int64(3), events[1].TotalTokens)
	assert.Equal(t, "started", events[2].Status)
	assert.Equal(t, "completed", events[3].Status)
	assert.Equal(t, int64(4), events[3].InputTokens)
	assert.Equal(t, int64(5), events[3].OutputTokens)
	assert.Equal(t, int64(9), events[3].TotalTokens)
}

func TestPostProcessingPropagatesClassificationObserverFence(t *testing.T) {
	providerCalls := 0
	service := NewService(nil, nil, &MockLLMClient{
		GetReviewFunc: func(string) (string, int32, int32, int32, error) {
			providerCalls++
			return `{"RC-1":"CRITICAL"}`, 0, 0, 0, nil
		},
	})
	cfg := PerformReviewConfig{
		AttemptObserver: func(event ProviderAttemptEvent) error {
			if event.Stage == "classification" && event.Status == "started" {
				return fmt.Errorf("%w: lease lost", ErrProviderAttemptAborted)
			}
			return nil
		},
	}
	data := &PRData{PR: github.PR{Body: "PR body"}, Diff: "diff", FileContext: "context"}
	comments := []types.LineComment{{FilePath: "main.go", LineNumber: 1, CommentBody: "bug"}}

	result, err := service.handlePostReviewProcessing(context.Background(), cfg, data, comments)

	assert.Nil(t, result)
	assert.ErrorIs(t, err, ErrProviderAttemptAborted)
	assert.Zero(t, providerCalls, "the classification provider must not run after the observer fence")
}

func TestPostProcessingPropagatesSummaryObserverFence(t *testing.T) {
	providerCalls := 0
	service := NewService(nil, nil, &MockLLMClient{
		GetReviewFunc: func(string) (string, int32, int32, int32, error) {
			providerCalls++
			return `{"RC-1":"CRITICAL"}`, 0, 0, 0, nil
		},
	})
	cfg := PerformReviewConfig{
		Testing: true,
		AttemptObserver: func(event ProviderAttemptEvent) error {
			if event.Stage == "summary" && event.Status == "started" {
				return fmt.Errorf("%w: lease lost", ErrProviderAttemptAborted)
			}
			return nil
		},
	}
	data := &PRData{PR: github.PR{Body: "PR body"}, Diff: "diff", FileContext: "context"}
	comments := []types.LineComment{{FilePath: "main.go", LineNumber: 1, CommentBody: "bug"}}

	result, err := service.handlePostReviewProcessing(context.Background(), cfg, data, comments)

	assert.Nil(t, result)
	assert.ErrorIs(t, err, ErrProviderAttemptAborted)
	assert.Equal(t, 1, providerCalls, "classification runs, but the summary provider must be fenced")
}

func TestPerformReviewPropagatesPostProcessingObserverFence(t *testing.T) {
	lineCommentCalls := 0
	mockGithub := &MockGithubClient{
		GetReviewPRFunc: func(string, string, string, int) (github.PR, error) {
			return github.PR{Head: struct {
				SHA string `json:"sha"`
			}{SHA: "abc1234"}}, nil
		},
		GetPRDiffFunc: func(string, string, string, int) (string, error) {
			return "diff", nil
		},
		PostLineCommentFunc: func(string, string, string, int, string, string, string, int) error {
			lineCommentCalls++
			return nil
		},
	}
	mockSmartLLM := &MockLLMClient{
		GetReviewStreamFunc: func(string, io.Writer) (string, int32, int32, int32, error) {
			return `[{"file_path":"main.go","line_number":1,"comment_body":"bug"}]`, 0, 0, 0, nil
		},
	}
	classificationCalls := 0
	mockFastLLM := &MockLLMClient{
		GetReviewFunc: func(string) (string, int32, int32, int32, error) {
			classificationCalls++
			return `{"RC-1":"CRITICAL"}`, 0, 0, 0, nil
		},
	}
	service := NewService(mockGithub, mockSmartLLM, mockFastLLM)
	cfg := PerformReviewConfig{
		WithComments: true,
		AttemptObserver: func(event ProviderAttemptEvent) error {
			if event.Stage == "classification" && event.Status == "started" {
				return fmt.Errorf("%w: lease lost", ErrProviderAttemptAborted)
			}
			return nil
		},
	}

	result, err := service.PerformReviewWithContext(context.Background(), cfg)

	assert.Nil(t, result)
	assert.ErrorIs(t, err, ErrProviderAttemptAborted)
	assert.Zero(t, classificationCalls)
	assert.Zero(t, lineCommentCalls, "a fenced review must not post comments")
}

func TestRunAgentReviewEmitsStartedAndCompletedAttemptTelemetry(t *testing.T) {
	bare, sha := setupLocalBareRepo(t)
	cloneRoot := t.TempDir()
	seedAgentCache(t, cloneRoot, "acme", "example", bare)
	stream := `{"type":"system","subtype":"init","model":"claude-opus-4-8"}
{"type":"assistant","message":{"model":"claude-opus-4-8","content":[{"type":"text","text":"x"}]}}
{"type":"result","result":"[]"}
`
	spawner := &fakeSpawner{proc: &fakeProcess{
		stdout: bytes.NewBufferString(stream), stderr: &bytes.Buffer{}, killCh: make(chan struct{}),
	}}
	var events []ProviderAttemptEvent
	cfg := AgentConfig{
		CloneRootDir: cloneRoot, LogsDir: t.TempDir(), WallClock: time.Minute, MaxTurns: 10,
		Model: "claude-fable-5", Effort: "high",
		AttemptObserver: func(event ProviderAttemptEvent) error {
			events = append(events, event)
			return errors.New("telemetry unavailable")
		},
	}

	out, err := RunAgentReview(context.Background(), cfg, spawner, "acme", "example", "main", 1, sha, nil)
	require.NoError(t, err)
	require.NotNil(t, out)
	require.Len(t, events, 2)
	started, completed := events[0], events[1]
	assert.Equal(t, "started", started.Status)
	assert.Equal(t, "agent", started.Stage)
	assert.Nil(t, started.CompletedAt)
	assert.Equal(t, "completed", completed.Status)
	assert.Equal(t, "completed", completed.StopReason)
	assert.Equal(t, "anthropic", completed.Provider)
	assert.Equal(t, AgentBackendClaude, completed.Backend)
	assert.Equal(t, "claude-fable-5", completed.RequestedModel)
	assert.Equal(t, "claude-fable-5", completed.ResolvedModel)
	assert.Equal(t, "high", completed.Effort)
	assert.True(t, completed.Fallback)
	assert.Equal(t, "claude-opus-4-8", completed.PrimaryServedModel)
	assert.True(t, completed.ServingModelVerified)
	assert.Equal(t, "stream", completed.ServedModelSource)
	assert.Equal(t, 1, completed.AssistantTurns)
	assert.Equal(t, "v1", completed.MatcherVersion)
	assert.NotNil(t, completed.StartedAt)
	assert.NotNil(t, completed.CompletedAt)
}

func TestRunAgentReviewEmitsTerminalSpawnFailure(t *testing.T) {
	bare, sha := setupLocalBareRepo(t)
	cloneRoot := t.TempDir()
	seedAgentCache(t, cloneRoot, "acme", "example", bare)
	spawner := &fakeSpawner{spawnErr: errors.New("exec unavailable")}
	var events []ProviderAttemptEvent
	cfg := AgentConfig{
		CloneRootDir: cloneRoot, LogsDir: t.TempDir(), WallClock: time.Minute, MaxTurns: 10,
		AttemptObserver: func(event ProviderAttemptEvent) error {
			events = append(events, event)
			return nil
		},
	}

	_, err := RunAgentReview(context.Background(), cfg, spawner, "acme", "example", "main", 1, sha, nil)
	require.Error(t, err)
	require.Len(t, events, 2)
	assert.Equal(t, "started", events[0].Status)
	assert.Equal(t, "failed", events[1].Status)
	assert.Equal(t, "spawn_failed", events[1].ErrorCode)
	assert.NotNil(t, events[1].CompletedAt)
	assert.Contains(t, events[1].ErrorSummary, "exec unavailable")
}

func TestRunAgentReviewAbortsBeforeSpawnOnDefinitiveObserverFence(t *testing.T) {
	bare, sha := setupLocalBareRepo(t)
	cloneRoot := t.TempDir()
	seedAgentCache(t, cloneRoot, "acme", "example", bare)
	spawner := &fakeSpawner{}
	cfg := AgentConfig{
		CloneRootDir: cloneRoot, LogsDir: t.TempDir(), WallClock: time.Minute, MaxTurns: 10,
		AttemptObserver: func(event ProviderAttemptEvent) error {
			if event.Status == "started" {
				return fmt.Errorf("%w: lease lost", ErrProviderAttemptAborted)
			}
			return nil
		},
	}

	_, err := RunAgentReview(context.Background(), cfg, spawner, "acme", "example", "main", 1, sha, nil)
	assert.ErrorIs(t, err, ErrProviderAttemptAborted)
	assert.Empty(t, spawner.name, "provider spawned despite ownership fence")
}

func TestRunAgentReviewClassifiesExternalCancellation(t *testing.T) {
	bare, sha := setupLocalBareRepo(t)
	cloneRoot := t.TempDir()
	seedAgentCache(t, cloneRoot, "acme", "example", bare)
	ctx, cancel := context.WithCancel(context.Background())
	proc := &fakeProcess{
		stdout: bytes.NewBufferString(""), stderr: &bytes.Buffer{},
		waitErr: errors.New("signal: killed"), killCh: make(chan struct{}),
	}
	spawner := &cancelAfterSpawnSpawner{proc: proc, cancel: cancel}
	var events []ProviderAttemptEvent
	cfg := AgentConfig{
		CloneRootDir: cloneRoot, LogsDir: t.TempDir(), WallClock: time.Minute, MaxTurns: 10,
		AttemptObserver: func(event ProviderAttemptEvent) error {
			events = append(events, event)
			return nil
		},
	}

	_, err := RunAgentReview(ctx, cfg, spawner, "acme", "example", "main", 1, sha, nil)
	require.Error(t, err)
	require.Len(t, events, 2)
	terminal := events[1]
	assert.Equal(t, "failed", terminal.Status)
	assert.Equal(t, "cancelled", terminal.StopReason)
	assert.Equal(t, "context_canceled", terminal.ErrorCode)
}

// TestRunAgentReviewClassifiesStreamErrorOverExitStatus — the CLI reports API
// failures as a structured result event and then exits non-zero; the stream
// error must win classification so provider-side failures don't collapse into
// a generic process-exit error.
func TestRunAgentReviewClassifiesStreamErrorOverExitStatus(t *testing.T) {
	cases := []struct {
		name           string
		streamError    string
		wantStopReason string
		wantErrorCode  string
	}{
		{
			name:           "quota exhausted",
			streamError:    "API Error: 400 You have reached your specified API usage limits. You will regain access on 2026-09-01 at 00:00 UTC.",
			wantStopReason: "provider_quota",
			wantErrorCode:  "provider_quota_exhausted",
		},
		{
			name:           "generic provider error",
			streamError:    "API Error: 500 Internal server error.",
			wantStopReason: "provider_error",
			wantErrorCode:  "provider_error",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			bare, sha := setupLocalBareRepo(t)
			cloneRoot := t.TempDir()
			seedAgentCache(t, cloneRoot, "acme", "example", bare)
			stream := `{"type":"system","subtype":"init","model":"claude-fable-5"}
{"type":"assistant","message":{"model":"<synthetic>","content":[{"type":"text","text":"` + tc.streamError + `"}]}}
{"type":"result","subtype":"success","is_error":true,"result":"` + tc.streamError + `"}
`
			spawner := &fakeSpawner{proc: &fakeProcess{
				stdout: bytes.NewBufferString(stream), stderr: &bytes.Buffer{},
				waitErr: errors.New("exit status 1"), killCh: make(chan struct{}),
			}}
			var events []ProviderAttemptEvent
			cfg := AgentConfig{
				CloneRootDir: cloneRoot, LogsDir: t.TempDir(), WallClock: time.Minute, MaxTurns: 10,
				AttemptObserver: func(event ProviderAttemptEvent) error {
					events = append(events, event)
					return nil
				},
			}

			_, err := RunAgentReview(context.Background(), cfg, spawner, "acme", "example", "main", 1, sha, nil)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "CLI reported error in stream")
			require.Len(t, events, 2)
			terminal := events[1]
			assert.Equal(t, "failed", terminal.Status)
			assert.Equal(t, tc.wantStopReason, terminal.StopReason)
			assert.Equal(t, tc.wantErrorCode, terminal.ErrorCode)
			assert.Contains(t, terminal.ErrorSummary, tc.streamError)
		})
	}
}

func TestRunAgentReviewEmitsNoAttemptBeforeProviderSetup(t *testing.T) {
	notDirectory := filepath.Join(t.TempDir(), "file")
	require.NoError(t, os.WriteFile(notDirectory, []byte("x"), 0o600))
	var events []ProviderAttemptEvent
	cfg := AgentConfig{
		CloneRootDir: notDirectory, LogsDir: t.TempDir(), WallClock: time.Minute, MaxTurns: 10,
		AttemptObserver: func(event ProviderAttemptEvent) error {
			events = append(events, event)
			return nil
		},
	}
	_, err := RunAgentReview(context.Background(), cfg, &fakeSpawner{}, "acme", "example", "main", 1, "deadbeef", nil)
	require.Error(t, err)
	assert.Empty(t, events)
}

func TestRunAgentReviewPanicEmitsFailedAttemptTelemetry(t *testing.T) {
	bare, sha := setupLocalBareRepo(t)
	cloneRoot := t.TempDir()
	seedAgentCache(t, cloneRoot, "acme", "example", bare)
	var events []ProviderAttemptEvent
	cfg := AgentConfig{
		CloneRootDir: cloneRoot, LogsDir: t.TempDir(), WallClock: time.Minute, MaxTurns: 10,
		AttemptObserver: func(event ProviderAttemptEvent) error {
			events = append(events, event)
			return nil
		},
	}

	defer func() {
		require.NotNil(t, recover(), "RunAgentReview should preserve the provider panic")
		require.Len(t, events, 2)
		terminal := events[1]
		assert.Equal(t, "failed", terminal.Status)
		assert.Equal(t, "panic", terminal.StopReason)
		assert.Equal(t, "execution_panicked", terminal.ErrorCode)
	}()
	_, _ = RunAgentReview(context.Background(), cfg, &staticProcessSpawner{proc: &panicStdoutProcess{}}, "acme", "example", "main", 1, sha, nil)
	t.Fatal("expected provider panic")
}

func (m *MockGithubClient) PostPRComment(token, owner, repo string, prNumber int, body string) error {
	if m.PostPRCommentFunc != nil {
		return m.PostPRCommentFunc(token, owner, repo, prNumber, body)
	}
	return nil
}

func (m *MockGithubClient) PostLineComment(token, owner, repo string, prNumber int, commitSHA, body, path string, line int) error {
	if m.PostLineCommentFunc != nil {
		return m.PostLineCommentFunc(token, owner, repo, prNumber, commitSHA, body, path, line)
	}
	return nil
}

func (m *MockGithubClient) GetReviewPR(token, owner, repo string, prNumber int) (github.PR, error) {
	if m.GetReviewPRFunc != nil {
		return m.GetReviewPRFunc(token, owner, repo, prNumber)
	}
	return github.PR{}, nil
}

func (m *MockGithubClient) GetPRFiles(token, owner, repo string, prNumber int) ([]github.PRFile, error) {
	if m.GetPRFilesFunc != nil {
		return m.GetPRFilesFunc(token, owner, repo, prNumber)
	}
	return nil, nil
}

func (m *MockGithubClient) GetFileContent(token, owner, repo, path, ref string) (string, error) {
	if m.GetFileContentFunc != nil {
		return m.GetFileContentFunc(token, owner, repo, path, ref)
	}
	return "", nil
}

func (m *MockGithubClient) GetPRDiff(token, owner, repo string, prNumber int) (string, error) {
	if m.GetPRDiffFunc != nil {
		return m.GetPRDiffFunc(token, owner, repo, prNumber)
	}
	return "", nil
}

func (m *MockGithubClient) GetReleases(token, owner, repo string, nMonthsLookback int) ([]github.Release, error) {
	if m.GetReleasesFunc != nil {
		return m.GetReleasesFunc(token, owner, repo, nMonthsLookback)
	}
	return nil, nil
}

func (m *MockGithubClient) FetchPRs(token, owner, repo, state string, nMonthsLookback int) ([]github.PR, error) {
	if m.FetchPRsFunc != nil {
		return m.FetchPRsFunc(token, owner, repo, state, nMonthsLookback)
	}
	return nil, nil
}

func (m *MockGithubClient) GetPRReviews(token, owner, repo string, prNumber int) ([]github.Review, error) {
	if m.GetPRReviewsFunc != nil {
		return m.GetPRReviewsFunc(token, owner, repo, prNumber)
	}
	return nil, nil
}

func (m *MockGithubClient) GetPRApprovals(token, owner, repo string, prNumber int) (int, error) {
	if m.GetPRApprovalsFunc != nil {
		return m.GetPRApprovalsFunc(token, owner, repo, prNumber)
	}
	return 0, nil
}

func (m *MockGithubClient) GetUserReviewState(token, owner, repo string, prNumber int, username string) (string, error) {
	if m.GetUserReviewStateFunc != nil {
		return m.GetUserReviewStateFunc(token, owner, repo, prNumber, username)
	}
	return "", nil
}

func (m *MockGithubClient) GetPRComments(token, owner, repo string, prNumber int) ([]github.PRComment, error) {
	if m.GetPRCommentsFunc != nil {
		return m.GetPRCommentsFunc(token, owner, repo, prNumber)
	}
	return []github.PRComment{}, nil
}

func (m *MockGithubClient) GetCurrentUser(token string) (github.User, error) {
	if m.GetCurrentUserFunc != nil {
		return m.GetCurrentUserFunc(token)
	}
	return github.User{Login: "test-user"}, nil
}

// MockLLMClient is a mock implementation of the llm.IClient interface.
type MockLLMClient struct {
	GetReviewFunc       func(prompt string) (string, int32, int32, int32, error)
	GetReviewStreamFunc func(prompt string, w io.Writer) (string, int32, int32, int32, error)
	ValidateAPIKeyFunc  func() error
}

func (m *MockLLMClient) ValidateAPIKey() error {
	if m.ValidateAPIKeyFunc != nil {
		return m.ValidateAPIKeyFunc()
	}
	return nil
}

func (m *MockLLMClient) GetReview(prompt string) (string, int32, int32, int32, error) {
	if m.GetReviewFunc != nil {
		return m.GetReviewFunc(prompt)
	}
	return "", 0, 0, 0, nil
}

func (m *MockLLMClient) GetReviewStream(prompt string, w io.Writer) (string, int32, int32, int32, error) {
	if m.GetReviewStreamFunc != nil {
		return m.GetReviewStreamFunc(prompt, w)
	}
	return "", 0, 0, 0, nil
}

func TestPerformReview_FallbackComment_WithComments_False(t *testing.T) {
	// Arrange
	mockGithub := &MockGithubClient{
		GetReviewPRFunc: func(token, owner, repo string, prNumber int) (github.PR, error) {
			return github.PR{}, nil
		},
		GetPRDiffFunc: func(token, owner, repo string, prNumber int) (string, error) {
			return "diff", nil
		},
	}
	postCommentCalled := false
	mockGithub.PostPRCommentFunc = func(token, owner, repo string, prNumber int, body string) error {
		postCommentCalled = true
		return nil
	}

	mockLLM := &MockLLMClient{
		GetReviewStreamFunc: func(prompt string, w io.Writer) (string, int32, int32, int32, error) {
			return "this is not json", 0, 0, 0, nil // Simulate invalid JSON
		},
	}

	service := NewService(mockGithub, mockLLM, mockLLM)
	config := PerformReviewConfig{WithComments: false}

	// Act
	_, err := service.PerformReview(config)

	// Assert
	assert.Error(t, err)
	assert.False(t, postCommentCalled, "PostPRComment should not have been called")
}

func TestPerformReview_DoesNotPostNoIssuesWhenAllRequestsFail(t *testing.T) {
	// Arrange
	mockGithub := &MockGithubClient{
		GetReviewPRFunc: func(token, owner, repo string, prNumber int) (github.PR, error) {
			return github.PR{}, nil
		},
		GetPRDiffFunc: func(token, owner, repo string, prNumber int) (string, error) {
			return "diff", nil
		},
	}
	var postedBodies []string
	mockGithub.PostPRCommentFunc = func(token, owner, repo string, prNumber int, body string) error {
		postedBodies = append(postedBodies, body)
		return nil
	}

	mockLLM := &MockLLMClient{
		GetReviewStreamFunc: func(prompt string, w io.Writer) (string, int32, int32, int32, error) {
			return "this is not json", 0, 0, 0, nil // Simulate invalid JSON
		},
	}

	service := NewService(mockGithub, mockLLM, mockLLM)
	config := PerformReviewConfig{WithComments: true}

	// Act
	_, err := service.PerformReview(config)

	// Assert
	assert.Error(t, err)
	assert.NotContains(t, postedBodies, "AI review completed without finding any specific issues to comment on.",
		"a failed review must not claim that no issues were found")
}

func TestPerformReview_FallbackCommentAfterSuccessfulEmptyReview(t *testing.T) {
	mockGithub := &MockGithubClient{
		GetReviewPRFunc: func(token, owner, repo string, prNumber int) (github.PR, error) {
			return github.PR{}, nil
		},
		GetPRDiffFunc: func(token, owner, repo string, prNumber int) (string, error) {
			return "diff", nil
		},
	}
	postCommentCalled := false
	mockGithub.PostPRCommentFunc = func(token, owner, repo string, prNumber int, body string) error {
		postCommentCalled = true
		return nil
	}
	mockLLM := &MockLLMClient{
		GetReviewStreamFunc: func(prompt string, w io.Writer) (string, int32, int32, int32, error) {
			return `[]`, 0, 0, 0, nil
		},
	}

	service := NewService(mockGithub, mockLLM, mockLLM)
	_, err := service.PerformReview(PerformReviewConfig{WithComments: true})

	assert.NoError(t, err)
	assert.True(t, postCommentCalled, "a successful empty review should report that no issues were found")
}

func TestPerformReview_LineComments_WithComments_False(t *testing.T) {
	// Arrange
	mockGithub := &MockGithubClient{
		GetReviewPRFunc: func(token, owner, repo string, prNumber int) (github.PR, error) {
			return github.PR{}, nil
		},
		GetPRDiffFunc: func(token, owner, repo string, prNumber int) (string, error) {
			return "diff", nil
		},
	}
	lineCommentCalled := false
	mockGithub.PostLineCommentFunc = func(token, owner, repo string, prNumber int, commitSHA, body, path string, line int) error {
		lineCommentCalled = true
		return nil
	}

	mockSmartLLM := &MockLLMClient{
		GetReviewStreamFunc: func(prompt string, w io.Writer) (string, int32, int32, int32, error) {
			// Valid JSON to trigger the main path
			return `[{"file_path":"a/b.go","line_number":1,"comment_body":"test"}]`, 0, 0, 0, nil
		},
	}
	mockFastLLM := &MockLLMClient{
		GetReviewFunc: func(prompt string) (string, int32, int32, int32, error) {
			// Valid classification response
			return `{"RC-1":"MEDIUM"}`, 0, 0, 0, nil
		},
	}

	service := NewService(mockGithub, mockSmartLLM, mockFastLLM)
	config := PerformReviewConfig{WithComments: false}

	// Act
	_, err := service.PerformReview(config)

	// Assert
	assert.NoError(t, err)
	assert.False(t, lineCommentCalled, "PostLineComment should not have been called")
}

func TestPerformReview_LineComments_WithComments_True(t *testing.T) {
	// Arrange
	mockGithub := &MockGithubClient{
		GetReviewPRFunc: func(token, owner, repo string, prNumber int) (github.PR, error) {
			return github.PR{}, nil
		},
		GetPRDiffFunc: func(token, owner, repo string, prNumber int) (string, error) {
			return "diff", nil
		},
	}
	lineCommentCalled := false
	mockGithub.PostLineCommentFunc = func(token, owner, repo string, prNumber int, commitSHA, body, path string, line int) error {
		lineCommentCalled = true
		return nil
	}

	mockSmartLLM := &MockLLMClient{
		GetReviewFunc: func(prompt string) (string, int32, int32, int32, error) {
			// Valid JSON to trigger the main path
			return `[{"file_path":"a/b.go","line_number":1,"comment_body":"test"}]`, 0, 0, 0, nil
		},
	}
	mockFastLLM := &MockLLMClient{
		GetReviewFunc: func(prompt string) (string, int32, int32, int32, error) {
			// Valid classification response
			return `{"RC-1":"MEDIUM"}`, 0, 0, 0, nil
		},
	}

	service := NewService(mockGithub, mockSmartLLM, mockFastLLM)
	config := PerformReviewConfig{WithComments: true}

	// Act
	_, err := service.PerformReview(config)

	// Assert
	assert.NoError(t, err)
	assert.True(t, lineCommentCalled, "PostLineComment should have been called")
}

func TestPerformReview_ExtraContextIncludedInPrompt(t *testing.T) {
	const extra = "My special question here"

	// Arrange
	mockGithub := &MockGithubClient{
		GetReviewPRFunc: func(token, owner, repo string, prNumber int) (github.PR, error) {
			return github.PR{}, nil
		},
		GetPRDiffFunc: func(token, owner, repo string, prNumber int) (string, error) {
			return "diff", nil
		},
	}

	promptCaptured := ""
	mockSmartLLM := &MockLLMClient{
		GetReviewFunc: func(prompt string) (string, int32, int32, int32, error) {
			promptCaptured = prompt
			// Minimal valid comment JSON so processing continues
			return `[{"file_path":"x.go","line_number":1,"comment_body":"ok"}]`, 0, 0, 0, nil
		},
	}

	mockFastLLM := &MockLLMClient{
		GetReviewFunc: func(prompt string) (string, int32, int32, int32, error) {
			return `{"RC-1":"LOW"}`, 0, 0, 0, nil
		},
	}

	service := NewService(mockGithub, mockSmartLLM, mockFastLLM)
	cfg := PerformReviewConfig{ExtraContext: extra}

	// Act
	_, err := service.PerformReview(cfg)

	// Assert
	assert.NoError(t, err)
	assert.Contains(t, promptCaptured, extra, "extra context should be included in prompt sent to LLM")
}

func TestPerformReview_NRequests(t *testing.T) {
	// Arrange
	mockGithub := &MockGithubClient{
		GetReviewPRFunc: func(token, owner, repo string, prNumber int) (github.PR, error) {
			return github.PR{
				Head: struct {
					SHA string `json:"sha"`
				}{SHA: "sha123"},
			}, nil
		},
		GetPRDiffFunc: func(token, owner, repo string, prNumber int) (string, error) {
			return "diff", nil
		},
	}

	reviewCallCount := 0
	mockSmartLLM := &MockLLMClient{
		GetReviewFunc: func(prompt string) (string, int32, int32, int32, error) {
			reviewCallCount++
			if reviewCallCount == 1 {
				return `[{"file_path":"a.go","line_number":1,"comment_body":"comment 1"}]`, 0, 0, 0, nil
			}
			return `[{"file_path":"b.go","line_number":2,"comment_body":"comment 2"}]`, 0, 0, 0, nil
		},
	}

	classificationPromptCaptured := ""
	mockFastLLM := &MockLLMClient{
		GetReviewFunc: func(prompt string) (string, int32, int32, int32, error) {
			classificationPromptCaptured = prompt
			// Valid classification response for 2 comments
			return `{"RC-1":"MEDIUM", "RC-2": "CRITICAL"}`, 0, 0, 0, nil
		},
	}

	service := NewService(mockGithub, mockSmartLLM, mockFastLLM)
	config := PerformReviewConfig{NRequests: 2, Testing: true}

	// Act
	result, err := service.PerformReview(config)

	// Assert
	assert.NoError(t, err)
	assert.Equal(t, 2, reviewCallCount, "GetReviewStream should be called twice")
	assert.Len(t, result.Comments, 3, "Should have collected 2 comments + 1 summary")

	// Check that the comments from both calls are present and classified
	assert.Equal(t, "a.go", result.Comments[0].FilePath)
	assert.Equal(t, "MEDIUM", result.Comments[0].Importance)
	assert.Equal(t, "b.go", result.Comments[1].FilePath)
	assert.Equal(t, "CRITICAL", result.Comments[1].Importance)

	// Check that the classification prompt contained both comments in the new format
	assert.Contains(t, classificationPromptCaptured, "Comment 1:")
	assert.Contains(t, classificationPromptCaptured, "File: a.go:1")
	assert.Contains(t, classificationPromptCaptured, "comment 1")
	assert.Contains(t, classificationPromptCaptured, "Comment 2:")
	assert.Contains(t, classificationPromptCaptured, "File: b.go:2")
	assert.Contains(t, classificationPromptCaptured, "comment 2")
}

func TestPerformReview_NRequests_SummaryDeduplication(t *testing.T) {
	// Arrange
	mockGithub := &MockGithubClient{
		GetReviewPRFunc: func(token, owner, repo string, prNumber int) (github.PR, error) {
			return github.PR{
				Head: struct {
					SHA string `json:"sha"`
				}{SHA: "sha123"},
			}, nil
		},
		GetPRDiffFunc: func(token, owner, repo string, prNumber int) (string, error) {
			return "diff", nil
		},
	}

	reviewCallCount := 0
	mockSmartLLM := &MockLLMClient{
		GetReviewFunc: func(prompt string) (string, int32, int32, int32, error) {
			reviewCallCount++
			if reviewCallCount == 1 {
				// First request returns a summary and a regular comment
				return `[
					{"file_path":"SUMMARY","line_number":0,"comment_body":"First summary comment"},
					{"file_path":"a.go","line_number":1,"comment_body":"comment 1"}
				]`, 0, 0, 0, nil
			}
			// Second request returns a different summary and a different regular comment
			return `[
				{"file_path":"SUMMARY","line_number":0,"comment_body":"Second summary comment"},
				{"file_path":"b.go","line_number":2,"comment_body":"comment 2"}
			]`, 0, 0, 0, nil
		},
	}

	mockFastLLM := &MockLLMClient{
		GetReviewFunc: func(prompt string) (string, int32, int32, int32, error) {
			// Valid classification response for 3 comments (1 summary + 2 regular)
			return `{"RC-1":"MEDIUM", "RC-2": "CRITICAL", "RC-3": "LOW"}`, 0, 0, 0, nil
		},
	}

	service := NewService(mockGithub, mockSmartLLM, mockFastLLM)
	config := PerformReviewConfig{NRequests: 2, Testing: true}

	// Act
	result, err := service.PerformReview(config)

	// Assert
	assert.NoError(t, err)
	assert.Equal(t, 2, reviewCallCount, "GetReviewStream should be called twice")

	// Should have all original comments + 1 comprehensive summary = 5 total
	// (2 original summaries + 2 regular comments + 1 new comprehensive summary)
	assert.Len(t, result.Comments, 5, "Should have 4 original comments + 1 comprehensive summary")

	// Check that we have our comprehensive summary at the end
	var comprehensiveSummary *types.LineComment
	summaryCount := 0
	for i, comment := range result.Comments {
		if comment.FilePath == "SUMMARY" && comment.LineNumber == 0 {
			summaryCount++
			// The last summary should be our comprehensive summary
			if i == len(result.Comments)-1 {
				comprehensiveSummary = &result.Comments[i]
			}
		}
	}

	assert.Equal(t, 3, summaryCount, "Should have 2 original summaries + 1 comprehensive summary")
	assert.NotNil(t, comprehensiveSummary, "Should have a comprehensive summary")
	// The comprehensive summary should be from our mock LLM, not the original comments
	assert.Contains(t, comprehensiveSummary.CommentBody, "RC-", "Comprehensive summary should be generated by fast LLM")

	// Check that both regular comments are present
	regularComments := 0
	for _, comment := range result.Comments {
		if comment.FilePath != "SUMMARY" && comment.LineNumber != 0 {
			regularComments++
		}
	}
	assert.Equal(t, 2, regularComments, "Should have 2 regular comments")
}

func TestBuildPreviousCommentsContext(t *testing.T) {
	service := NewService(nil, nil, nil)

	t.Run("No comments", func(t *testing.T) {
		var comments []github.PRComment
		result := service.buildPreviousCommentsContext(comments, "test-user")
		assert.Equal(t, "No previous comments found on this pull request.", result)
	})

	t.Run("With comments", func(t *testing.T) {
		comments := []github.PRComment{
			{
				ID:        1,
				Body:      "This looks good!",
				User:      github.User{Login: "reviewer1"},
				CreatedAt: parseTime("2023-01-01T10:00:00Z"),
			},
			{
				ID:        2,
				Body:      "Please fix this issue.",
				Path:      "file.go",
				Line:      42,
				User:      github.User{Login: "reviewer2"},
				CreatedAt: parseTime("2023-01-01T11:00:00Z"),
			},
		}

		result := service.buildPreviousCommentsContext(comments, "test-user")

		assert.Contains(t, result, "=== EXISTING COMMENTS (2 total) ===")
		assert.Contains(t, result, "Comment 1 by reviewer1 (2023-01-01 10:00)")
		assert.Contains(t, result, "This looks good!")
		assert.Contains(t, result, "Comment 2 by reviewer2 (2023-01-01 11:00)")
		assert.Contains(t, result, "Location: file.go:42")
		assert.Contains(t, result, "Please fix this issue.")
		assert.Contains(t, result, "=== END EXISTING COMMENTS ===")
	})

	t.Run("With tool's own comments", func(t *testing.T) {
		comments := []github.PRComment{
			{
				ID:        1,
				Body:      "Consider adding error handling here",
				Path:      "main.go",
				Line:      15,
				User:      github.User{Login: "test-user"}, // Tool's own comment
				CreatedAt: parseTime("2023-01-01T09:00:00Z"),
			},
			{
				ID:        2,
				Body:      "This looks good!",
				User:      github.User{Login: "reviewer1"}, // Other reviewer
				CreatedAt: parseTime("2023-01-01T10:00:00Z"),
			},
		}

		result := service.buildPreviousCommentsContext(comments, "test-user")

		assert.Contains(t, result, "=== EXISTING COMMENTS (2 total) ===")
		assert.Contains(t, result, "--- OTHER REVIEWERS' COMMENTS (1) ---")
		assert.Contains(t, result, "Comment 1 by reviewer1")
		assert.Contains(t, result, "--- YOUR PREVIOUS COMMENTS (1) ---")
		assert.Contains(t, result, "Your comment 1")
		assert.Contains(t, result, "Consider adding error handling here")
		assert.Contains(t, result, "Location: main.go:15")
	})
}

func parseTime(timeStr string) time.Time {
	t, _ := time.Parse(time.RFC3339, timeStr)
	return t
}

func TestPerformReview_WithPreviousComments(t *testing.T) {
	// Arrange
	existingComments := []github.PRComment{
		{
			ID:        1,
			Body:      "This function is missing error handling",
			Path:      "app.go",
			Line:      10,
			User:      github.User{Login: "reviewer1"},
			CreatedAt: parseTime("2023-01-01T10:00:00Z"),
		},
	}

	mockGithub := &MockGithubClient{
		GetReviewPRFunc: func(token, owner, repo string, prNumber int) (github.PR, error) {
			return github.PR{
				Head: struct {
					SHA string `json:"sha"`
				}{SHA: "sha123"},
			}, nil
		},
		GetPRDiffFunc: func(token, owner, repo string, prNumber int) (string, error) {
			return "diff", nil
		},
		GetPRCommentsFunc: func(token, owner, repo string, prNumber int) ([]github.PRComment, error) {
			return existingComments, nil
		},
	}

	reviewCallCount := 0
	mockSmartLLM := &MockLLMClient{
		GetReviewFunc: func(prompt string) (string, int32, int32, int32, error) {
			reviewCallCount++
			// Verify that the prompt contains existing comments
			assert.Contains(t, prompt, "=== EXISTING COMMENTS (1 total) ===")
			assert.Contains(t, prompt, "This function is missing error handling")
			assert.Contains(t, prompt, "AVOID DUPLICATING EXISTING FEEDBACK")

			// Return a different comment that doesn't duplicate the existing one
			return `[{"file_path":"app.go","line_number":20,"comment_body":"Consider adding unit tests for this function"}]`, 0, 0, 0, nil
		},
	}

	mockFastLLM := &MockLLMClient{
		GetReviewFunc: func(prompt string) (string, int32, int32, int32, error) {
			return `{"RC-1":"MEDIUM"}`, 0, 0, 0, nil
		},
	}

	service := NewService(mockGithub, mockSmartLLM, mockFastLLM)
	config := PerformReviewConfig{NRequests: 1, GitHub: true, Testing: true}

	// Act
	result, err := service.PerformReview(config)

	// Assert
	assert.NoError(t, err)
	assert.Equal(t, 1, reviewCallCount, "GetReview should be called once")

	// Should have one new comment + 1 summary = 2 total
	assert.Len(t, result.Comments, 2, "Should have 1 new comment + 1 summary")
	assert.Equal(t, "app.go", result.Comments[0].FilePath)
	assert.Equal(t, 20, result.Comments[0].LineNumber)
	assert.Contains(t, result.Comments[0].CommentBody, "Consider adding unit tests")
}

func TestPerformReview_WithToolsPreviousComments(t *testing.T) {
	// Arrange - simulate a scenario where the tool previously made comments
	existingComments := []github.PRComment{
		{
			ID:        1,
			Body:      "Previous AI comment: This function lacks error handling",
			Path:      "app.go",
			Line:      10,
			User:      github.User{Login: "ai-bot"}, // Tool's own comment
			CreatedAt: parseTime("2023-01-01T09:00:00Z"),
		},
		{
			ID:        2,
			Body:      "Human reviewer: Looks good overall",
			User:      github.User{Login: "human-reviewer"},
			CreatedAt: parseTime("2023-01-01T10:00:00Z"),
		},
	}

	mockGithub := &MockGithubClient{
		GetReviewPRFunc: func(token, owner, repo string, prNumber int) (github.PR, error) {
			return github.PR{
				Head: struct {
					SHA string `json:"sha"`
				}{SHA: "sha123"},
			}, nil
		},
		GetPRDiffFunc: func(token, owner, repo string, prNumber int) (string, error) {
			return "diff", nil
		},
		GetPRCommentsFunc: func(token, owner, repo string, prNumber int) ([]github.PRComment, error) {
			return existingComments, nil
		},
		GetCurrentUserFunc: func(token string) (github.User, error) {
			return github.User{Login: "ai-bot"}, nil
		},
	}

	reviewCallCount := 0
	mockSmartLLM := &MockLLMClient{
		GetReviewFunc: func(prompt string) (string, int32, int32, int32, error) {
			reviewCallCount++
			// Verify that the prompt contains both other reviewers' comments and tool's own previous comments
			assert.Contains(t, prompt, "--- OTHER REVIEWERS' COMMENTS (1) ---")
			assert.Contains(t, prompt, "Human reviewer: Looks good overall")
			assert.Contains(t, prompt, "--- YOUR PREVIOUS COMMENTS (1) ---")
			assert.Contains(t, prompt, "Previous AI comment: This function lacks error handling")
			assert.Contains(t, prompt, "AVOID DUPLICATING EXISTING FEEDBACK")

			// Return a new, different comment
			return `[{"file_path":"app.go","line_number":30,"comment_body":"Consider adding documentation for this new method"}]`, 0, 0, 0, nil
		},
	}

	mockFastLLM := &MockLLMClient{
		GetReviewFunc: func(prompt string) (string, int32, int32, int32, error) {
			return `{"RC-1":"LOW"}`, 0, 0, 0, nil
		},
	}

	service := NewService(mockGithub, mockSmartLLM, mockFastLLM)
	config := PerformReviewConfig{NRequests: 1, GitHub: true, Testing: true}

	// Act
	result, err := service.PerformReview(config)

	// Assert
	assert.NoError(t, err)
	assert.Equal(t, 1, reviewCallCount, "GetReview should be called once")

	// Should have 1 previous tool comment + 1 new comment + 1 summary = 3 total
	assert.Len(t, result.Comments, 3, "Should have 3 comments: 1 previous + 1 new + 1 summary")

	// Find the new comment (not the previous one)
	var newComment *types.LineComment
	for i, comment := range result.Comments {
		if strings.Contains(comment.CommentBody, "Consider adding documentation") {
			newComment = &result.Comments[i]
			break
		}
	}

	assert.NotNil(t, newComment, "Should find the new comment")
	assert.Equal(t, "app.go", newComment.FilePath)
	assert.Equal(t, 30, newComment.LineNumber)
	assert.Contains(t, newComment.CommentBody, "Consider adding documentation")
}

func TestPerformReview_IncludesPreviousToolCommentsInOutput(t *testing.T) {
	// Arrange - the tool has made comments in previous executions
	existingComments := []github.PRComment{
		{
			ID:        1,
			Body:      "Previous AI comment: This function lacks error handling",
			Path:      "app.go",
			Line:      10,
			User:      github.User{Login: "ai-bot"}, // Tool's own comment
			CreatedAt: parseTime("2023-01-01T09:00:00Z"),
		},
		{
			ID:        2,
			Body:      "Previous AI comment: Missing unit tests",
			Path:      "test.go",
			Line:      5,
			User:      github.User{Login: "ai-bot"}, // Tool's own comment
			CreatedAt: parseTime("2023-01-01T10:00:00Z"),
		},
		{
			ID:        3,
			Body:      "Human reviewer: LGTM",
			User:      github.User{Login: "human-reviewer"}, // Other reviewer - should not be included in output
			CreatedAt: parseTime("2023-01-01T11:00:00Z"),
		},
	}

	mockGithub := &MockGithubClient{
		GetReviewPRFunc: func(token, owner, repo string, prNumber int) (github.PR, error) {
			return github.PR{
				Head: struct {
					SHA string `json:"sha"`
				}{SHA: "sha123"},
			}, nil
		},
		GetPRDiffFunc: func(token, owner, repo string, prNumber int) (string, error) {
			return "diff", nil
		},
		GetPRCommentsFunc: func(token, owner, repo string, prNumber int) ([]github.PRComment, error) {
			return existingComments, nil
		},
		GetCurrentUserFunc: func(token string) (github.User, error) {
			return github.User{Login: "ai-bot"}, nil
		},
	}

	mockSmartLLM := &MockLLMClient{
		GetReviewFunc: func(prompt string) (string, int32, int32, int32, error) {
			// Return one new comment
			return `[{"file_path":"app.go","line_number":25,"comment_body":"New AI comment: Consider adding logging"}]`, 0, 0, 0, nil
		},
	}

	mockFastLLM := &MockLLMClient{
		GetReviewFunc: func(prompt string) (string, int32, int32, int32, error) {
			return `{"RC-1":"MEDIUM"}`, 0, 0, 0, nil
		},
	}

	service := NewService(mockGithub, mockSmartLLM, mockFastLLM)
	config := PerformReviewConfig{NRequests: 1, GitHub: true, Testing: true}

	// Act
	result, err := service.PerformReview(config)

	// Assert
	assert.NoError(t, err)

	// Should include 2 previous tool comments + 1 new comment + 1 summary = 4 total
	assert.Len(t, result.Comments, 4, "Should have 4 comments: 2 previous + 1 new + 1 summary")

	// Check that previous tool comments are included
	var previousComments, newComments int
	for _, comment := range result.Comments {
		if strings.Contains(comment.CommentBody, "Previous AI comment") {
			previousComments++
		} else if strings.Contains(comment.CommentBody, "New AI comment") {
			newComments++
		}
	}

	assert.Equal(t, 2, previousComments, "Should have 2 previous tool comments")
	assert.Equal(t, 1, newComments, "Should have 1 new comment")

	// Verify the specific comments are present
	commentBodies := make([]string, len(result.Comments))
	for i, comment := range result.Comments {
		commentBodies[i] = comment.CommentBody
	}

	assert.Contains(t, commentBodies, "Previous AI comment: This function lacks error handling")
	assert.Contains(t, commentBodies, "Previous AI comment: Missing unit tests")
	assert.Contains(t, commentBodies, "New AI comment: Consider adding logging")

	// Human reviewer comment should NOT be included in output
	assert.NotContains(t, commentBodies, "Human reviewer: LGTM")
}

func TestConvertPreviousCommentsToLineComments(t *testing.T) {
	service := NewService(nil, nil, nil)

	t.Run("Converts only tool's own comments", func(t *testing.T) {
		comments := []github.PRComment{
			{
				ID:   1,
				Body: "Tool comment 1",
				Path: "file1.go",
				Line: 10,
				User: github.User{Login: "ai-bot"},
			},
			{
				ID:   2,
				Body: "Human comment",
				Path: "file2.go",
				Line: 20,
				User: github.User{Login: "human-reviewer"},
			},
			{
				ID:   3,
				Body: "Tool comment 2",
				Path: "file3.go",
				Line: 30,
				User: github.User{Login: "ai-bot"},
			},
		}

		result := service.convertPreviousCommentsToLineComments(comments, "ai-bot")

		assert.Len(t, result, 2, "Should convert only ai-bot's comments")
		assert.Equal(t, "Tool comment 1", result[0].CommentBody)
		assert.Equal(t, "file1.go", result[0].FilePath)
		assert.Equal(t, 10, result[0].LineNumber)
		assert.Equal(t, "Tool comment 2", result[1].CommentBody)
		assert.Equal(t, "file3.go", result[1].FilePath)
		assert.Equal(t, 30, result[1].LineNumber)
	})

	t.Run("Handles general PR comments", func(t *testing.T) {
		comments := []github.PRComment{
			{
				ID:   1,
				Body: "General PR comment",
				Path: "", // No specific file
				Line: 0,  // No specific line
				User: github.User{Login: "ai-bot"},
			},
		}

		result := service.convertPreviousCommentsToLineComments(comments, "ai-bot")

		assert.Len(t, result, 1)
		assert.Equal(t, "General PR comment", result[0].CommentBody)
		assert.Equal(t, "GENERAL", result[0].FilePath)
		assert.Equal(t, 0, result[0].LineNumber)
	})
}

func TestGenerateComprehensiveSummary(t *testing.T) {
	mockFastLLM := &MockLLMClient{
		GetReviewFunc: func(prompt string) (string, int32, int32, int32, error) {
			// Verify the prompt contains all the expected sections
			assert.Contains(t, prompt, "=== ALL AI-GENERATED REVIEW COMMENTS ===")
			assert.Contains(t, prompt, "Comment 1:")
			assert.Contains(t, prompt, "File: app.go:10")
			assert.Contains(t, prompt, "Error handling needed")
			assert.Contains(t, prompt, "Comment 2:")
			assert.Contains(t, prompt, "Type: General PR Comment")
			assert.Contains(t, prompt, "Overall looks good")
			assert.Contains(t, prompt, "principal-level full‑stack engineer")
			assert.Contains(t, prompt, "testing summary")
			assert.Contains(t, prompt, "Test Coverage Analysis")
			assert.Contains(t, prompt, "AI-generated review comments")

			return "## Test Coverage Analysis\nMissing unit tests for critical functionality...", 0, 0, 0, nil
		},
	}

	service := NewService(nil, nil, mockFastLLM)

	comments := []types.LineComment{
		{
			FilePath:    "app.go",
			LineNumber:  10,
			CommentBody: "Error handling needed",
			Importance:  "CRITICAL",
		},
		{
			FilePath:    "GENERAL",
			LineNumber:  0,
			CommentBody: "Overall looks good",
			Importance:  "LOW",
		},
	}

	summary, err := service.generateComprehensiveSummary(PerformReviewConfig{}, comments, "PR body", "diff content")

	assert.NoError(t, err)
	assert.Contains(t, summary, "Test Coverage Analysis")
	assert.Contains(t, summary, "Missing unit tests")
}

func TestPerformReview_WithComprehensiveSummary(t *testing.T) {
	// Arrange - PR with existing tool comments
	existingComments := []github.PRComment{
		{
			ID:        1,
			Body:      "Previous comment: Add error handling",
			Path:      "app.go",
			Line:      10,
			User:      github.User{Login: "ai-bot"},
			CreatedAt: parseTime("2023-01-01T09:00:00Z"),
		},
	}

	mockGithub := &MockGithubClient{
		GetReviewPRFunc: func(token, owner, repo string, prNumber int) (github.PR, error) {
			return github.PR{
				Head: struct {
					SHA string `json:"sha"`
				}{SHA: "sha123"},
				Body: "Test PR body",
			}, nil
		},
		GetPRDiffFunc: func(token, owner, repo string, prNumber int) (string, error) {
			return "diff content", nil
		},
		GetPRCommentsFunc: func(token, owner, repo string, prNumber int) ([]github.PRComment, error) {
			return existingComments, nil
		},
		GetCurrentUserFunc: func(token string) (github.User, error) {
			return github.User{Login: "ai-bot"}, nil
		},
	}

	smartCallCount := 0
	mockSmartLLM := &MockLLMClient{
		GetReviewFunc: func(prompt string) (string, int32, int32, int32, error) {
			smartCallCount++
			return `[{"file_path":"app.go","line_number":20,"comment_body":"New comment: Add unit tests"}]`, 0, 0, 0, nil
		},
	}

	fastCallCount := 0
	mockFastLLM := &MockLLMClient{
		GetReviewFunc: func(prompt string) (string, int32, int32, int32, error) {
			fastCallCount++
			if strings.Contains(prompt, "comprehensive summary") || strings.Contains(prompt, "testing summary") {
				// This is the summary generation call
				return "## Test Coverage Analysis\nPR has 2 testing-related concerns that need attention...", 0, 0, 0, nil
			}
			// This is the classification call
			return `{"RC-1":"MEDIUM"}`, 0, 0, 0, nil
		},
	}

	service := NewService(mockGithub, mockSmartLLM, mockFastLLM)
	config := PerformReviewConfig{NRequests: 1, GitHub: true, Testing: true}

	// Act
	result, err := service.PerformReview(config)

	// Assert
	assert.NoError(t, err)
	assert.Equal(t, 1, smartCallCount, "Smart LLM should be called once for review")
	assert.Equal(t, 2, fastCallCount, "Fast LLM should be called twice: classification + summary")

	// Should have: 1 previous + 1 new + 1 summary = 3 total
	assert.Len(t, result.Comments, 3, "Should have 3 comments: 1 previous + 1 new + 1 summary")

	// Check for summary comment
	var summaryComment *types.LineComment
	for i, comment := range result.Comments {
		if comment.FilePath == "SUMMARY" {
			summaryComment = &result.Comments[i]
			break
		}
	}

	assert.NotNil(t, summaryComment, "Should have a summary comment")
	assert.Equal(t, "SUMMARY", summaryComment.FilePath)
	assert.Equal(t, 0, summaryComment.LineNumber)
	assert.Contains(t, summaryComment.CommentBody, "Test Coverage Analysis")
	assert.Contains(t, summaryComment.CommentBody, "testing-related concerns")
}

func TestParseMarkdownResponse(t *testing.T) {
	service := NewService(nil, nil, nil)

	// Sample markdown content similar to what was in 22346-output.txt
	markdownContent := `File: frontend/react/src/components/roomlist/HomepagePaginatedRoomlist/HomepagePaginatedRoomlist.test.tsx:28
Rationale: The primary change in HomepagePaginatedRoomlist.tsx is the conditional rendering of SearchResultsHeader when search keywords are present.
Action: Add an integration test to verify that providing keywords via UrlState correctly renders the SearchResultsHeader.

File: frontend/react/src/components/roomlist/SearchResultsHeader/SearchResultsHeader.test.tsx:194
Rationale: The component SearchResultsHeader introduces new logic to display a specific message when there are no results.
Action: Add a dedicated unit test for the SrchEvlv variant that simulates this scenario.`

	comments, err := service.ParseMarkdownResponse(markdownContent)

	assert.NoError(t, err)
	assert.Len(t, comments, 2)

	// Check first comment
	assert.Equal(t, "frontend/react/src/components/roomlist/HomepagePaginatedRoomlist/HomepagePaginatedRoomlist.test.tsx", comments[0].FilePath)
	assert.Equal(t, 28, comments[0].LineNumber)
	assert.Contains(t, comments[0].CommentBody, "Rationale:")
	assert.Contains(t, comments[0].CommentBody, "conditional rendering of SearchResultsHeader")

	// Check second comment
	assert.Equal(t, "frontend/react/src/components/roomlist/SearchResultsHeader/SearchResultsHeader.test.tsx", comments[1].FilePath)
	assert.Equal(t, 194, comments[1].LineNumber)
	assert.Contains(t, comments[1].CommentBody, "Rationale:")
	assert.Contains(t, comments[1].CommentBody, "SrchEvlv variant")
}

func TestPerformReview_NoSummaryWhenNotInTestingMode(t *testing.T) {
	// Arrange
	mockGithub := &MockGithubClient{
		GetReviewPRFunc: func(token, owner, repo string, prNumber int) (github.PR, error) {
			return github.PR{}, nil
		},
		GetPRDiffFunc: func(token, owner, repo string, prNumber int) (string, error) {
			return "diff", nil
		},
	}

	mockSmartLLM := &MockLLMClient{
		GetReviewFunc: func(prompt string) (string, int32, int32, int32, error) {
			return `[{"file_path":"app.go","line_number":10,"comment_body":"Add error handling"}]`, 0, 0, 0, nil
		},
	}

	summaryCallCount := 0
	mockFastLLM := &MockLLMClient{
		GetReviewFunc: func(prompt string) (string, int32, int32, int32, error) {
			if strings.Contains(prompt, "comprehensive summary") || strings.Contains(prompt, "testing summary") {
				summaryCallCount++
				return "This should not be called", 0, 0, 0, nil
			}
			// Classification call
			return `{"RC-1":"MEDIUM"}`, 0, 0, 0, nil
		},
	}

	service := NewService(mockGithub, mockSmartLLM, mockFastLLM)
	config := PerformReviewConfig{Testing: false} // Not in testing mode

	// Act
	result, err := service.PerformReview(config)

	// Assert
	assert.NoError(t, err)
	assert.Equal(t, 0, summaryCallCount, "Summary should not be generated when Testing=false")

	// Should have only 1 comment (no summary)
	assert.Len(t, result.Comments, 1, "Should have 1 comment without summary")
	assert.Equal(t, "app.go", result.Comments[0].FilePath)

	// Verify no SUMMARY comment
	for _, comment := range result.Comments {
		assert.NotEqual(t, "SUMMARY", comment.FilePath, "Should not have SUMMARY comment when Testing=false")
	}
}

// ============================================================================
// Tests for review_helpers.go extracted functions
// ============================================================================

func TestFetchPRData_Success(t *testing.T) {
	// Arrange
	mockGithub := &MockGithubClient{
		GetReviewPRFunc: func(token, owner, repo string, prNumber int) (github.PR, error) {
			return github.PR{
				Number: 123,
				Title:  "Test PR",
				Body:   "Test body",
				Head: struct {
					SHA string `json:"sha"`
				}{SHA: "abc123"},
			}, nil
		},
		GetPRFilesFunc: func(token, owner, repo string, prNumber int) ([]github.PRFile, error) {
			return []github.PRFile{
				{Filename: "main.go", Status: "modified"},
			}, nil
		},
		GetFileContentFunc: func(token, owner, repo, path, ref string) (string, error) {
			return "package main", nil
		},
		GetPRDiffFunc: func(token, owner, repo string, prNumber int) (string, error) {
			return "+added line\n-removed line", nil
		},
	}

	service := NewService(mockGithub, nil, nil)
	ctx := context.Background()
	cfg := PerformReviewConfig{
		Token:    "token",
		Owner:    "owner",
		RepoName: "repo",
		PRNumber: 123,
	}

	// Act
	data, err := service.fetchPRData(ctx, cfg)

	// Assert
	assert.NoError(t, err)
	assert.NotNil(t, data)
	assert.Equal(t, 123, data.PR.Number)
	assert.Equal(t, "Test PR", data.PR.Title)
	assert.Equal(t, "+added line\n-removed line", data.Diff)
	assert.NotEmpty(t, data.FileContext)
}

func TestFetchPRData_PRNotFound(t *testing.T) {
	// Arrange
	mockGithub := &MockGithubClient{
		GetReviewPRFunc: func(token, owner, repo string, prNumber int) (github.PR, error) {
			return github.PR{}, fmt.Errorf("PR not found")
		},
	}

	service := NewService(mockGithub, nil, nil)
	ctx := context.Background()
	cfg := PerformReviewConfig{
		Token:    "token",
		Owner:    "owner",
		RepoName: "repo",
		PRNumber: 999,
	}

	// Act
	data, err := service.fetchPRData(ctx, cfg)

	// Assert
	assert.Error(t, err)
	assert.Nil(t, data)
	assert.Contains(t, err.Error(), "error fetching PR details")
}

func TestFetchPRData_DiffFetchError(t *testing.T) {
	// Arrange
	mockGithub := &MockGithubClient{
		GetReviewPRFunc: func(token, owner, repo string, prNumber int) (github.PR, error) {
			return github.PR{Number: 123}, nil
		},
		GetPRFilesFunc: func(token, owner, repo string, prNumber int) ([]github.PRFile, error) {
			return []github.PRFile{}, nil
		},
		GetPRDiffFunc: func(token, owner, repo string, prNumber int) (string, error) {
			return "", fmt.Errorf("failed to fetch diff")
		},
	}

	service := NewService(mockGithub, nil, nil)
	ctx := context.Background()
	cfg := PerformReviewConfig{
		Token:    "token",
		Owner:    "owner",
		RepoName: "repo",
		PRNumber: 123,
	}

	// Act
	data, err := service.fetchPRData(ctx, cfg)

	// Assert
	assert.Error(t, err)
	assert.Nil(t, data)
	assert.Contains(t, err.Error(), "error fetching PR diff")
}

func TestFetchPRData_WithGitHubComments(t *testing.T) {
	// Arrange
	existingComments := []github.PRComment{
		{
			ID:   1,
			Body: "Looks good!",
			User: github.User{Login: "reviewer1"},
		},
	}

	mockGithub := &MockGithubClient{
		GetReviewPRFunc: func(token, owner, repo string, prNumber int) (github.PR, error) {
			return github.PR{Number: 123}, nil
		},
		GetPRFilesFunc: func(token, owner, repo string, prNumber int) ([]github.PRFile, error) {
			return []github.PRFile{}, nil
		},
		GetPRDiffFunc: func(token, owner, repo string, prNumber int) (string, error) {
			return "diff", nil
		},
		GetPRCommentsFunc: func(token, owner, repo string, prNumber int) ([]github.PRComment, error) {
			return existingComments, nil
		},
		GetCurrentUserFunc: func(token string) (github.User, error) {
			return github.User{Login: "ai-bot"}, nil
		},
	}

	service := NewService(mockGithub, nil, nil)
	ctx := context.Background()
	cfg := PerformReviewConfig{
		Token:    "token",
		Owner:    "owner",
		RepoName: "repo",
		PRNumber: 123,
		GitHub:   true, // Enable GitHub comment fetching
	}

	// Act
	data, err := service.fetchPRData(ctx, cfg)

	// Assert
	assert.NoError(t, err)
	assert.NotNil(t, data)
	assert.Len(t, data.ExistingComments, 1)
	assert.Equal(t, "ai-bot", data.CurrentUser.Login)
	assert.Contains(t, data.PreviousCommentsContext, "Looks good!")
}

func TestBuildPrompt_StandardReview(t *testing.T) {
	service := NewService(nil, nil, nil)

	data := &PRData{
		PR: github.PR{
			Body: "PR description",
		},
		FileContext:             "file context here",
		Diff:                    "diff content",
		PreviousCommentsContext: "no comments",
	}

	cfg := PerformReviewConfig{
		Testing:      false,
		CustomPrompt: "",
	}

	// Act
	prompt := service.buildPrompt(cfg, data)

	// Assert
	assert.NotEmpty(t, prompt)
	// Standard review prompt includes file context, diff, and previous comments
	assert.Contains(t, prompt, "file context here")
	assert.Contains(t, prompt, "diff content")
	assert.Contains(t, prompt, "no comments")
	assert.Contains(t, prompt, "staff engineer") // Part of the standard review prompt
}

func TestBuildPrompt_TestingMode(t *testing.T) {
	service := NewService(nil, nil, nil)

	data := &PRData{
		PR: github.PR{
			Body: "PR description",
		},
		FileContext:             "file context",
		Diff:                    "diff",
		PreviousCommentsContext: "no comments",
	}

	cfg := PerformReviewConfig{
		Testing:      true,
		CustomPrompt: "",
	}

	// Act
	prompt := service.buildPrompt(cfg, data)

	// Assert
	assert.NotEmpty(t, prompt)
	// Testing mode prompt should include testing-specific instructions
	assert.Contains(t, prompt, "test")
}

func TestBuildPrompt_CustomPrompt(t *testing.T) {
	service := NewService(nil, nil, nil)

	data := &PRData{
		PR: github.PR{
			Body: "PR description",
		},
		FileContext:             "file context",
		Diff:                    "diff",
		PreviousCommentsContext: "no comments",
	}

	cfg := PerformReviewConfig{
		CustomPrompt: "My custom question about the code",
	}

	// Act
	prompt := service.buildPrompt(cfg, data)

	// Assert
	assert.NotEmpty(t, prompt)
	assert.Contains(t, prompt, "My custom question about the code")
}

func TestRunPrompts_HeterogeneousPrompts(t *testing.T) {
	var mu sync.Mutex
	seenContents := map[string]bool{}
	mockSmartLLM := &MockLLMClient{
		GetReviewFunc: func(prompt string) (string, int32, int32, int32, error) {
			mu.Lock()
			seenContents[prompt] = true
			mu.Unlock()
			// Echo which prompt produced each comment so we can verify all three ran.
			return fmt.Sprintf(`[{"file_path":"%s.go","line_number":1,"comment_body":"from %s"}]`, prompt, prompt), 10, 5, 15, nil
		},
	}

	service := NewService(&MockGithubClient{}, mockSmartLLM, nil)
	ctx := context.Background()
	cfg := PerformReviewConfig{Fast: false}

	prompts := []Prompt{
		{Name: "security", Content: "security"},
		{Name: "testing", Content: "testing"},
		{Name: "correctness", Content: "correctness"},
	}

	result := service.runPrompts(ctx, cfg, prompts, service.parseAIResponse)

	assert.Equal(t, int64(3), result.SuccessCount)
	assert.Len(t, result.Comments, 3)
	assert.True(t, seenContents["security"], "security prompt should have been sent")
	assert.True(t, seenContents["testing"], "testing prompt should have been sent")
	assert.True(t, seenContents["correctness"], "correctness prompt should have been sent")
}

func TestHandlePostReviewProcessing_WithClassification(t *testing.T) {
	mockFastLLM := &MockLLMClient{
		GetReviewFunc: func(prompt string) (string, int32, int32, int32, error) {
			if strings.Contains(prompt, "testing summary") || strings.Contains(prompt, "comprehensive summary") {
				return "## Summary\nThis PR needs attention.", 0, 0, 0, nil
			}
			// Classification response
			return `{"RC-1":"CRITICAL","RC-2":"LOW"}`, 0, 0, 0, nil
		},
	}

	service := NewService(nil, nil, mockFastLLM)
	ctx := context.Background()

	cfg := PerformReviewConfig{
		Testing: true,
	}

	data := &PRData{
		PR: github.PR{
			Body: "Test PR",
		},
		Diff:             "diff content",
		FileContext:      "file context",
		ExistingComments: []github.PRComment{},
		CurrentUser:      github.User{Login: ""},
	}

	comments := []types.LineComment{
		{FilePath: "main.go", LineNumber: 10, CommentBody: "Fix this bug"},
		{FilePath: "utils.go", LineNumber: 20, CommentBody: "Consider refactoring"},
	}

	// Act
	result, err := service.handlePostReviewProcessing(ctx, cfg, data, comments)

	// Assert
	assert.NoError(t, err)
	assert.NotNil(t, result)
	// Should have 2 original comments + 1 summary
	assert.Len(t, result, 3)

	// Check that comments are classified
	assert.Equal(t, "CRITICAL", result[0].Importance)
	assert.Equal(t, "LOW", result[1].Importance)

	// Check summary exists
	var hasSummary bool
	for _, c := range result {
		if c.FilePath == "SUMMARY" {
			hasSummary = true
			assert.Contains(t, c.CommentBody, "Summary")
			break
		}
	}
	assert.True(t, hasSummary, "Should have a summary comment")
}

func TestHandlePostReviewProcessing_WithPreviousToolComments(t *testing.T) {
	mockFastLLM := &MockLLMClient{
		GetReviewFunc: func(prompt string) (string, int32, int32, int32, error) {
			if strings.Contains(prompt, "testing summary") || strings.Contains(prompt, "comprehensive summary") {
				return "## Summary", 0, 0, 0, nil
			}
			return `{"RC-1":"MEDIUM"}`, 0, 0, 0, nil
		},
	}

	service := NewService(nil, nil, mockFastLLM)
	ctx := context.Background()

	cfg := PerformReviewConfig{
		Testing: true,
	}

	data := &PRData{
		PR: github.PR{
			Body: "Test PR",
		},
		Diff:        "diff content",
		FileContext: "file context",
		ExistingComments: []github.PRComment{
			{
				ID:   1,
				Body: "Previous tool comment",
				Path: "old.go",
				Line: 5,
				User: github.User{Login: "ai-bot"},
			},
		},
		CurrentUser: github.User{Login: "ai-bot"},
	}

	newComments := []types.LineComment{
		{FilePath: "new.go", LineNumber: 10, CommentBody: "New comment"},
	}

	// Act
	result, err := service.handlePostReviewProcessing(ctx, cfg, data, newComments)

	// Assert
	assert.NoError(t, err)
	assert.NotNil(t, result)
	// Should have 1 previous comment + 1 new comment + 1 summary = 3
	assert.Len(t, result, 3)

	// Check that previous comment is included
	var hasPreviousComment bool
	for _, c := range result {
		if c.CommentBody == "Previous tool comment" {
			hasPreviousComment = true
			break
		}
	}
	assert.True(t, hasPreviousComment, "Should include previous tool comments")
}

func TestHandlePostReviewProcessing_NoSummaryWhenNotTesting(t *testing.T) {
	summaryCallCount := 0
	mockFastLLM := &MockLLMClient{
		GetReviewFunc: func(prompt string) (string, int32, int32, int32, error) {
			if strings.Contains(prompt, "testing summary") || strings.Contains(prompt, "comprehensive summary") {
				summaryCallCount++
				return "## Summary", 0, 0, 0, nil
			}
			return `{"RC-1":"MEDIUM"}`, 0, 0, 0, nil
		},
	}

	service := NewService(nil, nil, mockFastLLM)
	ctx := context.Background()

	cfg := PerformReviewConfig{
		Testing: false, // Not in testing mode
	}

	data := &PRData{
		PR: github.PR{
			Body: "Test PR",
		},
		Diff:             "diff content",
		FileContext:      "file context",
		ExistingComments: []github.PRComment{},
		CurrentUser:      github.User{Login: ""},
	}

	comments := []types.LineComment{
		{FilePath: "main.go", LineNumber: 10, CommentBody: "Fix this"},
	}

	// Act
	result, err := service.handlePostReviewProcessing(ctx, cfg, data, comments)

	// Assert
	assert.NoError(t, err)
	assert.Equal(t, 0, summaryCallCount, "Summary should not be generated when not in testing mode")

	// Should only have 1 comment (no summary)
	assert.Len(t, result, 1)

	// Verify no SUMMARY comment
	for _, c := range result {
		assert.NotEqual(t, "SUMMARY", c.FilePath)
	}
}

func TestHandlePostReviewProcessing_SkipsClassificationForCustomPrompt(t *testing.T) {
	classificationCallCount := 0
	mockFastLLM := &MockLLMClient{
		GetReviewFunc: func(prompt string) (string, int32, int32, int32, error) {
			if strings.Contains(prompt, "RC-") || strings.Contains(prompt, "CRITICAL") {
				classificationCallCount++
			}
			return `{"RC-1":"MEDIUM"}`, 0, 0, 0, nil
		},
	}

	service := NewService(nil, nil, mockFastLLM)
	ctx := context.Background()

	cfg := PerformReviewConfig{
		Testing:      false,
		CustomPrompt: "My custom question", // Custom prompt mode
	}

	data := &PRData{
		PR: github.PR{
			Body: "Test PR",
		},
		Diff:             "diff content",
		FileContext:      "file context",
		ExistingComments: []github.PRComment{},
		CurrentUser:      github.User{Login: ""},
	}

	comments := []types.LineComment{
		{FilePath: "main.go", LineNumber: 10, CommentBody: "Answer to custom prompt"},
	}

	// Act
	result, err := service.handlePostReviewProcessing(ctx, cfg, data, comments)

	// Assert
	assert.NoError(t, err)
	assert.Equal(t, 0, classificationCallCount, "Classification should be skipped for custom prompts")
	assert.Len(t, result, 1)
}

func TestGetPRContext_TestingModeFlag(t *testing.T) {
	t.Run("Fetches test files when testing mode is true", func(t *testing.T) {
		fileContentCallCount := 0
		filesPaths := []string{}

		mockGithub := &MockGithubClient{
			GetPRFilesFunc: func(token, owner, repo string, prNumber int) ([]github.PRFile, error) {
				return []github.PRFile{
					{Filename: "app.go", Status: "modified"},
				}, nil
			},
			GetFileContentFunc: func(token, owner, repo, path, ref string) (string, error) {
				fileContentCallCount++
				filesPaths = append(filesPaths, path)
				return fmt.Sprintf("content of %s", path), nil
			},
		}

		service := NewService(mockGithub, nil, nil)
		pr := github.PR{
			Base: struct {
				Ref string `json:"ref"`
			}{Ref: "main"},
		}

		// Act with testing = true and includeFileContents = true
		context, fileContents, err := service.getPRContext("token", "owner", "repo", pr, 1, true, true, ContextDefinition{})

		// Assert
		assert.NoError(t, err)
		assert.NotEmpty(t, context)
		assert.NotEmpty(t, fileContents)

		// Should have fetched both the main file and test file
		assert.GreaterOrEqual(t, fileContentCallCount, 2, "Should fetch at least main file and test file")
		assert.Contains(t, filesPaths, "app.go", "Should fetch main file")
		// Check if any test file was attempted (app_test.go or other patterns)
		hasTestFile := false
		for _, path := range filesPaths {
			if strings.Contains(path, "_test.go") || strings.Contains(path, ".test.") {
				hasTestFile = true
				break
			}
		}
		assert.True(t, hasTestFile, "Should attempt to fetch test files")
	})

	t.Run("Skips test files when testing mode is false", func(t *testing.T) {
		fileContentCallCount := 0
		filesPaths := []string{}

		mockGithub := &MockGithubClient{
			GetPRFilesFunc: func(token, owner, repo string, prNumber int) ([]github.PRFile, error) {
				return []github.PRFile{
					{Filename: "app.go", Status: "modified"},
				}, nil
			},
			GetFileContentFunc: func(token, owner, repo, path, ref string) (string, error) {
				fileContentCallCount++
				filesPaths = append(filesPaths, path)
				return fmt.Sprintf("content of %s", path), nil
			},
		}

		service := NewService(mockGithub, nil, nil)
		pr := github.PR{
			Base: struct {
				Ref string `json:"ref"`
			}{Ref: "main"},
		}

		// Act with testing = false and includeFileContents = true
		context, fileContents, err := service.getPRContext("token", "owner", "repo", pr, 1, false, true, ContextDefinition{})

		// Assert
		assert.NoError(t, err)
		assert.NotEmpty(t, context)
		assert.NotEmpty(t, fileContents)

		// Should have fetched only the main file, not test files
		assert.Equal(t, 1, fileContentCallCount, "Should fetch only main file when testing=false")
		assert.Contains(t, filesPaths, "app.go", "Should fetch main file")

		// Verify no test files were fetched
		for _, path := range filesPaths {
			assert.NotContains(t, path, "_test.go", "Should not fetch Go test files")
			assert.NotContains(t, path, ".test.", "Should not fetch test files")
		}
	})

	t.Run("Does not store file contents when includeFileContents is false", func(t *testing.T) {
		mockGithub := &MockGithubClient{
			GetPRFilesFunc: func(token, owner, repo string, prNumber int) ([]github.PRFile, error) {
				return []github.PRFile{
					{Filename: "app.go", Status: "modified"},
				}, nil
			},
			GetFileContentFunc: func(token, owner, repo, path, ref string) (string, error) {
				return "content of file", nil
			},
		}

		service := NewService(mockGithub, nil, nil)
		pr := github.PR{
			Base: struct {
				Ref string `json:"ref"`
			}{Ref: "main"},
		}

		// Act with includeFileContents = false
		context, fileContents, err := service.getPRContext("token", "owner", "repo", pr, 1, false, false, ContextDefinition{})

		// Assert
		assert.NoError(t, err)
		assert.NotEmpty(t, context, "Should still return context string")
		assert.Nil(t, fileContents, "Should not store file contents when includeFileContents=false")
	})
}

func TestFetchPRInputsReportsWhetherThePRIsMerged(t *testing.T) {
	for name, mergedAt := range map[string]time.Time{"merged": time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC), "open": {}} {
		t.Run(name, func(t *testing.T) {
			svc := NewService(&MockGithubClient{
				GetReviewPRFunc: func(string, string, string, int) (github.PR, error) {
					return github.PR{MergedAt: mergedAt}, nil
				},
				GetPRDiffFunc: func(string, string, string, int) (string, error) { return "diff", nil },
			}, &MockLLMClient{}, nil)

			result, err := svc.FetchPRInputs(context.Background(), PerformReviewConfig{Owner: "acme", RepoName: "example", PRNumber: 1})

			require.NoError(t, err)
			assert.Equal(t, !mergedAt.IsZero(), result.Merged)
		})
	}
}

type costedLLM struct{ *MockLLMClient }

func (c costedLLM) GetReviewWithCost(prompt string) (string, int32, int32, int32, float64, error) {
	content, in, out, total, err := c.GetReview(prompt)
	return content, in, out, total, 0.42, err
}

func TestRunPromptsRecordsProviderReportedCost(t *testing.T) {
	var mu sync.Mutex
	var terminal []ProviderAttemptEvent
	observer := func(event ProviderAttemptEvent) error {
		mu.Lock()
		defer mu.Unlock()
		if event.Status == "completed" {
			terminal = append(terminal, event)
		}
		return nil
	}
	reply := func(string) (string, int32, int32, int32, error) {
		return `[{"file_path":"main.go","line_number":1,"comment_body":"ok"}]`, 11, 7, 18, nil
	}
	service := NewService(&MockGithubClient{}, costedLLM{&MockLLMClient{GetReviewFunc: reply}}, nil)
	result := service.runPrompts(context.Background(), PerformReviewConfig{AttemptObserver: observer}, []Prompt{
		{Name: "a", Content: "a"}, {Name: "b", Content: "b"},
	}, service.parseAIResponse)

	assert.Equal(t, int64(2), result.SuccessCount)
	assert.Len(t, terminal, 2)
	for _, event := range terminal {
		assert.Equal(t, 0.42, event.CostUSD)
		assert.Equal(t, int64(11), event.InputTokens)
	}
}
