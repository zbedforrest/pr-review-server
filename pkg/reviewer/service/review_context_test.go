package service

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"pr-review-server/pkg/reviewer/runconfig"
)

// setupContextRepo is a bare repo whose PR (refs/pull/1/head) modifies
// mod.txt, deletes gone.txt, adds added.txt and leaves keep.txt alone.
func setupContextRepo(t *testing.T) (bare, headSHA string) {
	t.Helper()
	skipIfNoGit(t)
	src := t.TempDir()
	run := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = src
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.com")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v (%s)", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	write := func(name, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(src, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	run("init", "-q", "-b", "main", ".")
	write("keep.txt", "kept\n")
	write("mod.txt", "old line\n")
	write("gone.txt", "deleted later\n")
	run("add", ".")
	run("commit", "-q", "-m", "initial")
	run("checkout", "-q", "-b", "feature")
	write("mod.txt", "new line\n")
	write("added.txt", "brand new\n")
	run("rm", "-q", "gone.txt")
	run("add", ".")
	run("commit", "-q", "-m", "pr commit")
	bare = t.TempDir()
	run("init", "-q", "--bare", bare)
	run("push", "-q", bare, "main:main")
	run("push", "-q", bare, "feature:refs/pull/1/head")
	return bare, run("rev-parse", "feature")
}

func checkoutContextRepo(t *testing.T) (cloneRoot, worktree string, cleanup func() error) {
	t.Helper()
	bare, sha := setupContextRepo(t)
	cloneRoot = t.TempDir()
	seedAgentCache(t, cloneRoot, "acme", "example", bare)
	worktree = filepath.Join(cloneRoot, "acme__example__pr1__i1__test")
	cleanup, err := cloneForAgent(context.Background(), cloneRoot, worktree, "acme", "example", "main", 1, sha, "", nil)
	if err != nil {
		t.Fatalf("cloneForAgent: %v", err)
	}
	return cloneRoot, worktree, cleanup
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(body)
}

func TestReviewContextIsOutsideTheWorktreeAndHoldsDiffAndBase(t *testing.T) {
	cloneRoot, worktree, cleanup := checkoutContextRepo(t)
	ctx := context.Background()
	scope := reviewScopeForWorktree(ctx, worktree, "acme/example", "", "main", "[test]")
	if scope == nil || scope.MergeBase == "" {
		t.Fatalf("scope = %+v, want a merge base", scope)
	}
	rc := ensureReviewContext(ctx, worktree, "main", "", scope, "[test]")

	if rc.Dir != worktree+".ctx" || filepath.Dir(rc.Dir) != filepath.Dir(worktree) {
		t.Fatalf("context dir = %q, want a sibling of %q", rc.Dir, worktree)
	}
	for _, path := range []string{rc.Dir, rc.DiffPath, rc.BaseDir} {
		if rel, err := filepath.Rel(worktree, path); err != nil || !strings.HasPrefix(rel, "..") {
			t.Errorf("%q is inside the worktree (rel %q, err %v)", path, rel, err)
		}
	}
	diff := readFile(t, rc.DiffPath)
	for _, want := range []string{"-old line", "+new line", "+brand new", "-deleted later"} {
		if !strings.Contains(diff, want) {
			t.Errorf("diff file lacks %q:\n%s", want, diff)
		}
	}
	if got := readFile(t, filepath.Join(rc.BaseDir, "mod.txt")); got != "old line\n" {
		t.Errorf("base mod.txt = %q, want the merge-base content", got)
	}
	if got := readFile(t, filepath.Join(rc.BaseDir, "gone.txt")); got != "deleted later\n" {
		t.Errorf("base gone.txt = %q, want the merge-base content", got)
	}
	for _, absent := range []string{"keep.txt", "added.txt"} {
		if _, err := os.Stat(filepath.Join(rc.BaseDir, absent)); !os.IsNotExist(err) {
			t.Errorf("base snapshot holds %s (err %v), want only paths the PR changed or deleted", absent, err)
		}
	}
	status, err := gitOutput(ctx, worktree, "status", "--porcelain")
	if err != nil || status != "" {
		t.Errorf("the worktree must stay clean, got %q (%v)", status, err)
	}
	if again := ensureReviewContext(ctx, worktree, "main", "", scope, "[test]"); again != rc {
		t.Error("a second call for the same worktree must return the context already built")
	}

	if err := cleanup(); err != nil {
		t.Fatalf("cleanup: %v", err)
	}
	for _, path := range []string{rc.Dir, worktree} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("%s still exists after cleanup (err %v)", path, err)
		}
	}
	list, err := gitOutput(ctx, AgentCacheDir(cloneRoot, "acme", "example"), "worktree", "list", "--porcelain")
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(list, "worktree "); n != 1 {
		t.Errorf("cache still registers %d worktrees after cleanup:\n%s", n, list)
	}
}

func TestReviewContextSkipsTheBaseSnapshotWithoutAMergeBase(t *testing.T) {
	_, worktree, cleanup := checkoutContextRepo(t)
	rc := ensureReviewContext(context.Background(), worktree, "main", "", nil, "[test]")
	if rc.BaseDir != "" {
		t.Errorf("base dir = %q, want none without a merge base", rc.BaseDir)
	}
	if rc.DiffPath == "" || !strings.Contains(readFile(t, rc.DiffPath), "+new line") {
		t.Errorf("the diff file must still be written, got %q", rc.DiffPath)
	}
	if err := cleanup(); err != nil {
		t.Fatalf("cleanup: %v", err)
	}
	if _, err := os.Stat(rc.Dir); !os.IsNotExist(err) {
		t.Errorf("context dir still exists after cleanup (err %v)", err)
	}
}

