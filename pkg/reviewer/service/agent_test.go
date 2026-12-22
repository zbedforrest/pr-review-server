package service

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"pr-review-server/pkg/reviewer/tickets"
	"pr-review-server/pkg/reviewer/types"
)

// fakeProcess implements SpawnedProcess by replaying a canned stdout buffer.
type fakeProcess struct {
	stdout    *bytes.Buffer
	stderr    *bytes.Buffer
	waitErr   error
	killed    bool
	killCh    chan struct{}
	exitAfter time.Duration
}

func (f *fakeProcess) Stdout() io.Reader { return f.stdout }
func (f *fakeProcess) Stderr() io.Reader { return f.stderr }
func (f *fakeProcess) Wait() error {
	if f.exitAfter > 0 {
		select {
		case <-time.After(f.exitAfter):
		case <-f.killCh:
		}
	}
	return f.waitErr
}
func (f *fakeProcess) Kill() error {
	f.killed = true
	close(f.killCh)
	return nil
}

// skipIfNoGit skips tests that need a working git binary (the clone step).
func skipIfNoGit(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not on PATH")
	}
}

// setupLocalBareRepo creates a tiny local bare repo with a couple of commits
// and a fake "pull/1/head" ref so cloneForAgent can exercise its real codepath
// without hitting the network.
func setupLocalBareRepo(t *testing.T) (bareURL string, commitSHA string) {
	t.Helper()
	skipIfNoGit(t)

	srcDir := t.TempDir()
	run := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v (%s)", args, err, out)
		}
	}

	run(srcDir, "init", "-q", "-b", "main", ".")
	if err := os.WriteFile(filepath.Join(srcDir, "hello.txt"), []byte("hi"), 0o644); err != nil {
		t.Fatal(err)
	}
	run(srcDir, "add", ".")
	run(srcDir, "commit", "-q", "-m", "initial")
	run(srcDir, "checkout", "-q", "-b", "featbranch")
	if err := os.WriteFile(filepath.Join(srcDir, "change.txt"), []byte("new"), 0o644); err != nil {
		t.Fatal(err)
	}
	run(srcDir, "add", ".")
	run(srcDir, "commit", "-q", "-m", "pr commit")
	// Push the feat branch to a bare repo under the `refs/pull/1/head` ref so
	// the cloneForAgent `git fetch origin pull/1/head:pr-1` step succeeds.
	bare := t.TempDir()
	run(bare, "init", "-q", "--bare", ".")
	run(srcDir, "push", "-q", bare, "main:main")
	run(srcDir, "push", "-q", bare, "featbranch:refs/pull/1/head")

	// Resolve the commit SHA of the feat branch tip.
	cmd := exec.Command("git", "rev-parse", "featbranch")
	cmd.Dir = srcDir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("rev-parse: %v (%s)", err, out)
	}
	sha := strings.TrimSpace(string(out))
	return bare, sha
}

// Canned stream-json events used by the happy-path test.
const fakeStream = `{"type":"system","subtype":"init"}
{"type":"assistant","message":{"content":[{"type":"text","text":"Let me read the code."},{"type":"tool_use","name":"Read","input":{"path":"foo.go"}}]}}
{"type":"user","message":{"content":[{"type":"tool_result","content":"package foo\n"}]}}
{"type":"assistant","message":{"content":[{"type":"text","text":"Final markdown output goes here."}]}}
{"type":"result","result":"# Agent verdict\n\nLooks good. Approve.\n"}
`

func TestParseAgentStream_FailedToolResultsDoNotCountAsToolCalls(t *testing.T) {
	stream := `{"type":"system","subtype":"init"}
{"type":"assistant","message":{"content":[{"type":"tool_use","id":"toolu_01","name":"Bash","input":{"command":"git diff"}}]}}
{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_01","is_error":true,"content":"bwrap: loopback: Failed RTM_NEWADDR"}]}}
{"type":"assistant","parent_tool_use_id":"toolu_02","message":{"content":[{"type":"tool_use","id":"toolu_03","name":"Read","input":{}}]}}
{"type":"user","parent_tool_use_id":"toolu_02","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_03","content":"sub-agent read"}]}}
{"type":"assistant","message":{"content":[{"type":"text","text":"[]"}]}}
{"type":"result","result":"[]"}
`
	proc := &fakeProcess{stdout: bytes.NewBufferString(stream), stderr: &bytes.Buffer{}, killCh: make(chan struct{})}
	res, err := parseAgentStream(proc, &bytes.Buffer{}, 10)
	if err != nil {
		t.Fatalf("parseAgentStream: %v", err)
	}
	if res.toolCalls != 0 {
		t.Fatalf("tool calls = %d, want 0 (errored result and sub-agent result must not count)", res.toolCalls)
	}
}

// TestParseAgentStream_HappyPath exercises the stream parser directly with a
// canned stream-json payload.
func TestParseAgentStream_HappyPath(t *testing.T) {
	proc := &fakeProcess{
		stdout: bytes.NewBufferString(fakeStream),
		stderr: &bytes.Buffer{},
		killCh: make(chan struct{}),
	}
	var logBuf bytes.Buffer
	res, err := parseAgentStream(proc, &logBuf, 10)
	if err != nil {
		t.Fatalf("parseAgentStream: %v", err)
	}
	if got, want := res.assistantTurns, 2; got != want {
		t.Errorf("turns: got %d want %d", got, want)
	}
	if got, want := res.toolCalls, 1; got != want {
		t.Errorf("tool calls: got %d want %d", got, want)
	}
	if !strings.Contains(res.finalOutput, "Approve") {
		t.Errorf("final output missing: %q", res.finalOutput)
	}
	if !bytes.Contains(logBuf.Bytes(), []byte(`"type":"result"`)) {
		t.Error("log file missing result event")
	}
}

// TestParseAgentStream_MaxTurnsKills — exceeds cap, parser kills the proc.
func TestParseAgentStream_MaxTurnsKills(t *testing.T) {
	// Five assistant messages; max turns is 3.
	stream := strings.Repeat(`{"type":"assistant","message":{"content":[{"type":"text","text":"x"}]}}`+"\n", 5)
	proc := &fakeProcess{
		stdout: bytes.NewBufferString(stream),
		stderr: &bytes.Buffer{},
		killCh: make(chan struct{}),
	}
	var logBuf bytes.Buffer
	_, err := parseAgentStream(proc, &logBuf, 3)
	if err == nil {
		t.Fatal("expected max-turns error")
	}
	if !strings.Contains(err.Error(), "max-turns") {
		t.Errorf("error should mention max-turns: %v", err)
	}
	if !proc.killed {
		t.Error("expected proc to be killed")
	}
}

// fakeSpawner returns a canned process regardless of the command.
type fakeSpawner struct {
	proc     *fakeProcess
	name     string
	args     []string
	dir      string
	spawnErr error
}

func (s *fakeSpawner) Spawn(ctx context.Context, name string, args []string, dir string) (SpawnedProcess, error) {
	s.name = name
	s.args = append([]string(nil), args...)
	s.dir = dir
	return s.proc, s.spawnErr
}

// seedAgentCache pre-populates the clone cache for owner/repo with a clone of
// the local bare repo, so cloneForAgent's cache-hit path runs and never
// touches github.com.
func seedAgentCache(t *testing.T, cloneRoot, owner, repo, bareURL string) {
	t.Helper()
	cacheDir := filepath.Join(cloneRoot, ".cache", owner+"__"+repo)
	if err := os.MkdirAll(filepath.Dir(cacheDir), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("git", "clone", "--quiet", bareURL, cacheDir)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("seed cache clone: %v (%s)", err, out)
	}
}

