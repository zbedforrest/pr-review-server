// Package gitsafe builds the git processes the server runs in clones that
// review agents can write to. Every such process gets an environment without
// server secrets and overrides that keep repository and user config from
// making git execute programs.
//
// The config scrub is check-then-run: an agent still running in the clone
// can re-plant a key between the scrub and the command. The environment
// without secrets, SafetyArgs and the diff output flags bound what such a
// key can do, so the scrub is defence in depth, not a guarantee. A program
// such a key starts inherits git's open files, which for an authenticated
// command include the credential pipe on fd 3.
package gitsafe

import (
	"context"
	"os"
	"os/exec"
	"strings"

	"pr-review-server/pkg/reviewer/llm"
)

// SafetyArgs keep config an agent run can write (the shared clone's
// .git/config and info/attributes, or files under HOME) from making
// server-run git execute hooks, helpers or diff drivers.
var SafetyArgs = []string{
	"-c", "core.hooksPath=/dev/null",
	"-c", "core.fsmonitor=false",
	"-c", "credential.helper=",
	"-c", "protocol.ext.allow=never",
	"-c", "core.attributesFile=/dev/null",
	"-c", "diff.external=",
}

// diffOutputArgs turn off external diff and textconv drivers, which are
// selected by attributes and so cannot be overridden by name.
var diffOutputArgs = map[string][]string{
	"diff": {"--no-ext-diff", "--no-textconv"},
	"log":  {"--no-ext-diff", "--no-textconv"},
	"show": {"--no-ext-diff", "--no-textconv"},
	"grep": {"--no-textconv"},
}

// Environment is the server environment reduced to process basics, with
// system and global git config ignored.
func Environment() []string {
	return append(llm.ChildEnvironment(os.Environ(), "", ""),
		"GIT_TERMINAL_PROMPT=0",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_ATTR_NOSYSTEM=1",
	)
}

// Command scrubs the repository config at dir (see ScrubConfig) and returns
// git with args, SafetyArgs and Environment. dir may be empty for commands
// that run outside a repository, such as clone.
func Command(ctx context.Context, dir string, args ...string) (*exec.Cmd, error) {
	if err := ScrubConfig(ctx, dir); err != nil {
		return nil, err
	}
	return command(ctx, dir, withDiffOutputArgs(args)...), nil
}

func command(ctx context.Context, dir string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "git", append(append([]string{}, SafetyArgs...), args...)...)
	if dir != "" {
		cmd.Dir = dir
	}
	cmd.Env = Environment()
	return cmd
}

func withDiffOutputArgs(args []string) []string {
	for i := 0; i < len(args); i++ {
		switch arg := args[i]; {
		case arg == "-c" || arg == "-C":
			i++
		case strings.HasPrefix(arg, "-"):
		default:
			extra, ok := diffOutputArgs[arg]
			if !ok {
				return args
			}
			out := make([]string, 0, len(args)+len(extra))
			out = append(out, args[:i+1]...)
			out = append(out, extra...)
			return append(out, args[i+1:]...)
		}
	}
	return args
}

// allowedConfig lists the repository config keys the server or git itself
// writes into a clone. Keys are matched as section, subsection and name with
// the subsection wildcarded.
var allowedConfig = map[string]bool{
	"core.repositoryformatversion": true,
	"core.filemode":                true,
	"core.bare":                    true,
	"core.logallrefupdates":        true,
	"core.ignorecase":              true,
	"core.precomposeunicode":       true,
	"core.symlinks":                true,
	"extensions.objectformat":      true,
	"extensions.refstorage":        true,
	"extensions.partialclone":      true,
	"remote.*.url":                 true,
	"remote.*.fetch":               true,
	"remote.*.promisor":            true,
	"remote.*.partialclonefilter":  true,
	"remote.*.tagopt":              true,
	"branch.*.remote":              true,
	"branch.*.merge":               true,
	"prism.basepin":                true,
	"user.name":                    true,
	"user.email":                   true,
}

func configAllowed(key string) bool {
	section, rest, ok := strings.Cut(key, ".")
	if !ok {
		return false
	}
	name := rest
	if i := strings.LastIndex(rest, "."); i >= 0 {
		name = "*." + rest[i+1:]
	}
	return allowedConfig[strings.ToLower(section)+"."+strings.ToLower(name)]
}
