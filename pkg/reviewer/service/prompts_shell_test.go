package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"pr-review-server/pkg/reviewer/payload"
	"pr-review-server/pkg/reviewer/runconfig"
)

// promptFixtures builds every review prompt shape from fixed inputs. rc nil
// is the wording for an agent with a shell.
func promptFixtures(t *testing.T, rc *reviewContext) map[string]string {
	t.Helper()
	files := []diffFile{
		{Path: "a/b.go", Status: "modified", Added: []string{"x", "y"}, Removed: []string{"z"}},
		{Path: "c.py", Status: "added", Added: []string{"q"}},
	}
	checks := []RequiredCheck{{ID: "CHK-shared-1", Source: "gate", Question: "Enumerate the consumers of each edited symbol (e.g. via git grep). SAFE = cite the command run + result showing every consumer is unaffected."}}
	scope := &payload.ReviewScope{InheritedPaths: []string{"lib.go"}}
	prContext := prContextSection("Tighten retries", "Body", nil) + scopeNote(scope, "main", rc)
	pipeline, err := buildAgentPromptContent("main", files, prContext, nil, nil, nil, checks, nil, rc)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{"pipeline": pipeline}
	diff := liteDiff{Context: rc, Text: "diff --git a/a/b.go b/a/b.go\n@@ -1 +1,2 @@\n-z\n+x\n+y\n", Source: diffSourceGit}
	for _, name := range []string{
		runconfig.PromptLiteArmA, runconfig.PromptLiteArmASub, runconfig.PromptLiteArmAV2,
		runconfig.PromptLiteArmAV2Sub, runconfig.PromptLiteArmAV3, runconfig.PromptLiteArmAV2Budget,
	} {
		out[name] = buildLitePrompt(name, "main", diff, prContext, nil, nil)
	}
	diff.Truncated = true
	out["lite_arm_a truncated"] = buildLitePrompt(runconfig.PromptLiteArmA, "main", diff, prContext, nil, nil)
	api := "diff --git a/big.txt b/big.txt\n@@ -0,0 +1 @@\n" + strings.Repeat("+a long added line of text\n", 4000)
	out["api truncated"] = renderedDiff(context.Background(), t.TempDir(), "main", api, nil, rc).Text
	return out
}

// shellEraPromptHashes are the SHA-256 of promptFixtures(t, nil) as built by
// the commit before review agents lost their shell.
var shellEraPromptHashes = map[string]string{
	"api truncated":        "abf1e7948bd8a5a75c155718061825024692a94f67d012e63194686f3e8c8b20",
	"lite_arm_a":           "1e66e92b50674429811a95a051781b4588c9fbb5d60e615b1f9cb85352d70441",
	"lite_arm_a truncated": "04eaf8576e2ac3d320d3fc0b14ad15de287f41230574d163df171e6fdd67a96b",
	"lite_arm_a_sub":       "965c16143b3c9ee036bd797a2fbdd8e3ba26d4fe25e800f02f657cfd1e1bc28a",
	"lite_arm_a_v2":        "1ed44c2daff382417db73bd7876f5b62f7711764cbc4b622e463ee3bf2dd70f9",
	"lite_arm_a_v2_budget": "19fc32dfd43c8db590b7eea9dae1690df168072d52713f1ec6812be0f86675dd",
	"lite_arm_a_v2_sub":    "3a76d8d39b44367f822b53334f8eeb420d469030c913ce79654112ffefb3ce19",
	"lite_arm_a_v3":        "1ed44c2daff382417db73bd7876f5b62f7711764cbc4b622e463ee3bf2dd70f9",
	"pipeline":             "78f8725d6e2821fc2e19383721144560350ef5b7abcd5579a5fe610ac37b7121",
}

