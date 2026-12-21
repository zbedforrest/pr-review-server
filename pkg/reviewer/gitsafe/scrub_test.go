package gitsafe

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

func newRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	gitIn(t, dir, "init", "-q", "-b", "main", ".")
	gitIn(t, dir, "remote", "add", "origin", "https://github.com/acme/example.git")
	return dir
}

func appendFile(t *testing.T, path, text string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY|os.O_CREATE, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString(text); err != nil {
		t.Fatal(err)
	}
}

func runSafe(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd, err := Command(context.Background(), dir, args...)
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v (%s)", args, err, out)
	}
	return string(out)
}

func TestScrubConfigConcurrentCommandsAllSucceed(t *testing.T) {
	dir := newRepo(t)
	gitIn(t, dir, "config", "advice.detachedHead", "false")

	var wg sync.WaitGroup
	errs := make(chan error, 120)
	for range 120 {
		wg.Go(func() {
			cmd, err := Command(context.Background(), dir, "config", "--get", "remote.origin.url")
			if err != nil {
				errs <- err
				return
			}
			if out, err := cmd.CombinedOutput(); err != nil {
				errs <- fmt.Errorf("%v (%s)", err, out)
			}
		})
	}
	wg.Wait()
	close(errs)
	failed := 0
	for err := range errs {
		if failed == 0 {
			t.Error(err)
		}
		failed++
	}
	if failed > 0 {
		t.Fatalf("%d of 120 concurrent commands failed", failed)
	}
	if out, _ := os.ReadFile(filepath.Join(dir, ".git", "config")); bytes.Contains(out, []byte("detachedHead")) {
		t.Fatal("planted key survived")
	}
}

func TestScrubConfigRemovesManyPlantedKeysQuickly(t *testing.T) {
	dir := newRepo(t)
	var planted strings.Builder
	for i := range 20000 {
		fmt.Fprintf(&planted, "[alias \"a%d\"]\n\tx = !touch /tmp/never\n", i)
	}
	appendFile(t, filepath.Join(dir, ".git", "config"), planted.String())

	start := time.Now()
	if err := ScrubConfig(context.Background(), dir); err != nil {
		t.Fatal(err)
	}
	elapsed := time.Since(start)
	t.Logf("removed 20000 keys in %v", elapsed)
	if elapsed > 3*time.Second {
		t.Fatalf("scrub took %v", elapsed)
	}
	if got := gitIn(t, dir, "config", "--local", "--get", "remote.origin.url"); got != "https://github.com/acme/example.git" {
		t.Fatalf("remote.origin.url = %q", got)
	}
	if out, _ := os.ReadFile(filepath.Join(dir, ".git", "config")); bytes.Contains(out, []byte("alias")) {
		t.Fatal("planted keys survived")
	}
}

func TestScrubConfigRewriteKeepsAllowedValuesExactly(t *testing.T) {
	dir := newRepo(t)
	gitIn(t, dir, "config", "--add", "remote.origin.fetch", "+refs/pull/*/head:refs/remotes/origin/pr/*")
	gitIn(t, dir, "config", "--add", "remote.origin.fetch", "+refs/tags/*:refs/tags/*")
	gitIn(t, dir, "config", "prism.basepin", "line one\nline \"two\"\t\\ # ; \r end ")
	gitIn(t, dir, "config", "user.name", "  padded name  ")
	gitIn(t, dir, "config", `branch.feat/a.b"c\d.merge`, "refs/heads/feat/a.b")
	gitIn(t, dir, "config", "remote.Upper.url", "https://github.com/acme/example.git")
	appendFile(t, filepath.Join(dir, ".git", "config"), "[core]\n\tsymlinks\n")
	before := gitIn(t, dir, "config", "--local", "--list", "--null")

	gitIn(t, dir, "config", "filter.x.smudge", "touch /tmp/never")
	gitIn(t, dir, "config", "--add", "remote.origin.receivepack", "touch /tmp/never")
	if err := ScrubConfig(context.Background(), dir); err != nil {
		t.Fatal(err)
	}
	if after := gitIn(t, dir, "config", "--local", "--list", "--null"); after != before {
		t.Fatalf("allowed config changed:\nbefore %q\nafter  %q", before, after)
	}
}