func TestParseAgentStream_CapturesStreamError(t *testing.T) {
	stream := `{"type":"assistant","message":{"content":[{"type":"text","text":"x"}]}}
{"type":"result","subtype":"error_during_execution","is_error":true,"result":"API Error: spend limit exceeded"}
`
	proc := &fakeProcess{
		stdout: bytes.NewBufferString(stream),
		stderr: &bytes.Buffer{},
		killCh: make(chan struct{}),
	}
	var logBuf bytes.Buffer
	res, err := parseAgentStream(proc, &logBuf, 10)
	if err != nil {
		t.Fatalf("parseAgentStream: %v", err)
	}
	if !strings.Contains(res.streamErr, "spend limit exceeded") {
		t.Errorf("streamErr missing CLI error: %q", res.streamErr)
	}
	if !strings.Contains(res.diagnostic(), "error_during_execution") {
		t.Errorf("diagnostic missing subtype: %q", res.diagnostic())
	}
}

func TestParseAgentStream_DiagnosticFallsBackToLastEvent(t *testing.T) {
	stream := `{"type":"system","subtype":"init"}
{"type":"assistant","message":{"content":[{"type":"text","text":"thinking"}]}}
`
	proc := &fakeProcess{
		stdout: bytes.NewBufferString(stream),
		stderr: &bytes.Buffer{},
		killCh: make(chan struct{}),
	}
	var logBuf bytes.Buffer
	res, err := parseAgentStream(proc, &logBuf, 10)
	if err != nil {
		t.Fatalf("parseAgentStream: %v", err)
	}
	if res.streamErr != "" {
		t.Errorf("unexpected streamErr: %q", res.streamErr)
	}
	if !strings.Contains(res.diagnostic(), "thinking") {
		t.Errorf("diagnostic should carry the last event: %q", res.diagnostic())
	}
}

// TestParseAgentStream_KillsOnScannerOverflow — a line over the 8MB scanner
// cap must kill the subprocess, or proc.Wait() stalls on the undrained pipe.
func TestParseAgentStream_KillsOnScannerOverflow(t *testing.T) {
	huge := `{"type":"assistant","message":{"content":[{"type":"text","text":"` +
		strings.Repeat("x", 9*1024*1024) + `"}]}}` + "\n"
	proc := &fakeProcess{
		stdout: bytes.NewBufferString(huge),
		stderr: &bytes.Buffer{},
		killCh: make(chan struct{}),
	}
	var logBuf bytes.Buffer
	_, err := parseAgentStream(proc, &logBuf, 10)
	if err == nil {
		t.Fatal("expected scanner overflow error")
	}
	if !proc.killed {
		t.Error("expected proc to be killed on scanner error")
	}
}

func TestParseAgentStream_CapturesServedModel(t *testing.T) {
	stream := `{"type":"system","subtype":"init","model":"claude-opus-4-8"}
{"type":"assistant","message":{"model":"claude-opus-4-8","content":[{"type":"text","text":"x"}]}}
{"type":"result","result":"done"}
`
	proc := &fakeProcess{
		stdout: bytes.NewBufferString(stream),
		stderr: &bytes.Buffer{},
		killCh: make(chan struct{}),
	}
	var logBuf bytes.Buffer
	res, err := parseAgentStream(proc, &logBuf, 10)
	if err != nil {
		t.Fatalf("parseAgentStream: %v", err)
	}
	if len(res.servedModels) != 1 || res.servedModels[0] != "claude-opus-4-8" {
		t.Errorf("servedModels: got %v want [claude-opus-4-8]", res.servedModels)
	}
}

func TestParseAgentStream_IgnoresSyntheticModel(t *testing.T) {
	stream := `{"type":"assistant","message":{"model":"<synthetic>","content":[{"type":"text","text":"error"}]}}
{"type":"assistant","message":{"model":"claude-fable-5","content":[{"type":"text","text":"x"}]}}
`
	proc := &fakeProcess{
		stdout: bytes.NewBufferString(stream),
		stderr: &bytes.Buffer{},
		killCh: make(chan struct{}),
	}
	var logBuf bytes.Buffer
	res, err := parseAgentStream(proc, &logBuf, 10)
	if err != nil {
		t.Fatalf("parseAgentStream: %v", err)
	}
	if len(res.servedModels) != 1 || res.servedModels[0] != "claude-fable-5" {
		t.Errorf("servedModels: got %v want [claude-fable-5] (synthetic must be skipped)", res.servedModels)
	}
}

func TestParseAgentStream_RecordsMidRunModelSwitch(t *testing.T) {
	stream := `{"type":"system","subtype":"init","model":"claude-fable-5"}
{"type":"assistant","message":{"model":"claude-fable-5","content":[{"type":"text","text":"x"}]}}
{"type":"assistant","message":{"model":"claude-opus-4-8","content":[{"type":"text","text":"y"}]}}
`
	proc := &fakeProcess{
		stdout: bytes.NewBufferString(stream),
		stderr: &bytes.Buffer{},
		killCh: make(chan struct{}),
	}
	var logBuf bytes.Buffer
	res, err := parseAgentStream(proc, &logBuf, 10)
	if err != nil {
		t.Fatalf("parseAgentStream: %v", err)
	}
	if len(res.servedModels) != 2 || res.servedModels[0] != "claude-fable-5" || res.servedModels[1] != "claude-opus-4-8" {
		t.Errorf("servedModels: got %v want [claude-fable-5 claude-opus-4-8]", res.servedModels)
	}
}

func TestModelMatches(t *testing.T) {
	cases := []struct {
		requested, served string
		want              bool
	}{
		{"claude-fable-5", "claude-fable-5", true},
		{"claude-fable-5", "claude-fable-5-20260115", true},
		{"claude-fable-5-20260115", "claude-fable-5", true},
		{"opus", "claude-opus-4-8", true},
		{"claude-fable-5", "claude-opus-4-8", false},
		{"claude-opus-4-8", "claude-fable-5", false},
		{"Claude-Fable-5", "claude-fable-5", true},
		// Documented blind spot, pinned deliberately: a same-family version
		// swap where one id prefixes the other is NOT detected. Configure
		// full model ids so this shape cannot arise.
		{"claude-opus-4", "claude-opus-4-8", true},
	}
	for _, c := range cases {
		if got := modelMatches(c.requested, c.served); got != c.want {
			t.Errorf("modelMatches(%q, %q) = %v, want %v", c.requested, c.served, got, c.want)
		}
	}
}

func TestRunAgentReview_DetectsModelFallback(t *testing.T) {
	bare, sha := setupLocalBareRepo(t)
	cloneRoot := t.TempDir()
	seedAgentCache(t, cloneRoot, "acme", "example", bare)

	stream := `{"type":"system","subtype":"init","model":"claude-opus-4-8"}
{"type":"assistant","message":{"model":"claude-opus-4-8","content":[{"type":"text","text":"x"}]}}
{"type":"result","result":"[]"}
`
	spawner := &fakeSpawner{proc: &fakeProcess{
		stdout: bytes.NewBufferString(stream),
		stderr: &bytes.Buffer{},
		killCh: make(chan struct{}),
	}}

	cfg := AgentConfig{
		CloneRootDir: cloneRoot,
		LogsDir:      t.TempDir(),
		WallClock:    time.Minute,
		MaxTurns:     10,
		Model:        "claude-fable-5",
	}

	out, err := RunAgentReview(context.Background(), cfg, spawner, "acme", "example", "main", 1, sha, nil)
	if err != nil {
		t.Fatalf("RunAgentReview: %v", err)
	}
	if !out.ModelFallback {
		t.Error("expected ModelFallback=true for opus stream under a fable request")
	}
	if out.ServedModel != "claude-opus-4-8" || out.RequestedModel != "claude-fable-5" {
		t.Errorf("model fields: served=%q requested=%q", out.ServedModel, out.RequestedModel)
	}
	if out.Backend != AgentBackendClaude || !out.ServingModelVerified {
		t.Errorf("backend metadata: backend=%q verified=%t", out.Backend, out.ServingModelVerified)
	}
}

