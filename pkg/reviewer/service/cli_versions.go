package service

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"time"

	"pr-review-server/pkg/reviewer/llm"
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

const (
	claudeCommand = "claude"
	codexCommand  = "codex"
)

var cliVersionPattern = regexp.MustCompile(`\d+\.\d+\.\d+[0-9A-Za-z.+-]*`)

type cliVersionRunner func(ctx context.Context, command string) (string, error)

func runCLIVersion(ctx context.Context, command string) (string, error) {
	cmd := exec.CommandContext(ctx, command, "--version")
	cmd.Env = llm.ChildEnvironment(os.Environ(), "", "")
	out, err := cmd.Output()
	return string(out), err
}

// CheckAgentCLIVersions returns an error naming every agent CLI whose
// version is not the verified one. It asks the same commands the review
// stages spawn. A missing CLI is an error only when requireInstalled is set:
// a deployment with agent reviews off may ship without one.
func CheckAgentCLIVersions(ctx context.Context, requireInstalled bool) error {
	return checkAgentCLIVersions(ctx, runCLIVersion, requireInstalled)
}

func checkAgentCLIVersions(ctx context.Context, run cliVersionRunner, requireInstalled bool) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	clis := []struct{ command, verified string }{
		{claudeCommand, VerifiedClaudeCodeVersion},
		{codexCommand, VerifiedCodexVersion},
	}
	if override := llm.ClaudeCodeCommand(); override != claudeCommand {
		clis = append(clis, struct{ command, verified string }{override, VerifiedClaudeCodeVersion})
	}
	var problems []error
	for _, cli := range clis {
		out, err := run(ctx, cli.command)
		if errors.Is(err, exec.ErrNotFound) && !requireInstalled {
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