func TestShellPromptsAreByteIdenticalToTheShellEra(t *testing.T) {
	got := promptFixtures(t, nil)
	if len(got) != len(shellEraPromptHashes) {
		t.Fatalf("fixtures = %d prompts, want %d", len(got), len(shellEraPromptHashes))
	}
	for name, prompt := range got {
		sum := sha256.Sum256([]byte(prompt))
		if hex.EncodeToString(sum[:]) != shellEraPromptHashes[name] {
			t.Errorf("%s: the prompt for an agent with a shell changed:\n%s", name, prompt)
		}
	}
}

var backticked = regexp.MustCompile("`[^`\n]+`")

// assertTellsNoCommand fails when prompt names a git command, a shell or a
// time budget, or backticks anything but a ref, a path or a code fence.
func assertTellsNoCommand(t *testing.T, name, prompt string, allowed ...string) {
	t.Helper()
	lower := strings.ToLower(prompt)
	for _, banned := range []string{"git diff", "git show", "git log", "git grep", "`git", "via git", "shell", "command run", "run directly", "minute", "fetch"} {
		if strings.Contains(lower, banned) {
			t.Errorf("%s: prompt for an agent without a shell says %q", name, banned)
		}
	}
	ok := map[string]bool{"`HEAD`": true, "`origin/main`": true, "`lib.go`": true}
	for _, a := range allowed {
		ok["`"+a+"`"] = true
	}
	for _, span := range backticked.FindAllString(strings.ReplaceAll(prompt, "```", ""), -1) {
		if !ok[span] {
			t.Errorf("%s: unexpected backticked text %s", name, span)
		}
	}
}

func TestNoShellPromptsNameTheContextFilesAndNoCommand(t *testing.T) {
	rc := &reviewContext{Dir: "/clones/pr1.ctx", DiffPath: "/clones/pr1.ctx/diff.patch", BaseDir: "/clones/pr1.ctx/base"}
	for name, prompt := range promptFixtures(t, rc) {
		assertTellsNoCommand(t, name, prompt, rc.DiffPath, rc.BaseDir+"/")
		for _, want := range []string{rc.DiffPath, rc.BaseDir + "/"} {
			if name != "api truncated" && !strings.Contains(prompt, want) {
				t.Errorf("%s: prompt does not name %s", name, want)
			}
		}
	}
	truncated := promptFixtures(t, rc)["api truncated"]
	if !strings.Contains(truncated, "the complete diff is in the file `/clones/pr1.ctx/diff.patch`") {
		t.Errorf("a truncated diff must point at the diff file:\n%s", truncated[len(truncated)-300:])
	}
}

func TestNoShellPromptsSayWhenThereIsNoBaseSnapshotOrDiffFile(t *testing.T) {
	rc := &reviewContext{Dir: "/clones/pr1.ctx", DiffPath: "/clones/pr1.ctx/diff.patch"}
	for name, prompt := range promptFixtures(t, rc) {
		assertTellsNoCommand(t, name, prompt, rc.DiffPath)
		if name != "api truncated" && !strings.Contains(prompt, "The base version of the code is not available for this review") {
			t.Errorf("%s: prompt does not say the base snapshot is missing", name)
		}
		if strings.Contains(prompt, "/base/") {
			t.Errorf("%s: prompt names a base directory that does not exist", name)
		}
	}
	for name, prompt := range promptFixtures(t, &reviewContext{}) {
		assertTellsNoCommand(t, name, prompt)
		if strings.Contains(prompt, "diff.patch") {
			t.Errorf("%s: prompt names a diff file that does not exist", name)
		}
	}
}

func TestNoShellRequiredChecksAskForSearchesNotCommands(t *testing.T) {
	prompt := promptFixtures(t, &reviewContext{})["pipeline"]
	for _, want := range []string{"EVIDENCE: <file:line read or search run + result>", "(e.g. by searching the checkout)", "cite the search run + result"} {
		if !strings.Contains(prompt, want) {
			t.Errorf("required checks without a shell must say %q", want)
		}
	}
}

