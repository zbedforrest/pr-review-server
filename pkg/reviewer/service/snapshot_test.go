package service

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"pr-review-server/github"
)

type snapshotRepo struct {
	url                                  string
	baseSHA, headSHA, fixSHA, baseTipSHA string
}

// setupSnapshotRepo builds main c1, a PR whose first commit edits hello.txt
// and adds new.txt, a second PR commit that fixes hello.txt, and a later
// commit on main. refs/pull/1/head points at the fix.
func setupSnapshotRepo(t *testing.T) snapshotRepo {
	t.Helper()
	skipIfNoGit(t)
	src := t.TempDir()
	run := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = src
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.com", "GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.com")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v (%s)", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	commit := func(message string, files map[string]string) string {
		t.Helper()
		for name, body := range files {
			if err := os.WriteFile(filepath.Join(src, name), []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		run("add", ".")
		run("commit", "-q", "-m", message)
		return run("rev-parse", "HEAD")
	}
	run("init", "-q", "-b", "main", ".")
	r := snapshotRepo{baseSHA: commit("c1", map[string]string{"hello.txt": "hi\n"})}
	run("checkout", "-q", "-b", "feat")
	r.headSHA = commit("pr commit", map[string]string{"hello.txt": "hi buggy\n", "new.txt": "added\n"})
	r.fixSHA = commit("fix pushed later", map[string]string{"hello.txt": "hi fixed\n"})
	run("checkout", "-q", "main")
	r.baseTipSHA = commit("c2", map[string]string{"other.txt": "moved\n"})

	bare := t.TempDir()
	gitIn(t, bare, "init", "-q", "--bare", "-b", "main", ".")
	gitIn(t, bare, "config", "uploadpack.allowAnySHA1InWant", "true")
	run("push", "-q", bare, "main:main", "feat:refs/pull/1/head")
	r.url = "file://" + bare
	return r
}

func TestLoadSnapshotInputs_ReadsThePastHeadAgainstTheGivenBase(t *testing.T) {
	r := setupSnapshotRepo(t)
	pinnedCloneURL(t, r.url)
	cloneRoot := t.TempDir()
	snap := Snapshot{HeadSHA: r.headSHA, BaseSHA: r.baseSHA, BaseRef: "main", Title: "then", Body: "body then"}

	inputs, err := LoadSnapshotInputs(context.Background(), cloneRoot, "acme", "example", 1, "", snap, true)
	if err != nil {
		t.Fatalf("LoadSnapshotInputs: %v", err)
	}
	if !strings.Contains(inputs.Diff, "+hi buggy") || !strings.Contains(inputs.Diff, "new.txt") {
		t.Fatalf("diff must be the snapshot head against the base:\n%s", inputs.Diff)
	}
	if strings.Contains(inputs.Diff, "fixed") || strings.Contains(inputs.Diff, "other.txt") {
		t.Fatalf("diff must not hold the later fix or the later base:\n%s", inputs.Diff)
	}
	if want := "--- FILE: hello.txt ---\nhi\n\n\n"; inputs.FileContext != want {
		t.Fatalf("file context = %q, want the base content of the modified file only: %q", inputs.FileContext, want)
	}

	dir := filepath.Join(cloneRoot, "wt")
	pin := snap.Pin()
	cleanup, err := cloneForAgent(context.Background(), cloneRoot, dir, "acme", "example", "main", 1, r.headSHA, "", &pin)
	if err != nil {
		t.Fatalf("cloneForAgent: %v", err)
	}
	defer func() { _ = cleanup() }()
	if got := strings.TrimSpace(gitIn(t, dir, "rev-parse", "HEAD")); got != r.headSHA {
		t.Fatalf("worktree HEAD = %s, want the snapshot head %s", got, r.headSHA)
	}
	if got := strings.TrimSpace(gitIn(t, dir, "rev-parse", "origin/main")); got != r.baseSHA {
		t.Fatalf("origin/main = %s, want the snapshot base %s", got, r.baseSHA)
	}
	for name, sha := range map[string]string{"later PR commit": r.fixSHA, "later base commit": r.baseTipSHA} {
		if gitOK(dir, "cat-file", "-e", sha+"^{commit}") {
			t.Fatalf("the %s must not exist in the snapshot clone", name)
		}
	}
}

func TestSnapshotPin_KeepsEachSnapshotInItsOwnClone(t *testing.T) {
	a := Snapshot{HeadSHA: strings.Repeat("a", 40), BaseSHA: strings.Repeat("b", 40)}.Pin()
	b := Snapshot{HeadSHA: strings.Repeat("c", 40), BaseSHA: strings.Repeat("b", 40)}.Pin()
	if a.BaseSHA != strings.Repeat("b", 40) || a.MergeCommitSHA != "" {
		t.Fatalf("pin = %+v, want the snapshot base and no merge commit", a)
	}
	sameShort := Snapshot{HeadSHA: strings.Repeat("a", 39) + "f", BaseSHA: strings.Repeat("b", 40)}.Pin()
	if sameShort.CacheTag == a.CacheTag {
		t.Fatalf("heads sharing a short SHA must not share a clone: %s", a.CacheTag)
	}
	live, _ := pinnedCacheFor("/clones", "acme", "example", 1, "")
	first, _ := pinnedCacheFor("/clones", "acme", "example", 1, a.CacheTag)
	second, _ := pinnedCacheFor("/clones", "acme", "example", 1, b.CacheTag)
	if first.dir == live.dir || first.dir == second.dir || first.key == second.key {
		t.Fatalf("clones must differ: live=%s first=%s second=%s", live.dir, first.dir, second.dir)
	}
}

func TestFetchPRInputs_SnapshotReadsNothingFromGitHub(t *testing.T) {
	live := func(call string) {
		t.Helper()
		t.Errorf("a snapshot review must not call GitHub %s", call)
	}
	gh := &MockGithubClient{
		GetReviewPRFunc: func(string, string, string, int) (github.PR, error) {
			live("GetReviewPR")
			return github.PR{Title: "now", Body: "body now"}, nil
		},
		GetPRDiffFunc: func(string, string, string, int) (string, error) {
			live("GetPRDiff")
			return "live diff", nil
		},
		GetPRFilesFunc: func(string, string, string, int) ([]github.PRFile, error) {
			live("GetPRFiles")
			return nil, nil
		},
		GetPRCommentsFunc: func(string, string, string, int) ([]github.PRComment, error) {
			live("GetPRComments")
			return nil, nil
		},
	}
	svc := NewService(gh, &MockLLMClient{}, nil)
	snapshot := &SnapshotInputs{
		Snapshot: Snapshot{HeadSHA: strings.Repeat("a", 40), BaseSHA: strings.Repeat("b", 40), BaseRef: "main", Title: "then", Body: "body then"},
		Diff:     "snapshot diff", FileContext: "snapshot context",
	}

	got, err := svc.FetchPRInputs(context.Background(), PerformReviewConfig{Owner: "acme", RepoName: "example", PRNumber: 1, GitHub: true, Snapshot: snapshot})
	if err != nil {
		t.Fatalf("FetchPRInputs: %v", err)
	}
	if got.PRTitle != "then" || got.PRBody != "body then" || got.Diff != "snapshot diff" || got.BaseRef != "main" || got.Merged {
		t.Fatalf("inputs = %+v, want the snapshot's title, body, diff and base ref, unmerged", got)
	}

	data, err := svc.fetchPRData(context.Background(), PerformReviewConfig{Snapshot: snapshot, GitHub: true})
	if err != nil {
		t.Fatalf("fetchPRData: %v", err)
	}
	if data.FileContext != "snapshot context" || len(data.ExistingComments) != 0 || data.PR.Head.SHA != snapshot.HeadSHA {
		t.Fatalf("data = %+v, want the snapshot context, its head and no review comments", data)
	}
}

func TestDropSnapshotClone_RemovesTheCloneOnceNothingUsesIt(t *testing.T) {
	r := setupSnapshotRepo(t)
	pinnedCloneURL(t, r.url)
	cloneRoot := t.TempDir()
	snap := Snapshot{HeadSHA: r.headSHA, BaseSHA: r.baseSHA, BaseRef: "main", Title: "then"}
	cache, err := pinnedCacheFor(cloneRoot, "acme", "example", 1, snap.Pin().CacheTag)
	if err != nil {
		t.Fatal(err)
	}
	exists := func() bool {
		_, err := os.Stat(cache.dir)
		return err == nil
	}

	if _, err := LoadSnapshotInputs(context.Background(), cloneRoot, "acme", "example", 1, "", snap, false); err != nil {
		t.Fatalf("LoadSnapshotInputs: %v", err)
	}
	if !exists() {
		t.Fatal("the clone must stay for the agent stage")
	}
	release := acquireCacheUse(cache.key)
	DropSnapshotClone(cloneRoot, "acme", "example", 1, snap)
	if !exists() {
		t.Fatal("a clone in use must not be removed")
	}
	release()
	DropSnapshotClone(cloneRoot, "acme", "example", 1, snap)
	if exists() {
		t.Fatal("the clone must be removed once the run ends")
	}

	unfetchable := snap
	unfetchable.BaseSHA = strings.Repeat("e", 40)
	failed, err := pinnedCacheFor(cloneRoot, "acme", "example", 1, unfetchable.Pin().CacheTag)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := LoadSnapshotInputs(context.Background(), cloneRoot, "acme", "example", 1, "", unfetchable, false); err == nil {
		t.Fatal("a base the remote does not have must fail")
	}
	DropSnapshotClone(cloneRoot, "acme", "example", 1, unfetchable)
	if _, err := os.Stat(failed.dir); err == nil {
		t.Fatal("a failed load must leave no clone behind")
	}
}