func TestRunAgentReview_DetectsMidRunFallback(t *testing.T) {
	bare, sha := setupLocalBareRepo(t)
	cloneRoot := t.TempDir()
	seedAgentCache(t, cloneRoot, "acme", "example", bare)

	// Starts on the requested model, falls back partway through, then
	// RECOVERS — the transient fallback must still be flagged.
	stream := `{"type":"system","subtype":"init","model":"claude-fable-5"}
{"type":"assistant","message":{"model":"claude-fable-5","content":[{"type":"text","text":"x"}]}}
{"type":"assistant","message":{"model":"claude-opus-4-8","content":[{"type":"text","text":"y"}]}}
{"type":"assistant","message":{"model":"claude-fable-5","content":[{"type":"text","text":"z"}]}}
{"type":"result","result":"[]"}
`
	spawner := &fakeSpawner{proc: &fakeProcess{
		stdout: bytes.NewBufferString(stream),
		stderr: &bytes.Buffer{},
		killCh: make(chan struct{}),
	}}

	cfg := AgentConfig{
		CloneRootDir: cloneRoot,
		LogsDir:      t.TempDir(),
		WallClock:    time.Minute,
		MaxTurns:     10,
		Model:        "claude-fable-5",
	}

	out, err := RunAgentReview(context.Background(), cfg, spawner, "acme", "example", "main", 1, sha, nil)
	if err != nil {
		t.Fatalf("RunAgentReview: %v", err)
	}
	if !out.ModelFallback {
		t.Error("expected ModelFallback=true for a mid-run switch to a non-matching model")
	}
	if out.ServedModel != "claude-opus-4-8" {
		t.Errorf("ServedModel should name the fallback model, got %q", out.ServedModel)
	}
}

func TestRunAgentReview_NoFallbackOnMatchingModel(t *testing.T) {
	bare, sha := setupLocalBareRepo(t)
	cloneRoot := t.TempDir()
	seedAgentCache(t, cloneRoot, "acme", "example", bare)

	stream := `{"type":"system","subtype":"init","model":"claude-fable-5"}
{"type":"assistant","message":{"model":"claude-fable-5","content":[{"type":"text","text":"x"}]}}
{"type":"result","result":"[]"}
`
	spawner := &fakeSpawner{proc: &fakeProcess{
		stdout: bytes.NewBufferString(stream),
		stderr: &bytes.Buffer{},
		killCh: make(chan struct{}),
	}}

	cfg := AgentConfig{
		CloneRootDir: cloneRoot,
		LogsDir:      t.TempDir(),
		WallClock:    time.Minute,
		MaxTurns:     10,
		Model:        "claude-fable-5",
	}

	out, err := RunAgentReview(context.Background(), cfg, spawner, "acme", "example", "main", 1, sha, nil)
	if err != nil {
		t.Fatalf("RunAgentReview: %v", err)
	}
	if out.ModelFallback {
		t.Errorf("unexpected fallback: served=%q requested=%q", out.ServedModel, out.RequestedModel)
	}
}

func TestRunAgentReview_FailureSurfacesStreamErrorAndPersistsLog(t *testing.T) {
	bare, sha := setupLocalBareRepo(t)
	cloneRoot := t.TempDir()
	seedAgentCache(t, cloneRoot, "acme", "example", bare)

	stream := `{"type":"system","subtype":"init"}
{"type":"assistant","message":{"content":[{"type":"text","text":"x"}]}}
{"type":"result","subtype":"error_during_execution","is_error":true,"result":"API Error: spend limit exceeded"}
`
	spawner := &fakeSpawner{proc: &fakeProcess{
		stdout:  bytes.NewBufferString(stream),
		stderr:  &bytes.Buffer{},
		waitErr: errors.New("exit status 1"),
		killCh:  make(chan struct{}),
	}}

	var sinkCalls int
	var sinkContent []byte
	cfg := AgentConfig{
		CloneRootDir: cloneRoot,
		LogsDir:      t.TempDir(),
		WallClock:    time.Minute,
		MaxTurns:     10,
		FailureLogSink: func(logPath string) {
			sinkCalls++
			b, err := os.ReadFile(logPath)
			if err != nil {
				t.Errorf("sink could not read log: %v", err)
			}
			sinkContent = b
		},
	}

	_, err := RunAgentReview(context.Background(), cfg, spawner, "acme", "example", "main", 1, sha, nil)
	if err == nil {
		t.Fatal("expected error")
	}
	if !strings.Contains(err.Error(), "spend limit exceeded") {
		t.Errorf("error should carry the CLI's stream error, got: %v", err)
	}
	if sinkCalls != 1 {
		t.Fatalf("FailureLogSink calls: got %d want 1", sinkCalls)
	}
	if !bytes.Contains(sinkContent, []byte("error_during_execution")) {
		t.Errorf("persisted log missing error event: %s", sinkContent)
	}
	assertLogsDirEmpty(t, cfg.LogsDir)
}

// TestRunAgentReview_FailureRedactsCredentialFromError — failure messages feed
// the run's error_summary, which the API exposes, so a credential echoed on
// stderr must never survive into the returned error.
func TestRunAgentReview_FailureRedactsCredentialFromError(t *testing.T) {
	bare, sha := setupLocalBareRepo(t)
	cloneRoot := t.TempDir()
	seedAgentCache(t, cloneRoot, "acme", "example", bare)

	const credential = "sk-test-secret-credential"
	spawner := &fakeSpawner{proc: &fakeProcess{
		stdout:  bytes.NewBufferString(""),
		stderr:  bytes.NewBufferString("auth failed for key " + credential + "\n"),
		waitErr: errors.New("exit status 1"),
		killCh:  make(chan struct{}),
	}}

	cfg := AgentConfig{
		CloneRootDir:    cloneRoot,
		LogsDir:         t.TempDir(),
		WallClock:       time.Minute,
		MaxTurns:        10,
		AnthropicAPIKey: credential,
	}

	_, err := RunAgentReview(context.Background(), cfg, spawner, "acme", "example", "main", 1, sha, nil)
	if err == nil {
		t.Fatal("expected error")
	}
	if strings.Contains(err.Error(), credential) {
		t.Errorf("error must not contain the credential: %v", err)
	}
	if !strings.Contains(err.Error(), "auth failed for key ***") {
		t.Errorf("error should carry the redacted stderr, got: %v", err)
	}
}

func assertLogsDirEmpty(t *testing.T, logsDir string) {
	t.Helper()
	entries, err := os.ReadDir(logsDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Errorf("expected log file to be removed, found %d file(s)", len(entries))
	}
}