func TestReviewContextFallsBackToTheAPIDiff(t *testing.T) {
	_, worktree, cleanup := checkoutContextRepo(t)
	defer func() { _ = cleanup() }()
	apiDiff := "diff --git a/mod.txt b/mod.txt\n--- a/mod.txt\n+++ b/mod.txt\n@@ -1 +1 @@\n-old line\n+new line\n"
	rc := ensureReviewContext(context.Background(), worktree, "no-such-branch", apiDiff, nil, "[test]")
	if rc.DiffPath == "" || readFile(t, rc.DiffPath) != apiDiff {
		t.Errorf("diff file must hold the API diff when git cannot produce one, got %q", rc.DiffPath)
	}
}

// contextProbeSpawner records what the review context held at spawn time.
type contextProbeSpawner struct {
	fakeSpawner
	ctxDir   string
	diff     string
	baseFile string
}

func (s *contextProbeSpawner) SpawnWithEnv(ctx context.Context, name string, args []string, dir string, env []string) (SpawnedProcess, error) {
	s.ctxDir = dir + ".ctx"
	if body, err := os.ReadFile(filepath.Join(s.ctxDir, "diff.patch")); err == nil {
		s.diff = string(body)
	}
	if body, err := os.ReadFile(filepath.Join(s.ctxDir, "base", "mod.txt")); err == nil {
		s.baseFile = string(body)
	}
	return s.fakeSpawner.SpawnWithEnv(ctx, name, args, dir, env)
}

func runContextReview(t *testing.T, cfg AgentConfig) *contextProbeSpawner {
	t.Helper()
	bare, sha := setupContextRepo(t)
	cloneRoot := t.TempDir()
	seedAgentCache(t, cloneRoot, "acme", "example", bare)
	spawner := &contextProbeSpawner{fakeSpawner: fakeSpawner{proc: &fakeProcess{
		stdout: bytes.NewBufferString(liteResultStream(`"[]"`)), stderr: &bytes.Buffer{}, killCh: make(chan struct{}),
	}}}
	cfg.CloneRootDir, cfg.LogsDir, cfg.WallClock, cfg.MaxTurns = cloneRoot, t.TempDir(), time.Minute, 10
	if _, err := RunAgentReview(context.Background(), cfg, spawner, "acme", "example", "main", 1, sha, nil); err != nil {
		t.Fatalf("RunAgentReview: %v", err)
	}
	return spawner
}

func TestRunAgentReviewGivesTheAgentAContextDirAndRemovesIt(t *testing.T) {
	for _, prompt := range []string{runconfig.PromptPipeline, runconfig.PromptLiteArmAV2} {
		spawner := runContextReview(t, AgentConfig{Model: "claude-fable-5-1", Prompt: prompt, SkipGates: true})
		if !strings.Contains(spawner.diff, "+new line") || spawner.baseFile != "old line\n" {
			t.Errorf("%s: at spawn the context held diff %q and base mod.txt %q", prompt, spawner.diff, spawner.baseFile)
		}
		if got := argValue(spawner.args, "--add-dir"); got != spawner.ctxDir {
			t.Errorf("%s: --add-dir = %q, want %q", prompt, got, spawner.ctxDir)
		}
		if _, err := os.Stat(spawner.ctxDir); !os.IsNotExist(err) {
			t.Errorf("%s: context dir still exists after the run (err %v)", prompt, err)
		}
	}
}

func TestRunAgentReviewRemovesTheContextDirWhenTheAgentFails(t *testing.T) {
	bare, sha := setupContextRepo(t)
	cloneRoot := t.TempDir()
	seedAgentCache(t, cloneRoot, "acme", "example", bare)
	spawner := &contextProbeSpawner{fakeSpawner: fakeSpawner{proc: &fakeProcess{
		stdout: bytes.NewBufferString(`{"type":"result","subtype":"error_during_execution","is_error":true,"result":"boom"}` + "\n"),
		stderr: &bytes.Buffer{}, killCh: make(chan struct{}),
	}}}
	cfg := AgentConfig{Model: "claude-fable-5-1", Prompt: runconfig.PromptLiteArmAV2, SkipGates: true,
		CloneRootDir: cloneRoot, LogsDir: t.TempDir(), WallClock: time.Minute, MaxTurns: 10}
	if _, err := RunAgentReview(context.Background(), cfg, spawner, "acme", "example", "main", 1, sha, nil); err == nil {
		t.Fatal("the run must fail")
	}
	if spawner.diff == "" {
		t.Fatal("the context was never built")
	}
	if _, err := os.Stat(spawner.ctxDir); !os.IsNotExist(err) {
		t.Errorf("context dir still exists after a failed run (err %v)", err)
	}
}

func TestRunAgentReviewWritesNoContextDirWithTheShellOn(t *testing.T) {
	agentShellOn(t)
	spawner := runContextReview(t, AgentConfig{Model: "claude-fable-5-1", Prompt: runconfig.PromptLiteArmAV2, SkipGates: true})
	if spawner.diff != "" || spawner.baseFile != "" {
		t.Errorf("with the shell on no context is written, got diff %q base %q", spawner.diff, spawner.baseFile)
	}
	if got := argValue(spawner.args, "--add-dir"); got != "" {
		t.Errorf("--add-dir = %q, want none with the shell on", got)
	}
}
