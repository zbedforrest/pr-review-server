package service

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"testing"
)

func fakeCLIVersions(versions map[string]string) cliVersionRunner {
	return func(_ context.Context, command string) (string, error) {
		out, ok := versions[command]
		if !ok {
			return "", &exec.Error{Name: command, Err: exec.ErrNotFound}
		}
		if out == "boom" {
			return "", fmt.Errorf("exit status 1")
		}
		return out, nil
	}
}

func TestAgentCLIVersionCheck(t *testing.T) {
	verified := map[string]string{
		"claude": VerifiedClaudeCodeVersion + " (Claude Code)\n",
		"codex":  "codex-cli " + VerifiedCodexVersion + "\n",
	}
	if err := checkAgentCLIVersions(context.Background(), fakeCLIVersions(verified), true); err != nil {
		t.Fatalf("verified versions rejected: %v", err)
	}
	if err := checkAgentCLIVersions(context.Background(), fakeCLIVersions(map[string]string{"claude": verified["claude"]}), true); err == nil {
		t.Fatal("a missing CLI was accepted with agent reviews on")
	}
	if err := checkAgentCLIVersions(context.Background(), fakeCLIVersions(map[string]string{"claude": verified["claude"]}), false); err != nil {
		t.Fatalf("a missing CLI was refused with agent reviews off: %v", err)
	}
	if err := checkAgentCLIVersions(context.Background(), fakeCLIVersions(map[string]string{"claude": verified["claude"], "codex": "codex-cli 0.155.0\n"}), false); err == nil {
		t.Fatal("an unverified installed CLI was accepted with agent reviews off")
	}
	for name, versions := range map[string]map[string]string{
		"older codex":  {"claude": verified["claude"], "codex": "codex-cli 0.155.0\n"},
		"newer claude": {"claude": "2.1.999 (Claude Code)\n", "codex": verified["codex"]},
		"unreadable":   {"claude": "no version here", "codex": verified["codex"]},
		"failing":      {"claude": "boom", "codex": verified["codex"]},
		"prerelease":   {"claude": verified["claude"], "codex": "codex-cli " + VerifiedCodexVersion + "-rc.1\n"},
	} {
		if err := checkAgentCLIVersions(context.Background(), fakeCLIVersions(versions), true); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestDockerfilePinsTheVerifiedCLIVersions(t *testing.T) {
	dockerfile, err := os.ReadFile("../../../Dockerfile")
	if err != nil {
		t.Fatal(err)
	}
	for arg, verified := range map[string]string{
		"CLAUDE_CODE_VERSION": VerifiedClaudeCodeVersion,
		"CODEX_VERSION":       VerifiedCodexVersion,
	} {
		match := regexp.MustCompile(`(?m)^ARG ` + arg + `=(\S+)$`).FindStringSubmatch(string(dockerfile))
		if match == nil {
			t.Fatalf("no ARG %s in the Dockerfile", arg)
		}
		if got := strings.TrimSpace(match[1]); got != verified {
			t.Errorf("Dockerfile pins %s=%s but confinement was verified on %s: re-run the confinement probes, then update both", arg, got, verified)
		}
	}
}