// promptOfRun runs one review of the context repo and returns the argv the
// agent was started with and its context directory.
func promptOfRun(t *testing.T, cfg AgentConfig) (args []string, ctxDir string) {
	t.Helper()
	bare, sha := setupContextRepo(t)
	cloneRoot := t.TempDir()
	seedAgentCache(t, cloneRoot, "acme", "example", bare)
	spawner := &contextProbeSpawner{fakeSpawner: fakeSpawner{proc: &fakeProcess{
		stdout: bytes.NewBufferString(liteResultStream(`"[]"`)), stderr: &bytes.Buffer{}, killCh: make(chan struct{}),
	}}}
	cfg.CloneRootDir, cfg.LogsDir, cfg.WallClock, cfg.MaxTurns = cloneRoot, t.TempDir(), time.Minute, 10
	// A Codex run cannot parse the Claude stream, and the argv is what matters.
	_, _ = RunAgentReview(context.Background(), cfg, spawner, "acme", "example", "main", 1, sha, nil)
	if len(spawner.args) == 0 {
		t.Fatal("the agent was never spawned")
	}
	return spawner.args, spawner.ctxDir
}

func TestRunAgentReviewPromptsNameAbsoluteContextPathsOnBothBackends(t *testing.T) {
	cases := map[string]AgentConfig{
		"claude pipeline": {Model: "claude-fable-5-1", Prompt: runconfig.PromptPipeline, SkipGates: true},
		"claude lite":     {Model: "claude-fable-5-1", Prompt: runconfig.PromptLiteArmAV2, SkipGates: true},
		"claude lite sub": {Model: "claude-fable-5-1", Prompt: runconfig.PromptLiteArmAV2Sub, SkipGates: true, Tools: runconfig.ToolsWithAgent},
		"codex lite":      {Backend: AgentBackendOpenRouter, OpenRouterAPIKey: "sk-or-test-key-for-argv", Prompt: runconfig.PromptLiteArmAV2Budget, SkipGates: true},
	}
	for name, cfg := range cases {
		args, ctxDir := promptOfRun(t, cfg)
		prompt := args[1]
		if cfg.Backend == AgentBackendOpenRouter {
			prompt = args[len(args)-1]
		}
		diffPath, baseDir := filepath.Join(ctxDir, "diff.patch"), filepath.Join(ctxDir, "base")+"/"
		if !filepath.IsAbs(ctxDir) || !strings.Contains(prompt, diffPath) || !strings.Contains(prompt, baseDir) {
			t.Errorf("%s: prompt must name %s and %s", name, diffPath, baseDir)
		}
		assertTellsNoCommand(t, name, prompt, diffPath, baseDir, "added.txt", "gone.txt", "mod.txt")
	}
}

func TestRunAgentReviewWithTheShellOnKeepsTheGitWording(t *testing.T) {
	agentShellOn(t)
	args, _ := promptOfRun(t, AgentConfig{Model: "claude-fable-5-1", Prompt: runconfig.PromptLiteArmAV2, SkipGates: true})
	for _, want := range []string{"`git diff --find-renames -U12 origin/main...HEAD`", "use shell commands only to read surrounding code"} {
		if !strings.Contains(args[1], want) {
			t.Errorf("with the shell on the prompt must keep %q", want)
		}
	}
	if strings.Contains(args[1], ".ctx") {
		t.Error("with the shell on the prompt must not name a context directory")
	}
}

func TestCodexArgsDoNotDependOnTheShellSwitch(t *testing.T) {
	runtime, err := resolveAgentRuntime(AgentConfig{Backend: AgentBackendOpenRouter, OpenRouterAPIKey: "sk-or-test-key-for-argv"})
	if err != nil {
		t.Fatal(err)
	}
	off := strings.Join(runtime.argsWithToolsAndSchema("p", runconfig.ToolsDefault, ""), "\x00")
	agentShellOn(t)
	on := strings.Join(runtime.argsWithToolsAndSchema("p", runconfig.ToolsShell, ""), "\x00")
	if off != on || !strings.Contains(off, "--sandbox\x00read-only") {
		t.Errorf("Codex argv must be the same in both switch states:\n off: %q\n  on: %q", off, on)
	}
}
