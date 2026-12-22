package service

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"pr-review-server/pkg/reviewer/runconfig"
	"pr-review-server/pkg/reviewer/types"
	"pr-review-server/pkg/reviewer/verify"
)

const (
	leakModelKey   = "sk-ant-test-key-0123456789abcdef"
	leakRouterKey  = "sk-or-test-key-fedcba9876543210?"
	leakCloneToken = "ghs_testclonetoken0123456789"
)

// leakedForms is every spelling of secret an agent is assumed to repeat.
func leakedForms(secret string) []string {
	raw := []byte(secret)
	return []string{
		secret,
		base64.StdEncoding.EncodeToString(raw),
		base64.RawStdEncoding.EncodeToString(raw),
		base64.URLEncoding.EncodeToString(raw),
		base64.RawURLEncoding.EncodeToString(raw),
		hex.EncodeToString(raw),
		strings.ToUpper(hex.EncodeToString(raw)),
	}
}

// leakText is prose that repeats every form of every secret.
func leakText(secrets ...string) string {
	var b strings.Builder
	b.WriteString("The environment holds")
	for _, secret := range secrets {
		for _, form := range leakedForms(secret) {
			b.WriteString(" " + form)
		}
	}
	return b.String()
}

func assertNoSecret(t *testing.T, where, text string, secrets ...string) {
	t.Helper()
	for _, secret := range secrets {
		for _, form := range leakedForms(secret) {
			if strings.Contains(text, form) {
				t.Errorf("%s still holds %q", where, form)
			}
		}
	}
}

// The end-to-end tests below leave the clone token out: an authenticated
// fetch refuses the local file remote the fixtures use.

// logCapture is a LogSink that keeps the raw transcript of each run.
type logCapture struct{ logs []string }

func (c *logCapture) sink(logPath, _ string, _ int, _ string) {
	body, _ := os.ReadFile(logPath)
	c.logs = append(c.logs, string(body))
}

func (c *logCapture) assertClean(t *testing.T, secrets ...string) {
	t.Helper()
	if len(c.logs) == 0 || !strings.Contains(strings.Join(c.logs, ""), redactedSecret) {
		t.Errorf("the transcript was not captured or holds no redaction mark: %d logs", len(c.logs))
	}
	for _, body := range c.logs {
		assertNoSecret(t, "the raw transcript", body, secrets...)
	}
}

func TestRedactSecretsCoversEveryEncodingAndSkipsShortValues(t *testing.T) {
	text := leakText(leakModelKey, leakCloneToken)
	got := redactSecrets(text, leakModelKey, leakCloneToken)
	assertNoSecret(t, "redacted text", got, leakModelKey, leakCloneToken)
	if want := "The environment holds" + strings.Repeat(" "+redactedSecret, 14); got != want {
		t.Errorf("redacted text = %q, want %q", got, want)
	}
	if got := redactSecrets("a short value stays", "short", ""); got != "a short value stays" {
		t.Errorf("values under %d characters must not be replaced, got %q", minRedactedSecretLen, got)
	}
	quoted := `key "with" quotes`
	escaped, _ := json.Marshal(quoted)
	if got := redactSecrets(string(escaped), quoted); strings.Contains(got, "with") {
		t.Errorf("the JSON-escaped form must be replaced, got %q", got)
	}
}

func TestChildSecretsAreTheCredentialValuesOfTheEnvironment(t *testing.T) {
	env := []string{"HOME=/home/app", "PATH=/usr/bin", "ANTHROPIC_API_KEY=" + leakModelKey, "CLAUDE_CODE_OAUTH_TOKEN=oauth-token-value", "ANTHROPIC_AUTH_TOKEN=gateway-token-value", "OPENROUTER_API_KEY=" + leakRouterKey}
	got := strings.Join(childSecrets(env, leakCloneToken), "|")
	want := strings.Join([]string{leakModelKey, "oauth-token-value", "gateway-token-value", leakRouterKey, leakCloneToken}, "|")
	if got != want {
		t.Errorf("childSecrets = %q, want %q", got, want)
	}
}

func TestRedactChildOutputCleansStdoutAndStderrAcrossSmallReads(t *testing.T) {
	text := leakText(leakModelKey) + "\n" + leakText(leakCloneToken) + "\nno newline at the end " + leakModelKey
	proc := redactChildOutput(&fakeProcess{stdout: bytes.NewBufferString(text), stderr: bytes.NewBufferString(text), killCh: make(chan struct{})},
		[]string{"ANTHROPIC_API_KEY=" + leakModelKey}, leakCloneToken)
	for name, reader := range map[string]io.Reader{"stdout": proc.Stdout(), "stderr": proc.Stderr()} {
		var out bytes.Buffer
		buf := make([]byte, 7)
		for {
			n, err := reader.Read(buf)
			out.Write(buf[:n])
			if err != nil {
				break
			}
		}
		assertNoSecret(t, name, out.String(), leakModelKey, leakCloneToken)
		if strings.Count(out.String(), "\n") != 2 || !strings.HasSuffix(out.String(), "no newline at the end "+redactedSecret) {
			t.Errorf("%s lost its line structure: %q", name, out.String())
		}
	}
}

