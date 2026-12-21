package service

import (
	"bytes"
	"context"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"pr-review-server/pkg/reviewer/payload"
)

// reviewContext is what the server writes beside a PR worktree for an agent
// that has no shell: the complete diff as a file and the base version of the
// files the PR changes. It lives outside the worktree, so a PR cannot plant
// or shadow it and it never shows up as a repository file.
type reviewContext struct {
	Dir string
	// DiffPath is the complete diff, "" when none could be written.
	DiffPath string
	// BaseDir holds the merge-base version of every path the PR changes or
	// deletes, "" when the merge base is unknown.
	BaseDir string
}

type reviewContextEntry struct {
	once sync.Once
	rc   *reviewContext
}

// reviewContexts holds one entry per worktree, so the runs that share a
// checkout build its context once.
var reviewContexts sync.Map

func reviewContextDir(worktree string) string {
	return worktree + ".ctx"
}

// ensureReviewContext builds the context directory of worktree once and
// returns it. A part that cannot be built is left empty, never an error:
// the prompt then says that part is unavailable.
func ensureReviewContext(ctx context.Context, worktree, baseBranch, apiDiff string, scope *payload.ReviewScope, logPrefix string) *reviewContext {
	abs, err := filepath.Abs(worktree)
	if err != nil {
		log.Printf("%s review context unavailable: %v", logPrefix, err)
		return &reviewContext{}
	}
	value, _ := reviewContexts.LoadOrStore(abs, &reviewContextEntry{})
	entry := value.(*reviewContextEntry)
	entry.once.Do(func() {
		entry.rc = buildReviewContext(ctx, abs, baseBranch, apiDiff, scope, logPrefix)
	})
	return entry.rc
}

func buildReviewContext(ctx context.Context, worktree, baseBranch, apiDiff string, scope *payload.ReviewScope, logPrefix string) *reviewContext {
	dir := reviewContextDir(worktree)
	_ = os.RemoveAll(dir)
	if err := os.Mkdir(dir, 0o700); err != nil {
		log.Printf("%s review context unavailable: %v", logPrefix, err)
		return &reviewContext{}
	}
	rc := &reviewContext{Dir: dir}

	base := "origin/HEAD"
	if baseBranch != "" {
		base = "origin/" + baseBranch
	}
	diff, err := gitOutput(ctx, worktree, append([]string{"diff", "--find-renames", "-U12", base + "...HEAD"}, scopePathspec(scope)...)...)
	if err != nil {
		diff = apiDiff
	}
	// The pathspec is dropped past maxScopedPaths, so filter either source.
	diff = apiDiffInScope(diff, scope)
	if diff != "" {
		path := filepath.Join(dir, "diff.patch")
		if err := os.WriteFile(path, []byte(diff), 0o600); err != nil {
			log.Printf("%s review context: writing the diff failed: %v", logPrefix, err)
		} else {
			rc.DiffPath = path
		}
	}

	if scope == nil || scope.MergeBase == "" {
		log.Printf("%s review context: merge base unknown, no base snapshot", logPrefix)
		return rc
	}
	baseDir := filepath.Join(dir, "base")
	if err := checkoutBaseSnapshot(ctx, worktree, baseDir, scope.MergeBase); err != nil {
		log.Printf("%s review context: base snapshot failed: %v", logPrefix, err)
		removeBaseSnapshot(worktree, baseDir)
		return rc
	}
	rc.BaseDir = baseDir
	return rc
}

// checkoutBaseSnapshot makes baseDir a worktree of mergeBase holding only
// the paths that differ from HEAD and exist at mergeBase. Every other file
// is identical in the PR worktree, so nothing else is written to disk.
func checkoutBaseSnapshot(ctx context.Context, worktree, baseDir, mergeBase string) error {
	if out, err := runGit(ctx, worktree, "worktree", "add", "--no-checkout", "--detach", baseDir, mergeBase); err != nil {
		return fmt.Errorf("git worktree add: %w (%s)", err, strings.TrimSpace(out))
	}
	paths, err := gitOutput(ctx, worktree, "diff", "--name-only", "-z", "--no-renames", "--diff-filter=MDT", mergeBase, "HEAD")
	if err != nil {
		return err
	}
	if paths == "" {
		return nil
	}
	cmd, err := gitCommand(ctx, baseDir, "--literal-pathspecs", "checkout", mergeBase, "--pathspec-from-file=-", "--pathspec-file-nul")
	if err != nil {
		return err
	}
	cmd.Stdin = strings.NewReader(paths)
	var output bytes.Buffer
	cmd.Stdout, cmd.Stderr = &output, &output
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("git checkout of the changed paths: %w (%s)", err, strings.TrimSpace(output.String()))
	}
	return nil
}

func removeBaseSnapshot(gitDir, baseDir string) {
	if _, err := os.Lstat(baseDir); err != nil {
		return
	}
	if _, err := runGit(context.Background(), gitDir, "worktree", "remove", "--force", baseDir); err != nil {
		_ = os.RemoveAll(baseDir)
		_, _ = runGit(context.Background(), gitDir, "worktree", "prune")
	}
}

// removeReviewContext deletes worktree's context directory and the base
// snapshot's registration in the repository at gitDir. It must run before
// the worktree itself is removed.
func removeReviewContext(gitDir, worktree string) {
	reviewContexts.Delete(worktree)
	dir := reviewContextDir(worktree)
	if _, err := os.Lstat(dir); err != nil {
		return
	}
	removeBaseSnapshot(gitDir, filepath.Join(dir, "base"))
	if err := os.RemoveAll(dir); err != nil {
		log.Printf("[AGENT] removing review context %s failed: %v", dir, err)
	}
}
