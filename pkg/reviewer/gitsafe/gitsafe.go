// Package gitsafe builds the git processes the server runs in clones that
// review agents can write to. Every such process gets an environment without
// server secrets and overrides that keep repository and user config from
// making git execute programs.
package gitsafe

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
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

type configEntry struct{ scope, origin, key string }

func listConfig(ctx context.Context, dir string) ([]configEntry, error) {
	cmd := command(ctx, dir, "config", "--list", "--includes", "--show-scope", "--show-origin", "--name-only", "-z")
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("git config --list: %w (%s)", err, strings.TrimSpace(stderr.String()))
	}
	fields := strings.Split(stdout.String(), "\x00")
	var entries []configEntry
	for i := 0; i+2 < len(fields); i += 3 {
		entries = append(entries, configEntry{scope: fields[i], origin: fields[i+1], key: fields[i+2]})
	}
	return entries, nil
}

// ScrubConfig removes every key outside allowedConfig from the config git
// reads for the repository at dir, including worktree config and included
// files, so that drivers, filters, helpers, proxies and URL rewrites an
// agent planted there cannot reach a server-run git command. It does nothing
// when dir holds no .git, so it never touches an enclosing repository.
func ScrubConfig(ctx context.Context, dir string) error {
	if dir == "" {
		return nil
	}
	if _, err := os.Lstat(filepath.Join(dir, ".git")); err != nil {
		return nil
	}
	for range 3 {
		entries, err := listConfig(ctx, dir)
		if err != nil {
			return err
		}
		var disallowed, includes []configEntry
		for _, e := range entries {
			if e.scope == "command" || configAllowed(e.key) {
				continue
			}
			disallowed = append(disallowed, e)
			if section := strings.ToLower(e.key); strings.HasPrefix(section, "include.") || strings.HasPrefix(section, "includeif.") {
				includes = append(includes, e)
			}
		}
		// Dropping includes first means included files are never rewritten.
		if len(includes) > 0 {
			disallowed = includes
		}
		removed := map[[2]string]bool{}
		for _, e := range disallowed {
			path, isFile := strings.CutPrefix(e.origin, "file:")
			if removed[[2]string{path, e.key}] {
				continue
			}
			if !isFile {
				return fmt.Errorf("git config: unexpected %s key %q from %s", e.scope, e.key, e.origin)
			}
			removed[[2]string{path, e.key}] = true
			cmd := command(ctx, dir, "config", "--file", path, "--unset-all", e.key)
			if out, err := cmd.CombinedOutput(); err != nil {
				return fmt.Errorf("git config: remove %q from %s: %w (%s)", e.key, path, err, strings.TrimSpace(string(out)))
			}
		}
		if len(removed) == 0 {
			return nil
		}
	}
	return fmt.Errorf("git config at %s still holds keys the server does not set", dir)
}