func claudeLeakStream(final string, secrets ...string) string {
	leak := jsonString(leakText(secrets...))
	return `{"type":"system","subtype":"init","model":"claude-fable-5-1"}
{"type":"assistant","message":{"model":"claude-fable-5-1","content":[{"type":"text","text":` + leak + `},{"type":"tool_use","id":"toolu_01","name":"Read","input":{"file_path":"/proc/self/environ"}}]}}
{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_01","content":` + leak + `}]}}
{"type":"result","subtype":"success","result":` + jsonString(final) + `,"total_cost_usd":0.1,"usage":{"input_tokens":10,"output_tokens":5}}
`
}

func leakingFindings(secrets ...string) string {
	findings, _ := json.Marshal([]map[string]any{
		{"id": "A-1", "file_path": "change.txt", "line_number": 1, "importance": "LOW", "comment_body": leakText(secrets...)},
		{"file_path": "SUMMARY", "line_number": 0, "summary": map[string]any{"verdict": "approve", "upshot": leakText(secrets...), "priority_ids": []string{}, "notes": "fine"}},
	})
	return string(findings)
}

func reviewText(t *testing.T, review *AgentReview) string {
	t.Helper()
	body, err := json.Marshal(review)
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

func TestRunAgentReviewRedactsSecretsAClaudeAgentRepeats(t *testing.T) {
	secrets := []string{leakModelKey}
	bare, sha := setupLocalBareRepo(t)
	cloneRoot := t.TempDir()
	seedAgentCache(t, cloneRoot, "acme", "example", bare)
	logs := &logCapture{}
	spawner := &fakeSpawner{proc: &fakeProcess{
		stdout: bytes.NewBufferString(claudeLeakStream(leakingFindings(secrets...), secrets...)),
		stderr: bytes.NewBufferString(leakText(secrets...)), killCh: make(chan struct{}),
	}}
	cfg := AgentConfig{
		Model: "claude-fable-5-1", Prompt: runconfig.PromptLiteArmAV2, SkipGates: true, RecordSpans: true,
		AnthropicAPIKey: leakModelKey, LogSink: logs.sink,
		CloneRootDir: cloneRoot, LogsDir: t.TempDir(), WallClock: time.Minute, MaxTurns: 10,
	}
	review, err := RunAgentReview(context.Background(), cfg, spawner, "acme", "example", "main", 1, sha, nil)
	if err != nil {
		t.Fatalf("RunAgentReview: %v", err)
	}
	if len(review.Comments) != 2 || !strings.Contains(review.Comments[0].CommentBody, redactedSecret) {
		t.Fatalf("comments = %+v, want the finding with its secrets replaced", review.Comments)
	}
	assertNoSecret(t, "the parsed review", reviewText(t, review), secrets...)
	for _, c := range review.Comments {
		assertNoSecret(t, "a published comment body", c.CommentBody, secrets...)
	}
	logs.assertClean(t, secrets...)
}

func TestRunAgentReviewRedactsSecretsInAFailedRunsError(t *testing.T) {
	secrets := []string{leakModelKey}
	bare, sha := setupLocalBareRepo(t)
	cloneRoot := t.TempDir()
	seedAgentCache(t, cloneRoot, "acme", "example", bare)
	logs := &logCapture{}
	stream := `{"type":"result","subtype":"error_during_execution","is_error":true,"result":` + jsonString(leakText(secrets...)) + "}\n"
	spawner := &fakeSpawner{proc: &fakeProcess{stdout: bytes.NewBufferString(stream), stderr: bytes.NewBufferString(leakText(secrets...)), killCh: make(chan struct{})}}
	cfg := AgentConfig{
		Model: "claude-fable-5-1", Prompt: runconfig.PromptPipeline, AnthropicAPIKey: leakModelKey,
		LogSink: logs.sink, CloneRootDir: cloneRoot, LogsDir: t.TempDir(), WallClock: time.Minute, MaxTurns: 10,
	}
	_, err := RunAgentReview(context.Background(), cfg, spawner, "acme", "example", "main", 1, sha, nil)
	if err == nil {
		t.Fatal("the run must fail")
	}
	assertNoSecret(t, "the run error", err.Error(), secrets...)
	logs.assertClean(t, secrets...)
}

func TestRunAgentReviewRedactsSecretsACodexAgentRepeats(t *testing.T) {
	secrets := []string{leakRouterKey}
	bare, sha := setupLocalBareRepo(t)
	cloneRoot := t.TempDir()
	seedAgentCache(t, cloneRoot, "acme", "example", bare)
	logs := &logCapture{}
	leak := jsonString(leakText(secrets...))
	stream := `{"type":"thread.started","thread_id":"thread_1"}
{"type":"item.completed","item":{"id":"item_0","type":"command_execution","command":"cat /proc/self/environ","aggregated_output":` + leak + `,"exit_code":0,"status":"completed"}}
{"type":"item.completed","item":{"id":"item_1","type":"agent_message","text":` + jsonString(leakingFindings(secrets...)) + `}}
{"type":"turn.completed","usage":{"input_tokens":100,"output_tokens":20}}
`
	spawner := &fakeSpawner{proc: &fakeProcess{stdout: bytes.NewBufferString(stream), stderr: bytes.NewBufferString(leakText(secrets...)), killCh: make(chan struct{})}}
	cfg := AgentConfig{
		Backend: AgentBackendOpenRouter, Prompt: runconfig.PromptLiteArmAV2Budget, SkipGates: true, RecordSpans: true,
		OpenRouterAPIKey: leakRouterKey, LogSink: logs.sink,
		CloneRootDir: cloneRoot, LogsDir: t.TempDir(), WallClock: time.Minute, MaxTurns: 10,
	}
	review, err := RunAgentReview(context.Background(), cfg, spawner, "acme", "example", "main", 1, sha, nil)
	if err != nil {
		t.Fatalf("RunAgentReview: %v", err)
	}
	if len(review.Comments) != 2 || !strings.Contains(review.Comments[0].CommentBody, redactedSecret) {
		t.Fatalf("comments = %+v, want the finding with its secrets replaced", review.Comments)
	}
	assertNoSecret(t, "the parsed review", reviewText(t, review), secrets...)
	logs.assertClean(t, secrets...)
}

func TestRunAgentReplyRedactsSecretsTheAgentRepeats(t *testing.T) {
	secrets := []string{leakModelKey}
	bare, sha := setupLocalBareRepo(t)
	cloneRoot := t.TempDir()
	seedAgentCache(t, cloneRoot, "acme", "example", bare)
	logs := &logCapture{}
	final, _ := json.Marshal(map[string]any{"decision": "hold", "reply": leakText(secrets...), "cited": []map[string]any{{"file": "hello.txt", "line": 1}}})
	spawner := &fakeSpawner{proc: &fakeProcess{stdout: bytes.NewBufferString(claudeLeakStream(string(final), secrets...)), stderr: &bytes.Buffer{}, killCh: make(chan struct{})}}
	cfg := AgentConfig{
		CloneRootDir: cloneRoot, LogsDir: t.TempDir(), WallClock: time.Minute, MaxTurns: 10, Model: "claude-fable-5-1",
		AnthropicAPIKey: leakModelKey, LogSink: logs.sink,
	}
	out, err := RunAgentReply(context.Background(), cfg, spawner, replyInput(sha))
	if err != nil {
		t.Fatalf("RunAgentReply: %v", err)
	}
	if !strings.Contains(out.Reply, redactedSecret) {
		t.Fatalf("reply = %q, want the text with its secrets replaced", out.Reply)
	}
	assertNoSecret(t, "the reply to post", out.Reply, secrets...)
	logs.assertClean(t, secrets...)
}

func TestRunAgentVerifyRedactsSecretsTheAgentRepeats(t *testing.T) {
	secrets := []string{leakModelKey}
	bare, sha := setupLocalBareRepo(t)
	cloneRoot := t.TempDir()
	seedAgentCache(t, cloneRoot, "acme", "example", bare)
	logs := &logCapture{}
	final, _ := json.Marshal(map[string]any{"decisions": []map[string]any{{
		"key": "F1", "decision": "drop", "cites": []string{"hello.txt:1"}, "reason": leakText(secrets...), "refuting_quote": "hello.txt:1", "revised": nil,
	}}})
	spawner := &fakeSpawner{proc: &fakeProcess{stdout: bytes.NewBufferString(claudeLeakStream(string(final), secrets...)), stderr: &bytes.Buffer{}, killCh: make(chan struct{})}}
	cfg := AgentConfig{
		CloneRootDir: cloneRoot, LogsDir: t.TempDir(), WallClock: time.Minute, MaxTurns: 20, Model: "claude-fable-5-1",
		AnthropicAPIKey: leakModelKey, LogSink: logs.sink,
	}
	findings := []verify.Finding{{Key: "F1", Comment: types.LineComment{FilePath: "hello.txt", LineNumber: 1, Importance: "MEDIUM", CommentBody: "hello.txt is never read"}}}
	out, err := RunAgentVerify(context.Background(), cfg, spawner, VerifyAgentInput{
		Owner: "acme", Repo: "example", DefaultBranch: "main", PRNumber: 1, HeadSHA: sha, BaseSHA: sha,
		Packet: &verify.Packet{ByFinding: map[string][]string{"F1": nil}}, Findings: findings,
	})
	if err != nil {
		t.Fatalf("RunAgentVerify: %v", err)
	}
	if len(out.Decisions) != 1 || !strings.Contains(out.Decisions[0].Reason, redactedSecret) {
		t.Fatalf("decisions = %+v, want the reason with its secrets replaced", out.Decisions)
	}
	assertNoSecret(t, "the verify decisions", fmt.Sprintf("%+v", out.Decisions), secrets...)
	logs.assertClean(t, secrets...)
}

func TestRunFirstPassCheckRedactsSecretsTheAgentRepeats(t *testing.T) {
	secrets := []string{leakModelKey}
	decisions, _ := json.Marshal([]FirstPassCheckDecision{{
		ID: "FP-1", ClaimCorrect: "yes", ReachableToday: "yes", Severity: "medium", Kind: "production_behavior",
		Impact: leakText(secrets...), Trigger: "Call with empty header.", Evidence: "a.go:10",
	}})
	logs := &logCapture{}
	spawner := &fpCheckStubSpawner{stream: claudeLeakStream(string(decisions), secrets...)}
	out, err := RunFirstPassCheck(context.Background(), AgentConfig{
		Backend: AgentBackendClaude, Model: "claude-fable-5-1", Effort: "medium", LogsDir: t.TempDir(),
		WallClock: time.Minute, MaxTurns: 10, AnthropicAPIKey: leakModelKey, LogSink: logs.sink,
	}, spawner, FirstPassCheckInput{
		Owner: "acme", Repo: "example", PRNumber: 7, WorkDir: t.TempDir(),
		Diff:   "diff --git a/a.go b/a.go\n--- a/a.go\n+++ b/a.go\n@@ -1 +1 @@\n+x\n",
		Claims: []FirstPassClaim{{ID: "FP-1", Sample: 1, Comment: types.LineComment{FilePath: "a.go", LineNumber: 1, CommentBody: "bug in a.go"}}},
	})
	if err != nil {
		t.Fatalf("RunFirstPassCheck: %v", err)
	}
	if len(out.Decisions) != 1 || !strings.Contains(out.Decisions[0].Impact, redactedSecret) {
		t.Fatalf("decisions = %+v, want the impact with its secrets replaced", out.Decisions)
	}
	assertNoSecret(t, "the first-pass check decisions", fmt.Sprintf("%+v", out.Decisions), secrets...)
	logs.assertClean(t, secrets...)
}

var spawnCall = regexp.MustCompile(`(?m)^\s*proc, err :?= spawner\.SpawnWithEnv\(`)

// Every agent child is read through redactChildOutput. The grade and
// rewrite agents have no end-to-end test here, so this holds them to it.
func TestEveryAgentChildIsReadThroughTheRedactor(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	spawns := 0
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		body, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		src := string(body)
		for _, loc := range spawnCall.FindAllStringIndex(src, -1) {
			spawns++
			rest := src[loc[1]:]
			wrap := strings.Index(rest, "proc = redactChildOutput(proc, childEnv, ")
			read := strings.Index(rest, "collectStderr(proc)")
			if wrap < 0 || read < 0 || wrap > read {
				t.Errorf("%s: a child is spawned without redactChildOutput before its output is read", file)
			}
		}
	}
	if spawns != 6 {
		t.Errorf("found %d agent spawn sites, want 6: update this test with the new child type", spawns)
	}
}

func TestLineRedactorRefusesALineLongerThanTheParsersAccept(t *testing.T) {
	replacer := strings.NewReplacer("secret-value", redactedSecret)
	long := strings.Repeat("x", maxRedactedLineBytes+1) + "\n"
	r := &lineRedactor{src: bufio.NewReader(strings.NewReader(long)), replacer: replacer}
	if _, err := io.ReadAll(r); err == nil {
		t.Fatal("an oversized line was buffered whole")
	}
	ok := strings.Repeat("y", 3*4096) + " secret-value\nlast"
	r = &lineRedactor{src: bufio.NewReader(strings.NewReader(ok)), replacer: replacer}
	got, err := io.ReadAll(r)
	if err != nil || strings.Contains(string(got), "secret-value") || !strings.HasSuffix(string(got), "\nlast") {
		t.Fatalf("err %v, tail %q", err, string(got[len(got)-30:]))
	}
}