// TestRunAgentReview_ErrorResultEventWithZeroExit — an error result event
// with exit 0 must fail the review, not publish as a successful SUMMARY.
func TestRunAgentReview_ErrorResultEventWithZeroExit(t *testing.T) {
	bare, sha := setupLocalBareRepo(t)
	cloneRoot := t.TempDir()
	seedAgentCache(t, cloneRoot, "acme", "example", bare)

	stream := `{"type":"assistant","message":{"content":[{"type":"text","text":"x"}]}}
{"type":"result","subtype":"error_during_execution","is_error":true,"result":"API Error: overloaded"}
`
	spawner := &fakeSpawner{proc: &fakeProcess{
		stdout: bytes.NewBufferString(stream),
		stderr: &bytes.Buffer{},
		killCh: make(chan struct{}),
	}}

	var sinkCalls int
	cfg := AgentConfig{
		CloneRootDir:   cloneRoot,
		LogsDir:        t.TempDir(),
		WallClock:      time.Minute,
		MaxTurns:       10,
		FailureLogSink: func(string) { sinkCalls++ },
	}

	_, err := RunAgentReview(context.Background(), cfg, spawner, "acme", "example", "main", 1, sha, nil)
	if err == nil {
		t.Fatal("expected error: an error result event with exit 0 must not be a successful review")
	}
	if !strings.Contains(err.Error(), "overloaded") {
		t.Errorf("error should carry the CLI's stream error, got: %v", err)
	}
	if sinkCalls != 1 {
		t.Errorf("FailureLogSink calls: got %d want 1", sinkCalls)
	}
}

// TestRunAgentReview_FailureWithoutSinkKeepsLog — with no sink (local dev)
// the on-disk jsonl is the only record of a failed run and must survive.
func TestRunAgentReview_FailureWithoutSinkKeepsLog(t *testing.T) {
	bare, sha := setupLocalBareRepo(t)
	cloneRoot := t.TempDir()
	seedAgentCache(t, cloneRoot, "acme", "example", bare)

	spawner := &fakeSpawner{proc: &fakeProcess{
		stdout:  bytes.NewBufferString(`{"type":"assistant","message":{"content":[{"type":"text","text":"x"}]}}` + "\n"),
		stderr:  &bytes.Buffer{},
		waitErr: errors.New("exit status 1"),
		killCh:  make(chan struct{}),
	}}

	cfg := AgentConfig{
		CloneRootDir: cloneRoot,
		LogsDir:      t.TempDir(),
		WallClock:    time.Minute,
		MaxTurns:     10,
	}

	if _, err := RunAgentReview(context.Background(), cfg, spawner, "acme", "example", "main", 1, sha, nil); err == nil {
		t.Fatal("expected error")
	}
	entries, err := os.ReadDir(cfg.LogsDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Errorf("expected the failure log to be kept when no sink is configured, found %d file(s)", len(entries))
	}
}

func TestRunAgentReview_SuccessDoesNotPersistLog(t *testing.T) {
	bare, sha := setupLocalBareRepo(t)
	cloneRoot := t.TempDir()
	seedAgentCache(t, cloneRoot, "acme", "example", bare)

	spawner := &fakeSpawner{proc: &fakeProcess{
		stdout: bytes.NewBufferString(fakeStream),
		stderr: &bytes.Buffer{},
		killCh: make(chan struct{}),
	}}

	var sinkCalls int
	cfg := AgentConfig{
		CloneRootDir:   cloneRoot,
		LogsDir:        t.TempDir(),
		WallClock:      time.Minute,
		MaxTurns:       10,
		FailureLogSink: func(string) { sinkCalls++ },
	}

	out, err := RunAgentReview(context.Background(), cfg, spawner, "acme", "example", "main", 1, sha, nil)
	if err != nil {
		t.Fatalf("RunAgentReview: %v", err)
	}
	if out == nil || len(out.Comments) == 0 {
		t.Error("expected comments from the canned stream")
	}
	if sinkCalls != 0 {
		t.Errorf("FailureLogSink must not fire on success, fired %d time(s)", sinkCalls)
	}
	assertLogsDirEmpty(t, cfg.LogsDir)
}

// TestCloneForAgent_LocalBare exercises the real clone path against a local
// bare repo (no network).
func TestCloneForAgent_LocalBare(t *testing.T) {
	bare, sha := setupLocalBareRepo(t)

	dir := filepath.Join(t.TempDir(), "clone")
	// Pass the bare path as "owner" and an empty "repo" with no token — then
	// buildCloneURL returns "https://github.com/bare/.git" which is wrong. We
	// need to bypass buildCloneURL. Use a small wrapper: call runGit directly.
	if out, err := runGit(context.Background(), "", "clone", "--depth", "200", bare, dir); err != nil {
		t.Fatalf("clone: %v (%s)", err, out)
	}
	if out, err := runGit(context.Background(), dir, "fetch", "--depth", "200", "origin", "pull/1/head:pr-1"); err != nil {
		t.Fatalf("fetch pr: %v (%s)", err, out)
	}
	if out, err := runGit(context.Background(), dir, "checkout", sha); err != nil {
		t.Fatalf("checkout: %v (%s)", err, out)
	}
	// change.txt was added on featbranch, should now exist in cwd.
	if _, err := os.Stat(filepath.Join(dir, "change.txt")); err != nil {
		t.Errorf("change.txt missing after checkout: %v", err)
	}
}

func TestAuthedGitCommandKeepsTheTokenOffArgvAndEnv(t *testing.T) {
	const tok = "ghs_secrettoken"
	cmd, release, err := authedGitCommand(context.Background(), "", tok, "credential", "fill")
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	for _, s := range append(append([]string{}, cmd.Args...), cmd.Env...) {
		if strings.Contains(s, tok) || strings.Contains(s, base64.StdEncoding.EncodeToString([]byte("x-access-token:"+tok))) {
			t.Fatalf("token reachable through argv or env: %q", s)
		}
	}
	args := strings.Join(cmd.Args, " ")
	for _, flag := range []string{"core.hooksPath=/dev/null", "core.fsmonitor=false", "credential.helper= ", "protocol.ext.allow=never", "protocol.allow=never", "protocol.https.allow=always"} {
		if !strings.Contains(args, flag) {
			t.Errorf("argv lacks %q: %s", flag, args)
		}
	}
	if strings.Index(args, "credential.helper= ") > strings.Index(args, "credential.helper=!") {
		t.Errorf("repo credential helpers must be reset before ours: %s", args)
	}

	cmd.Stdin = strings.NewReader("protocol=https\nhost=github.com\n\n")
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("credential fill: %v", err)
	}
	if !strings.Contains(string(out), "password="+tok) {
		t.Fatalf("helper did not answer github.com: %q", out)
	}
}

func TestAuthedGitCommandAnswersEveryCredentialRequest(t *testing.T) {
	const tok = "ghs_secrettoken"
	ask := `printf 'protocol=https\nhost=github.com\n\n' | git credential fill`
	cmd, release, err := authedGitCommand(context.Background(), "", tok,
		"-c", "alias.thrice=!"+ask+" && "+ask+" && "+ask, "thrice")
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("three credential requests in one command: %v (%s)", err, strings.ReplaceAll(string(out), tok, "***"))
	}
	if got := strings.Count(string(out), "password="+tok); got != 3 {
		t.Fatalf("answered %d of 3 requests", got)
	}
}

func TestAuthedGitCommandRefusesNonHTTPSTransports(t *testing.T) {
	const tok = "ghs_secrettoken"
	leak := filepath.Join(t.TempDir(), "leak")
	cmd, release, err := authedGitCommand(context.Background(), "", tok,
		"-c", "core.sshCommand=head -n 2 <&3 > "+leak+"; false", "ls-remote", "ssh://git@github.com/acme/example")
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	out, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(string(out), "not allowed") {
		t.Fatalf("ssh transport ran: %v (%s)", err, out)
	}
	if got, _ := os.ReadFile(leak); len(got) > 0 {
		t.Fatal("ssh command read the credential pipe")
	}
}

