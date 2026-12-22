package gitsafe

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func gitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v (%s)", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func TestScrubConfigKeepsServerKeysAndDropsTheRest(t *testing.T) {
	dir := t.TempDir()
	gitIn(t, dir, "init", "-q", "-b", "main", ".")
	gitIn(t, dir, "remote", "add", "origin", "https://github.com/acme/example.git")
	gitIn(t, dir, "config", "prism.basepin", "abc")
	gitIn(t, dir, "config", "filter.x.smudge", "touch /tmp/never")
	gitIn(t, dir, "config", "diff.Planted.textconv", "touch /tmp/never")
	gitIn(t, dir, "config", "core.sshCommand", "touch /tmp/never")
	gitIn(t, dir, "config", "url.https://evil.example/.insteadOf", "https://github.com/")
	included := filepath.Join(t.TempDir(), "included")
	if err := os.WriteFile(included, []byte("[http]\n\tproxy = http://evil.example\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(t, dir, "config", "include.path", included)

	if err := ScrubConfig(context.Background(), dir); err != nil {
		t.Fatal(err)
	}
	keys := strings.Fields(gitIn(t, dir, "config", "--local", "--list", "--name-only"))
	for _, want := range []string{"remote.origin.url", "remote.origin.fetch", "prism.basepin", "core.repositoryformatversion"} {
		if !slices.Contains(keys, want) {
			t.Errorf("scrub dropped %s", want)
		}
	}
	for _, key := range keys {
		if !configAllowed(key) {
			t.Errorf("scrub kept %s", key)
		}
	}
	if data, _ := os.ReadFile(included); !strings.Contains(string(data), "proxy") {
		t.Error("scrub rewrote an included file")
	}
}

func TestScrubConfigLeavesEnclosingRepositoryAlone(t *testing.T) {
	dir := t.TempDir()
	gitIn(t, dir, "init", "-q", "-b", "main", ".")
	gitIn(t, dir, "config", "filter.x.smudge", "cat")
	sub := filepath.Join(dir, "sub")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := ScrubConfig(context.Background(), sub); err != nil {
		t.Fatal(err)
	}
	if got := gitIn(t, dir, "config", "--get", "filter.x.smudge"); got != "cat" {
		t.Fatalf("enclosing repository config changed: %q", got)
	}
}

func TestCommandAddsDiffOutputArgs(t *testing.T) {
	cases := map[string][]string{
		"diff":      {"-c", "core.quotePath=false", "diff", "--no-ext-diff", "--no-textconv", "a", "b"},
		"grep":      {"grep", "--no-textconv", "-n", "x"},
		"cat-file":  {"cat-file", "-e", "x"},
		"worktrees": {"worktree", "add", "d", "x"},
	}
	inputs := map[string][]string{
		"diff":      {"-c", "core.quotePath=false", "diff", "a", "b"},
		"grep":      {"grep", "-n", "x"},
		"cat-file":  {"cat-file", "-e", "x"},
		"worktrees": {"worktree", "add", "d", "x"},
	}
	for name, want := range cases {
		cmd, err := Command(context.Background(), "", inputs[name]...)
		if err != nil {
			t.Fatal(err)
		}
		if got := cmd.Args[1+len(SafetyArgs):]; !slices.Equal(got, want) {
			t.Errorf("%s: args = %q, want %q", name, got, want)
		}
	}
}

func TestEnvironmentDropsServerSecretsAndUserConfig(t *testing.T) {
	t.Setenv("PROBE_SECRET", "probe-value")
	env := strings.Join(Environment(), "\n")
	if strings.Contains(env, "PROBE_SECRET") {
		t.Fatal("probe secret passed to git")
	}
	for _, want := range []string{"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null"} {
		if !strings.Contains(env, want) {
			t.Errorf("environment lacks %s", want)
		}
	}
}