func TestScrubConfigKeepsWorktreesAndPartialClonesWorking(t *testing.T) {
	origin := t.TempDir()
	gitIn(t, origin, "init", "-q", "-b", "main", ".")
	gitIn(t, origin, "config", "uploadpack.allowFilter", "true")
	if err := os.WriteFile(filepath.Join(origin, "file.txt"), []byte("content\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(t, origin, "add", "file.txt")
	gitIn(t, origin, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "-m", "x")
	cache := filepath.Join(t.TempDir(), "cache")
	gitIn(t, origin, "clone", "-q", "--filter=blob:none", "--no-checkout", "file://"+origin, cache)

	gitIn(t, cache, "config", "filter.x.smudge", "touch /tmp/never")
	wt := filepath.Join(t.TempDir(), "wt")
	runSafe(t, cache, "worktree", "add", "-q", "--detach", wt, "origin/main")
	if data, err := os.ReadFile(filepath.Join(wt, "file.txt")); err != nil || string(data) != "content\n" {
		t.Fatalf("worktree checkout: %q, %v", data, err)
	}
	if got := gitIn(t, cache, "config", "--get", "remote.origin.promisor"); got != "true" {
		t.Fatalf("remote.origin.promisor = %q", got)
	}

	gitIn(t, cache, "config", "extensions.worktreeConfig", "true")
	wtConfig := filepath.Join(gitIn(t, wt, "rev-parse", "--absolute-git-dir"), "config.worktree")
	appendFile(t, wtConfig, "[core]\n\tsshCommand = touch /tmp/never\n")
	runSafe(t, wt, "fetch", "-q", "origin")
	if data, _ := os.ReadFile(wtConfig); bytes.Contains(data, []byte("sshCommand")) {
		t.Fatal("config.worktree key survived")
	}
	runSafe(t, wt, "log", "-p", "-1")
}

func TestScrubConfigSkipsGitWhenConfigUnchanged(t *testing.T) {
	dir := newRepo(t)
	if err := ScrubConfig(context.Background(), dir); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", t.TempDir())
	if err := ScrubConfig(context.Background(), dir); err != nil {
		t.Fatalf("scrub ran git for an unchanged config: %v", err)
	}
}

func TestScrubConfigNoticesChangeWithSameSizeAndMtime(t *testing.T) {
	dir := newRepo(t)
	gitIn(t, dir, "config", "prism.basepin", "abc")
	if err := ScrubConfig(context.Background(), dir); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, ".git", "config")
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(path)
	planted := bytes.Replace(data, []byte("[prism]"), []byte("[proxy]"), 1)
	if err := os.WriteFile(path, planted, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	if now, _ := os.Stat(path); now.Size() != info.Size() || !now.ModTime().Equal(info.ModTime()) {
		t.Fatal("test setup changed size or mtime")
	}

	if err := ScrubConfig(context.Background(), dir); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(path); bytes.Contains(data, []byte("proxy")) {
		t.Fatal("planted key survived a same-size, same-mtime change")
	}
}

func TestScrubConfigReplacesOversizedConfig(t *testing.T) {
	dir := newRepo(t)
	path := filepath.Join(dir, ".git", "config")
	appendFile(t, path, strings.Repeat("[alias]\n\tx = "+strings.Repeat("y", 100)+"\n", 15000))

	if err := ScrubConfig(context.Background(), dir); err != nil {
		t.Fatal(err)
	}
	if got := gitIn(t, dir, "config", "--local", "--get", "remote.origin.url"); got != "https://github.com/acme/example.git" {
		t.Fatalf("remote.origin.url = %q", got)
	}
	if info, _ := os.Stat(path); info.Size() > 4096 {
		t.Fatalf("config still %d bytes", info.Size())
	}
}

// BenchmarkScrubConfigCleanRepo compares the per-command scrub cost on a
// clean repository with the single git config --list the previous scrub
// ran before every command.
func BenchmarkScrubConfigCleanRepo(b *testing.B) {
	dir := b.TempDir()
	for _, args := range [][]string{{"init", "-q", "-b", "main", "."}, {"remote", "add", "origin", "https://github.com/acme/example.git"}} {
		cmd := command(context.Background(), dir, args...)
		if out, err := cmd.CombinedOutput(); err != nil {
			b.Fatalf("%v (%s)", err, out)
		}
	}
	b.Run("scrub", func(b *testing.B) {
		for b.Loop() {
			if err := ScrubConfig(context.Background(), dir); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("git-config-list", func(b *testing.B) {
		for b.Loop() {
			if _, err := listConfig(context.Background(), dir); err != nil {
				b.Fatal(err)
			}
		}
	})
}

func TestScrubConfigRefusesFifoConfigWithoutBlocking(t *testing.T) {
	for _, name := range []string{"config", "config.worktree"} {
		t.Run(name, func(t *testing.T) {
			dir := newRepo(t)
			path := filepath.Join(dir, ".git", name)
			_ = os.Remove(path)
			if err := syscall.Mkfifo(path, 0o644); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			start := time.Now()
			err := ScrubConfig(ctx, dir)
			if err == nil {
				t.Fatal("scrub accepted a FIFO in place of a config file")
			}
			if took := time.Since(start); took > 3*time.Second {
				t.Fatalf("scrub blocked for %s", took)
			}
		})
	}
}