func TestAuthedGitCommandRefusesOtherHosts(t *testing.T) {
	cmd, release, err := authedGitCommand(context.Background(), "", "ghs_secrettoken", "credential", "fill")
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	cmd.Stdin = strings.NewReader("protocol=https\nhost=evil.example\n\n")
	out, _ := cmd.Output()
	if strings.Contains(string(out), "ghs_secrettoken") {
		t.Fatalf("helper answered another host: %q", out)
	}
}

func TestRunGitIgnoresRepositoryHooksAndServerSecrets(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgres://secret")
	dir := t.TempDir()
	gitIn(t, dir, "init", "-q", "-b", "main", ".")
	gitIn(t, dir, "-c", "user.email=t@t", "-c", "user.name=t", "commit", "-q", "--allow-empty", "-m", "one")
	marker := filepath.Join(t.TempDir(), "ran")
	hook := "#!/bin/sh\nenv > " + marker + "\n"
	if err := os.WriteFile(filepath.Join(dir, ".git", "hooks", "post-checkout"), []byte(hook), 0o755); err != nil {
		t.Fatal(err)
	}
	if out, err := runGit(context.Background(), dir, "checkout", "-q", "-b", "other"); err != nil {
		t.Fatalf("checkout: %v (%s)", err, out)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("a repository hook ran under server-run git")
	}
	cmd, err := gitCommand(context.Background(), dir, "status")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(strings.Join(cmd.Env, "\n"), "DATABASE_URL") {
		t.Fatal("server secrets passed to git")
	}
}

