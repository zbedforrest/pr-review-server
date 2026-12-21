package service

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"time"
)

// The confinement of agent children (no shell, restricted reads, the Codex
// permissions profile) was verified on exactly these CLI versions. A CLI
// that silently ignores one of those flags would run unconfined, so a
// production server refuses to start on any other version. Bump these
// together with the Dockerfile after re-running the confinement probes.
const (
	VerifiedClaudeCodeVersion = "2.1.354"
	VerifiedCodexVersion      = "0.179.0"
)

var cliVersionPattern = regexp.MustCompile(`\d+\.\d+\.\d+`)

type cliVersionRunner func(ctx context.Context, command string) (string, error)

func runCLIVersion(ctx context.Context, command string) (string, error) {
	out, err := exec.CommandContext(ctx, command, "--version").Output()
	return string(out), err
}

// CheckAgentCLIVersions returns an error naming every installed agent CLI
// whose version is not the verified one. A CLI that is not installed is
// skipped: a deployment that never runs it has nothing to confine.
func CheckAgentCLIVersions(ctx context.Context) error {
	return checkAgentCLIVersions(ctx, runCLIVersion)
}

func checkAgentCLIVersions(ctx context.Context, run cliVersionRunner) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var problems []error
	for _, cli := range []struct{ command, verified string }{
		{"claude", VerifiedClaudeCodeVersion},
		{"codex", VerifiedCodexVersion},
	} {
		out, err := run(ctx, cli.command)
		if errors.Is(err, exec.ErrNotFound) {
			continue
		}
		if err != nil {
			problems = append(problems, fmt.Errorf("%s --version: %w", cli.command, err))
			continue
		}
		if got := cliVersionPattern.FindString(out); got != cli.verified {
			problems = append(problems, fmt.Errorf("%s is version %q, agent confinement was verified on %s", cli.command, got, cli.verified))
		}
	}
	return errors.Join(problems...)
}