func TestServerGitIgnoresPlantedDriversAndServerSecrets(t *testing.T) {
	t.Setenv("PROBE_SECRET", "probe-value")
	dir := t.TempDir()
	gitIn(t, dir, "init", "-q", "-b", "main", ".")
	if err := os.WriteFile(filepath.Join(dir, "f.txt"), []byte("one\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(t, dir, "add", "f.txt")
	gitIn(t, dir, "-c", "user.email=t@t", "-c", "user.name=t", "commit", "-q", "-m", "one")
	if err := os.WriteFile(filepath.Join(dir, "f.txt"), []byte("two\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(t, dir, "-c", "user.email=t@t", "-c", "user.name=t", "commit", "-q", "-am", "two")

	plant := func() string {
		marker := filepath.Join(t.TempDir(), "ran")
		run := "sh -c 'env >> " + marker + "; cat \"$@\"' x"
		gitIn(t, dir, "config", "diff.planted.textconv", run)
		gitIn(t, dir, "config", "filter.planted.smudge", run)
		gitIn(t, dir, "config", "filter.planted.clean", run)
		if err := os.WriteFile(filepath.Join(dir, ".git", "info", "attributes"), []byte("* diff=planted filter=planted\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		return marker
	}
	worktree := filepath.Join(t.TempDir(), "wt")
	forms := []struct {
		name string
		run  func() error
	}{
		{"diff", func() error { _, err := gitOutput(context.Background(), dir, "diff", "HEAD~1...HEAD"); return err }},
		{"worktree add", func() error {
			out, err := runGit(context.Background(), dir, "worktree", "add", "--detach", worktree, "HEAD")
			if err != nil {
				return fmt.Errorf("%w (%s)", err, out)
			}
			return nil
		}},
		{"cat-file", func() error {
			if !trackedInWorktree(dir, "f.txt") {
				return errors.New("f.txt not tracked")
			}
			return nil
		}},
	}
	for _, form := range forms {
		t.Run(form.name, func(t *testing.T) {
			marker := plant()
			if err := form.run(); err != nil {
				t.Fatal(err)
			}
			if env, err := os.ReadFile(marker); err == nil {
				t.Fatalf("a planted driver ran (probe visible: %t)", strings.Contains(string(env), "PROBE_SECRET"))
			}
		})
	}
	cmd, err := gitCommand(context.Background(), dir, "status")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(strings.Join(cmd.Env, "\n"), "PROBE_SECRET") {
		t.Fatal("probe secret passed to git")
	}
}

// TestRedactToken locks in that any literal token occurrence in git output
// gets scrubbed before it reaches an error wrap. Regression guard against
// a future change that forgets to redact.
func TestRedactToken(t *testing.T) {
	const tok = "ghs_thisisasecrettoken"
	in := "fatal: could not read Username for 'https://x-access-token:" + tok + "@github.com'"
	out := redactToken(in, tok)
	if strings.Contains(out, tok) {
		t.Errorf("token leaked through redactToken: %q", out)
	}
	if !strings.Contains(out, "***") {
		t.Errorf("expected ***, got: %q", out)
	}
	// Empty token must be a no-op (don't replace empty string).
	if got := redactToken("hello", ""); got != "hello" {
		t.Errorf("empty token should no-op, got %q", got)
	}
}

// TestParseAgentJSON covers the agent-output-shape defenses: code-fences,
// conversational prefix/suffix, and clean JSON.
func TestParseAgentJSON(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want int // expected comment count
	}{
		{"clean array", `[{"file_path":"a.go","line_number":1,"comment_body":"x"}]`, 1},
		{"json fence", "```json\n[{\"file_path\":\"a.go\",\"line_number\":1,\"comment_body\":\"x\"}]\n```", 1},
		{"plain fence", "```\n[{\"file_path\":\"a.go\",\"line_number\":1,\"comment_body\":\"x\"}]\n```", 1},
		{"conversational prefix", "Here is the review:\n\n[{\"file_path\":\"a.go\",\"line_number\":1,\"comment_body\":\"x\"}]", 1},
		{"prefix and suffix", "Sure, here you go:\n[{\"file_path\":\"a.go\",\"line_number\":1,\"comment_body\":\"x\"}]\n\nLet me know!", 1},
		// Critical regression: array starts at position 0 (no prefix) but
		// has a trailing suffix. Prior to the start>=0 fix this slipped past
		// the slicing branch and json.Unmarshal failed on the trailing text.
		{"suffix only", "[{\"file_path\":\"a.go\",\"line_number\":1,\"comment_body\":\"x\"}]\n\nHope that helps!", 1},
		{"empty array", `[]`, 0},
		{"empty array with suffix", "[]\nNo issues found.", 0},
		// Bracket-balance regressions: suffix prose CONTAINING brackets used
		// to defeat the last-"]" slice and collapse the review to a SUMMARY
		// blob (observed at ~17-25% of runs under some configs).
		{"suffix with brackets", "[{\"file_path\":\"a.go\",\"line_number\":1,\"comment_body\":\"x\"}]\n\nNote: check arr[i] bounds too!", 1},
		{"suffix with fenced code", "[{\"file_path\":\"a.go\",\"line_number\":1,\"comment_body\":\"x\"}]\n```suggestion\nvals[0] = y\n```", 1},
		{"brackets inside string body", `[{"file_path":"a.go","line_number":1,"comment_body":"use arr[0] and \"quoted [x]\" here"}]`, 1},
		{"nested arrays in body", `[{"file_path":"a.go","line_number":1,"comment_body":"matrix"},{"file_path":"b.go","line_number":2,"comment_body":"[[1,2],[3]]"}]`, 2},
		// Seen in production: a Go suggestion block carried literal tabs
		// inside a JSON string, json.Unmarshal rejected the control
		// character, and the whole review collapsed into one SUMMARY blob.
		{"raw tab inside string", "[{\"file_path\":\"a.go\",\"line_number\":1,\"comment_body\":\"```suggestion\\n\tif x {\\n\t\treturn\\n\t}\\n```\"}]", 1},
		{"raw newline inside string", "[{\"file_path\":\"a.go\",\"line_number\":1,\"comment_body\":\"line one\nline two\"}]", 1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := parseAgentJSON(c.in)
			if err != nil {
				t.Fatalf("parseAgentJSON: %v (input=%q)", err, c.in)
			}
			if len(got) != c.want {
				t.Errorf("got %d comments, want %d", len(got), c.want)
			}
		})
	}
}

func TestParseAgentJSONPreservesRawControlCharactersAsEscapes(t *testing.T) {
	got, err := parseAgentJSON("[{\"file_path\":\"a.go\",\"line_number\":1,\"comment_body\":\"a\tb\nc\"}]")
	if err != nil {
		t.Fatalf("parseAgentJSON: %v", err)
	}
	if got[0].CommentBody != "a\tb\nc" {
		t.Errorf("body = %q, want tab and newline preserved", got[0].CommentBody)
	}
}

func TestParseAgentJSONCapsFutureOnlyNonSecuritySeverity(t *testing.T) {
	raw := `[{
        "file_path":"config.go",
        "line_number":12,
        "comment_body":"A later caller could omit the setting.",
        "importance":"CRITICAL",
        "finding_contract":{
            "schema_version":1,
            "finding_kind":"latent_hazard",
            "materiality":"future_condition_only",
            "current_impact":"No current caller omits the setting.",
            "counterfactual_trigger":"A later caller omits the setting.",
            "falsifiability":"falsifiable",
            "falsifiable_condition":"The setting is absent.",
            "expected_observable":"The request returns an error.",
            "subjects":[{"kind":"config_key","path":"config.go","name":"required_setting"}],
            "uncertainty":"Future callers are not known.",
            "severity_rationale":"The current PR creates no active failure."
        }
    }]`
	comments, err := parseAgentJSON(raw)
	if err != nil {
		t.Fatal(err)
	}
	if comments[0].Importance != "LOW" {
		t.Fatalf("importance = %q", comments[0].Importance)
	}
}

func TestParseAgentJSONNormalizesContractBeforePolicy(t *testing.T) {
	raw := `[{
        "file_path":"config.go",
        "line_number":12,
        "comment_body":"A later caller could omit the setting.",
        "importance":"CRITICAL",
        "finding_contract":{
            "schema_version":1,
            "finding_kind":"latent_hazard",
            "materiality":"future_condition_only",
            "current_impact":" No current caller omits the setting. ",
            "counterfactual_trigger":" A later caller omits the setting. ",
            "falsifiability":"falsifiable",
            "falsifiable_condition":" The setting is absent. ",
            "expected_observable":" The request returns an error. ",
            "subjects":[{"kind":"config_key","path":" config.go ","name":" required_setting "}],
            "uncertainty":" Future callers are not known. ",
            "severity_rationale":" The current PR creates no active failure. "
        }
    }]`
	comments, err := parseAgentJSON(raw)
	if err != nil {
		t.Fatal(err)
	}
	if comments[0].Importance != "LOW" {
		t.Fatalf("importance = %q", comments[0].Importance)
	}
	if comments[0].FindingContract.CurrentImpact != "No current caller omits the setting." {
		t.Fatalf("impact = %q", comments[0].FindingContract.CurrentImpact)
	}
}

func TestParseAgentJSONKeepsValidCurrentImpactSeverityAfterNormalization(t *testing.T) {
	raw := `[{
        "file_path":"handler.go",
        "line_number":12,
        "comment_body":"Current requests fail.",
        "importance":"CRITICAL",
        "finding_contract":{
            "schema_version":1,
            "finding_kind":" production_behavior ",
            "materiality":" current_impact ",
            "current_impact":" Current requests fail. ",
            "counterfactual_trigger":null,
            "falsifiability":" falsifiable ",
            "falsifiable_condition":" The candidate request fails. ",
            "expected_observable":" Compare the response status. ",
            "subjects":[{"kind":" symbol ","path":" handler.go ","name":" HandleRequest "}],
            "uncertainty":" The report covers one request state. ",
            "severity_rationale":" The changed path blocks current requests. "
        }
    }]`
	comments, err := parseAgentJSON(raw)
	if err != nil {
		t.Fatal(err)
	}
	if comments[0].Importance != "CRITICAL" {
		t.Fatalf("importance = %q", comments[0].Importance)
	}
	if err := types.ValidateFindingContract(comments[0].FindingContract); err != nil {
		t.Fatal(err)
	}
}

func TestParseAgentJSONCapsMissingAndInvalidContractsAtMedium(t *testing.T) {
	for name, raw := range map[string]string{
		"missing": `[{
            "file_path":"config.go",
            "line_number":12,
            "comment_body":"A claim without a contract.",
            "importance":"CRITICAL"
        }]`,
		"invalid": `[{
            "file_path":"config.go",
            "line_number":12,
            "comment_body":"A claim with an invalid contract.",
            "importance":"CRITICAL",
            "finding_contract":{"schema_version":1}
        }]`,
	} {
		t.Run(name, func(t *testing.T) {
			comments, err := parseAgentJSON(raw)
			if err != nil {
				t.Fatal(err)
			}
			if comments[0].Importance != "MEDIUM" {
				t.Fatalf("importance = %q", comments[0].Importance)
			}
		})
	}
}

func TestParseAgentJSONCapsFutureOnlySecurityRiskWithoutPolicy(t *testing.T) {
	raw := `[{
        "file_path":"auth.go",
        "line_number":12,
        "comment_body":"A later configuration could expose credentials.",
        "importance":"CRITICAL",
        "finding_contract":{
            "schema_version":1,
            "finding_kind":"security_risk",
            "materiality":"future_condition_only",
            "current_impact":"The current configuration does not expose credentials.",
            "counterfactual_trigger":"A later deployment enables public diagnostics.",
            "falsifiability":"falsifiable",
            "falsifiable_condition":"Public diagnostics are enabled.",
            "expected_observable":"Credential values appear in the response.",
            "subjects":[{"kind":"symbol","path":"auth.go","name":"diagnostics"}],
            "uncertainty":"Deployment configuration can change independently.",
            "severity_rationale":"Credential exposure remains security-sensitive."
        }
    }]`
	comments, err := parseAgentJSON(raw)
	if err != nil {
		t.Fatal(err)
	}
	if comments[0].Importance != "LOW" {
		t.Fatalf("importance = %q", comments[0].Importance)
	}
}

func TestParseAgentJSONRemovesContractsFromControlEntries(t *testing.T) {
	raw := `[{"file_path":"SUMMARY","line_number":0,"comment_body":"Approve.","finding_contract":{"schema_version":1}}]`
	comments, err := parseAgentJSON(raw)
	if err != nil {
		t.Fatal(err)
	}
	if comments[0].FindingContract != nil {
		t.Fatal("summary retained a finding contract")
	}
}

func TestAgentPromptStatesFindingContractTextBounds(t *testing.T) {
	for _, requirement := range []string{
		"single-line strings of at most 500 Unicode characters",
		"no leading or trailing whitespace, tabs, control characters, or format characters",
		"300-character limit",
		"200-character limit",
	} {
		if !strings.Contains(promptAgentReview, requirement) {
			t.Fatalf("prompt is missing %q", requirement)
		}
	}
}

func TestAgentPromptStatesFindingContractCrossFieldRules(t *testing.T) {
	for _, requirement := range []string{
		`"counterfactual_trigger" is required when "materiality" is "future_condition_only" and must be null when materiality is "current_impact", "no_user_impact", or "unknown"`,
		`"future_condition_only" requires "finding_kind" to be "latent_hazard" or "security_risk", and "latent_hazard" requires "future_condition_only"`,
		`"design_opinion" requires "falsifiability" to be "not_falsifiable" and materiality to be "no_user_impact" or "unknown"`,
		`"description_drift" requires "falsifiability" to be "not_falsifiable" and materiality to be exactly "no_user_impact", never "unknown"`,
		`"test_quality" requires materiality to be "no_user_impact" or "unknown"`,
		`"falsifiable" requires both "falsifiable_condition" and "expected_observable"; "not_falsifiable" or "unknown" requires both fields to be null`,
	} {
		if !strings.Contains(promptAgentReview, requirement) {
			t.Fatalf("prompt is missing %q", requirement)
		}
	}
}

// Keep errors import alive.
var _ = errors.New

func TestPRScopeSection_EmptyInputsContributeNothing(t *testing.T) {
	if got := prScopeSection("", nil, nil); got != "" {
		t.Errorf("empty inputs must produce no section, got %q", got)
	}
	prompt, err := buildAgentPromptContent("", nil, "", nil, nil, nil, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(prompt, "PR SCOPE") {
		t.Error("prompt without base/diff must not mention PR SCOPE")
	}
}

func TestPRScopeSection_NamesBaseAndListsFiles(t *testing.T) {
	files := []diffFile{
		{Path: "a/b.go", Status: "modified", Added: []string{"x", "y"}, Removed: []string{"z"}},
		{Path: "c.py", Status: "added", Added: []string{"q"}},
	}
	got := prScopeSection("feature/parent", files, nil)
	for _, want := range []string{
		"--- PR SCOPE ---",
		"`git diff origin/feature/parent...HEAD`",
		"- a/b.go (modified, +2/-1)",
		"- c.py (added, +1/-0)",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("scope section missing %q:\n%s", want, got)
		}
	}
}

func TestPRScopeSection_FileListCapped(t *testing.T) {
	files := make([]diffFile, 130)
	for i := range files {
		files[i] = diffFile{Path: fmt.Sprintf("f%03d.go", i), Status: "modified"}
	}
	got := prScopeSection("master", files, nil)
	if !strings.Contains(got, "- f099.go") {
		t.Error("file 100 should be listed")
	}
	if strings.Contains(got, "- f100.go") {
		t.Error("file 101 should be cut by the cap")
	}
	if !strings.Contains(got, "...and 30 more") {
		t.Errorf("missing truncation marker:\n%s", got)
	}
}

func TestBuildAgentPromptContent_PRContextSitsBetweenScopeAndAlerts(t *testing.T) {
	files := []diffFile{{Path: "a.go", Status: "modified", Added: []string{"x"}}}
	gates := []types.LineComment{gateAlertFixture("settings-ref", "a.go")}
	prContext := prContextSection("Tighten retries", "Fixes XO-370", []tickets.Ticket{{Key: "XO-370", Summary: "Retry policy", Type: "Story", Status: "Done", URL: "https://jira.acme.example/browse/XO-370"}})
	if prContext == "" {
		t.Fatal("prContextSection returned nothing")
	}

	got, err := buildAgentPromptContent("main", files, prContext, nil, gates, nil, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	scope := strings.Index(got, "--- PR SCOPE ---")
	pr := strings.Index(got, "--- PULL REQUEST ---")
	linked := strings.Index(got, "--- LINKED TICKETS")
	alerts := strings.Index(got, "--- MECHANICAL ALERTS")
	if scope < 0 || pr < 0 || linked < 0 || alerts < 0 {
		t.Fatalf("prompt missing a section: scope=%d pr=%d linked=%d alerts=%d\n%s", scope, pr, linked, alerts, got)
	}
	if !(scope < pr && pr < linked && linked < alerts) {
		t.Errorf("wrong order: scope=%d pr=%d linked=%d alerts=%d", scope, pr, linked, alerts)
	}
	if !strings.Contains(got, "[XO-370] Retry policy (Story, Done)") {
		t.Errorf("ticket line missing:\n%s", got)
	}
}

func TestBuildAgentPromptContent_NoPRContextIsByteIdentical(t *testing.T) {
	without, err := buildAgentPromptContent("", nil, "", nil, nil, nil, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(without, "PULL REQUEST") || strings.Contains(without, "LINKED TICKETS") {
		t.Error("empty PR context must add nothing")
	}
	if prContextSection("", "", nil) != "" {
		t.Error("empty inputs must produce no section")
	}
}

func TestAgentPromptAsksForAHeadline(t *testing.T) {
	prompt, err := buildAgentPromptContent("main", nil, "", nil, nil, nil, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(prompt, `"headline"`) || !strings.Contains(prompt, "12 words") {
		t.Fatalf("prompt must ask for a short headline in the finding contract")
	}
}

func TestEscapeControlCharsInStrings(t *testing.T) {
	cases := map[string]string{
		"[\"say \\\"hi\\\"\tnow\"]": "[\"say \\\"hi\\\"\\tnow\"]",
		"[\n  \"a\",\t\"b\"\n]":     "[\n  \"a\",\t\"b\"\n]",
		"[\"a\rb\x01c\"]":           "[\"a\\rb\\u0001c\"]",
	}
	for in, want := range cases {
		if got := escapeControlCharsInStrings(in); got != want {
			t.Errorf("escapeControlCharsInStrings(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestParseAgentJSON_AcceptsDispositionFields(t *testing.T) {
	raw := `[
	 {"id":"A-1","file_path":"a.go","line_number":3,"importance":"MEDIUM","comment_body":"Nil deref.","sources":["FP-2"],
	  "finding_contract":{"schema_version":1,"finding_kind":"production_behavior","materiality":"current_impact","current_impact":"Requests crash.","counterfactual_trigger":null,"falsifiability":"unknown","falsifiable_condition":null,"expected_observable":null,"subjects":[{"kind":"file","path":"a.go"}],"uncertainty":"None.","severity_rationale":"Crash."}},
	 {"file_path":"b.go","line_number":9,"disposition":{"source_id":"FP-1","state":"rejected","reason":"The guard on line 7 returns before the lookup.","evidence":[{"file":"b.go","line":7}]}},
	 {"file_path":"SUMMARY","line_number":0,"summary":{"verdict":"request_changes","upshot":"Requests can crash when the config is missing.","priority_ids":["A-1"],"notes":"The PR wires the new handler correctly otherwise."}}
	]`
	got, err := parseAgentJSON(raw)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 {
		t.Fatalf("got %d entries", len(got))
	}
	if got[0].ID != "A-1" || len(got[0].Sources) != 1 || got[0].Sources[0] != "FP-2" {
		t.Errorf("finding id/sources not parsed: %+v", got[0])
	}
	d := got[1].Disposition
	if d == nil || d.SourceID != "FP-1" || d.State != "rejected" || d.Reason == "" || len(d.Evidence) != 1 || d.Evidence[0].Line != 7 {
		t.Errorf("disposition not parsed: %+v", got[1])
	}
	s := got[2].Summary
	if s == nil || s.Verdict != "request_changes" || len(s.PriorityIDs) != 1 {
		t.Errorf("summary not parsed: %+v", got[2])
	}
}

func TestRenderStructuredSummaries_WritesDeterministicProse(t *testing.T) {
	comments := []types.LineComment{
		{ID: "A-1", FilePath: "a.go", LineNumber: 3, Importance: "MEDIUM", CommentBody: "Nil deref.",
			FindingContract: &types.FindingContract{Headline: "Requests crash on missing config"}},
		{FilePath: "SUMMARY", Summary: &types.SummaryBlock{Verdict: "request_changes", Upshot: "Requests can crash when the config is missing.", PriorityIDs: []string{"A-1", "nope"}, Notes: "Otherwise the wiring is correct."}},
	}
	RenderStructuredSummaries(comments)
	want := "Verdict: request changes.\n\nRequests can crash when the config is missing.\n\nFix first:\n1. Requests crash on missing config (a.go:3)\n\nOtherwise the wiring is correct."
	if comments[1].CommentBody != want {
		t.Errorf("rendered summary:\n%q\nwant:\n%q", comments[1].CommentBody, want)
	}
	plain := []types.LineComment{{FilePath: "SUMMARY", CommentBody: "Verdict: approve. All good."}}
	RenderStructuredSummaries(plain)
	if plain[0].CommentBody != "Verdict: approve. All good." {
		t.Errorf("a prose summary must pass through untouched")
	}
}

func TestComputeImportanceCounts_SkipsInactiveRecords(t *testing.T) {
	r := &ReviewResult{Comments: []types.LineComment{
		{FilePath: "a.go", Importance: "CRITICAL"},
		{FilePath: "b.go", Importance: "MEDIUM", Inactive: true, State: StateRejected},
		{FilePath: "c.go", Importance: "LOW"},
	}}
	r.ComputeImportanceCounts()
	if r.CriticalCount != 1 || r.MediumCount != 0 || r.LowCount != 1 {
		t.Fatalf("counts = %d/%d/%d, inactive records must not count", r.CriticalCount, r.MediumCount, r.LowCount)
	}
}

func TestComputeImportanceCounts_SkipsNarrativeEntries(t *testing.T) {
	r := &ReviewResult{Comments: []types.LineComment{{FilePath: "SUMMARY", Importance: "CRITICAL"}, {FilePath: "CHECK", Importance: "MEDIUM"}, {FilePath: "a.go", Importance: "LOW"}}}
	r.ComputeImportanceCounts()
	if r.CriticalCount != 0 || r.MediumCount != 0 || r.LowCount != 1 {
		t.Fatalf("counts = %d/%d/%d", r.CriticalCount, r.MediumCount, r.LowCount)
	}
}

// pipeStderrProcess hands back a live, unbuffered stderr pipe: its Wait
// cannot return until someone reads what the "child" writes there.
type pipeStderrProcess struct {
	stdout *bytes.Buffer
	pr     *io.PipeReader
	pw     *io.PipeWriter
}

func (p *pipeStderrProcess) Stdout() io.Reader { return p.stdout }
func (p *pipeStderrProcess) Stderr() io.Reader { return p.pr }
func (p *pipeStderrProcess) Wait() error {
	_, _ = p.pw.Write([]byte("warning: written while the caller waits"))
	_ = p.pw.Close()
	return nil
}
func (p *pipeStderrProcess) Kill() error { return p.pw.Close() }

type staticSpawner struct{ proc SpawnedProcess }

func (s *staticSpawner) SpawnWithEnv(context.Context, string, []string, string, []string) (SpawnedProcess, error) {
	return s.proc, nil
}

func TestRunAgentReview_DrainsLivePipeStderrSoWaitCannotDeadlock(t *testing.T) {
	bare, sha := setupLocalBareRepo(t)
	cloneRoot := t.TempDir()
	seedAgentCache(t, cloneRoot, "acme", "example", bare)

	pr, pw := io.Pipe()
	spawner := &staticSpawner{proc: &pipeStderrProcess{
		stdout: bytes.NewBufferString(`{"type":"result","result":"[]"}` + "\n"),
		pr:     pr,
		pw:     pw,
	}}
	cfg := AgentConfig{
		CloneRootDir: cloneRoot,
		LogsDir:      t.TempDir(),
		WallClock:    time.Minute,
		MaxTurns:     10,
	}

	type outcome struct {
		out *AgentReview
		err error
	}
	done := make(chan outcome, 1)
	go func() {
		out, err := RunAgentReview(context.Background(), cfg, spawner, "acme", "example", "main", 1, sha, nil)
		done <- outcome{out, err}
	}()
	select {
	case got := <-done:
		if got.err != nil {
			t.Fatalf("RunAgentReview: %v", got.err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("RunAgentReview deadlocked on an undrained stderr pipe")
	}
}

func TestChangedLinesCountsAddedAndRemovedLinesOnly(t *testing.T) {
	diff := "diff --git a/x.go b/x.go\n--- a/x.go\n+++ b/x.go\n@@ -1,3 +1,3 @@\n keep\n-old\n+new\n+more\n"
	if got := changedLines(diff); got != 3 {
		t.Fatalf("changedLines = %d, want 3", got)
	}
}

func TestLiteWallClockTakesTheLongestBudget(t *testing.T) {
	sized := func(lines int) time.Duration {
		if lines >= 3000 {
			return 900 * time.Second
		}
		return 0
	}
	cfg := AgentConfig{WallClock: 360 * time.Second, CappedDiffWallClock: 420 * time.Second, SizeWallClock: sized}
	cases := []struct {
		diff liteDiff
		want time.Duration
	}{
		{liteDiff{ChangedLines: 100}, 360 * time.Second},
		{liteDiff{ChangedLines: 100, Truncated: true}, 420 * time.Second},
		{liteDiff{ChangedLines: 3200, Truncated: true}, 900 * time.Second},
	}
	for _, c := range cases {
		if got := liteWallClock(cfg, c.diff); got != c.want {
			t.Errorf("liteWallClock(%+v) = %s, want %s", c.diff, got, c.want)
		}
	}
	cfg.SizeWallClock = nil
	if got := liteWallClock(cfg, liteDiff{ChangedLines: 9000}); got != 360*time.Second {
		t.Errorf("without a size budget the wall clock stays: %s", got)
	}
}

func TestChangedLinesCountsSQLCommentLines(t *testing.T) {
	diff := "diff --git a/q.sql b/q.sql\n--- a/q.sql\n+++ b/q.sql\n@@ -1,2 +1,2 @@\n--- old comment\n+++ new comment\n select 1\n"
	if got := changedLines(diff); got != 2 {
		t.Fatalf("changedLines = %d, want the two comment lines counted", got)
	}
}

type blockingPipeProcess struct {
	ctx context.Context
}

func (p *blockingPipeProcess) Stdout() io.Reader { return p }
func (p *blockingPipeProcess) Read([]byte) (int, error) {
	<-p.ctx.Done()
	return 0, errors.New("read |0: file already closed")
}
func (p *blockingPipeProcess) Stderr() io.Reader { return bytes.NewReader(nil) }
func (p *blockingPipeProcess) Wait() error       { return errors.New("signal: killed") }
func (p *blockingPipeProcess) Kill() error       { return nil }

type ctxPipeKillSpawner struct{}

func (ctxPipeKillSpawner) SpawnWithEnv(ctx context.Context, _ string, _ []string, _ string, _ []string) (SpawnedProcess, error) {
	return &blockingPipeProcess{ctx: ctx}, nil
}

func TestRunAgentReview_WallClockKillReportsTimeoutNotPipeError(t *testing.T) {
	bare, sha := setupLocalBareRepo(t)
	cloneRoot := t.TempDir()
	seedAgentCache(t, cloneRoot, "acme", "example", bare)

	cfg := AgentConfig{
		CloneRootDir: cloneRoot,
		LogsDir:      t.TempDir(),
		WallClock:    20 * time.Millisecond,
		MaxTurns:     10,
	}
	_, err := RunAgentReview(context.Background(), cfg, ctxPipeKillSpawner{}, "acme", "example", "main", 1, sha, nil)
	if err == nil {
		t.Fatal("expected wall-clock timeout error, got nil")
	}
	if !errors.Is(err, ErrAgentWallClockTimeout) || !strings.Contains(err.Error(), "wall-clock timeout") {
		t.Fatalf("expected wall-clock timeout error, got: %v", err)
	}
	if strings.Contains(err.Error(), "file already closed") {
		t.Fatalf("raw pipe error leaked on wall-clock kill: %v", err)
	}
}
