package gitsafe

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
)

// maxConfigSize bounds how much of a config file the scrub reads. A larger
// file is replaced by the allowed entries of its first maxConfigSize bytes,
// cut at the last line break.
const maxConfigSize = 1 << 20

const (
	configLockWait  = 2 * time.Second
	maxCleanLayouts = 4096
)

var (
	scrubMu      sync.Mutex
	cleanLayouts = map[string]repoLayout{}
	repoLocks    = map[string]*sync.Mutex{}
)

// ScrubConfig removes every key outside allowedConfig from the config git
// reads for the repository at dir, including worktree config, so that
// drivers, filters, helpers, proxies, includes and URL rewrites an agent
// planted there cannot reach a server-run git command. Included files are
// never read or rewritten. It does nothing when dir holds no .git, so it
// never touches an enclosing repository.
//
// When the files that decide the repository's config are byte-identical to
// the last state verified clean for dir, no git process runs.
func ScrubConfig(ctx context.Context, dir string) error {
	if dir == "" {
		return nil
	}
	if _, err := os.Lstat(filepath.Join(dir, ".git")); err != nil {
		return nil
	}
	current, ok := readLayout(dir)
	if ok && knownClean(dir, current) {
		return nil
	}
	if current.irregular != "" {
		return fmt.Errorf("git config: %s: %w", current.irregular, errNotRegular)
	}
	key := dir
	if ok {
		key = filepath.Clean(current.commonDir)
	}
	lock := repoLock(key)
	lock.Lock()
	defer lock.Unlock()
	current, ok = readLayout(dir)
	if ok && knownClean(dir, current) {
		return nil
	}
	if current.irregular != "" {
		return fmt.Errorf("git config: %s: %w", current.irregular, errNotRegular)
	}
	return scrub(ctx, dir)
}

func scrub(ctx context.Context, dir string) error {
	for range 3 {
		gitDir, commonDir, err := gitDirs(ctx, dir)
		if err != nil {
			return err
		}
		for _, path := range []string{filepath.Join(commonDir, "config"), filepath.Join(gitDir, "config.worktree")} {
			if err := rewriteConfig(ctx, path); err != nil {
				return err
			}
		}
		before, cacheable := readLayout(dir)
		entries, err := listConfig(ctx, dir)
		if err != nil {
			return err
		}
		clean := true
		for _, e := range entries {
			if e.scope == "command" || configAllowed(e.key) {
				continue
			}
			if !strings.HasPrefix(e.origin, "file:") {
				return fmt.Errorf("git config: unexpected %s key %q from %s", e.scope, e.key, e.origin)
			}
			clean = false
		}
		if !clean {
			continue
		}
		if cacheable && sameDir(before.gitDir, gitDir) && sameDir(before.commonDir, commonDir) {
			if after, ok := readLayout(dir); ok && slices.Equal(before.files, after.files) {
				rememberClean(dir, after)
			}
		}
		return nil
	}
	return fmt.Errorf("git config at %s still holds keys the server does not set", dir)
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

func gitDirs(ctx context.Context, dir string) (gitDir, commonDir string, err error) {
	cmd := command(ctx, dir, "rev-parse", "--absolute-git-dir", "--git-common-dir")
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return "", "", fmt.Errorf("git rev-parse: %w (%s)", err, strings.TrimSpace(stderr.String()))
	}
	lines := strings.Split(strings.TrimSuffix(stdout.String(), "\n"), "\n")
	if len(lines) != 2 {
		return "", "", fmt.Errorf("git rev-parse: unexpected output %q", stdout.String())
	}
	gitDir, commonDir = lines[0], lines[1]
	if !filepath.IsAbs(commonDir) {
		commonDir = filepath.Join(dir, commonDir)
	}
	return gitDir, commonDir, nil
}

type configValue struct {
	key, value string
	hasValue   bool
}

// rewriteConfig replaces the config file at path with its allowed entries
// when it holds anything else or is larger than maxConfigSize.
func rewriteConfig(ctx context.Context, path string) error {
	data, err := readLimited(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	parse, oversize := data, len(data) > maxConfigSize
	if oversize {
		parse = data[:bytes.LastIndexByte(data[:maxConfigSize], '\n')+1]
	}
	values, err := parseConfig(ctx, parse)
	if err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	keep := make([]configValue, 0, len(values))
	for _, v := range values {
		if configAllowed(v.key) {
			keep = append(keep, v)
		}
	}
	if !oversize && len(keep) == len(values) {
		return nil
	}
	return replaceConfig(ctx, path, data, formatConfig(keep))
}

func readLimited(path string) ([]byte, error) {
	f, err := openRegular(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(io.LimitReader(f, maxConfigSize+1))
}

var errNotRegular = errors.New("not a regular file")

// openRegular opens path for reading without blocking on a FIFO or device
// put in its place, and refuses anything that is not a regular file.
func openRegular(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err == nil && !info.Mode().IsRegular() {
		err = fmt.Errorf("%s: %w", path, errNotRegular)
	}
	if err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

func parseConfig(ctx context.Context, data []byte) ([]configValue, error) {
	cmd := command(ctx, "", "config", "--file", "-", "--no-includes", "--list", "--null")
	var stdout, stderr bytes.Buffer
	cmd.Stdin, cmd.Stdout, cmd.Stderr = bytes.NewReader(data), &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("git config --list: %w (%s)", err, strings.TrimSpace(stderr.String()))
	}
	var values []configValue
	for _, record := range strings.Split(stdout.String(), "\x00") {
		if record == "" {
			continue
		}
		key, value, hasValue := strings.Cut(record, "\n")
		values = append(values, configValue{key: key, value: value, hasValue: hasValue})
	}
	return values, nil
}

func formatConfig(values []configValue) []byte {
	var b bytes.Buffer
	current := ""
	for _, v := range values {
		section, rest, _ := strings.Cut(v.key, ".")
		header := "[" + section + "]\n"
		name := rest
		if i := strings.LastIndex(rest, "."); i >= 0 {
			name = rest[i+1:]
			header = "[" + section + " \"" + escapeConfig(rest[:i], false) + "\"]\n"
		}
		if header != current {
			b.WriteString(header)
			current = header
		}
		b.WriteString("\t" + name)
		if v.hasValue {
			b.WriteString(" = \"" + escapeConfig(v.value, true) + "\"")
		}
		b.WriteByte('\n')
	}
	return b.Bytes()
}

func escapeConfig(s string, value bool) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r == '\\' || r == '"':
			b.WriteByte('\\')
			b.WriteRune(r)
		case value && r == '\n':
			b.WriteString(`\n`)
		case value && r == '\t':
			b.WriteString(`\t`)
		case value && r == '\b':
			b.WriteString(`\b`)
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// replaceConfig writes content to path under git's own lock file, so it
// cannot interleave with a git process that rewrites the same file, and only
// if the file still holds the bytes content was derived from.
func replaceConfig(ctx context.Context, path string, derivedFrom, content []byte) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	lockPath := path + ".lock"
	f, err := createLock(ctx, lockPath)
	if err != nil {
		return err
	}
	renamed := false
	defer func() {
		if !renamed {
			_ = os.Remove(lockPath)
		}
	}()
	if _, err := f.Write(content); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Chmod(lockPath, info.Mode().Perm()); err != nil {
		return err
	}
	current, err := readLimited(path)
	if err != nil || !bytes.Equal(current, derivedFrom) {
		// Changed underneath: the verify pass in scrub sees what is left.
		return nil
	}
	if err := os.Rename(lockPath, path); err != nil {
		return err
	}
	renamed = true
	return nil
}

func createLock(ctx context.Context, path string) (*os.File, error) {
	deadline := time.Now().Add(configLockWait)
	for {
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err == nil {
			return f, nil
		}
		if !errors.Is(err, fs.ErrExist) || time.Now().After(deadline) {
			return nil, fmt.Errorf("could not lock config file %s: %w", path, err)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(10 * time.Millisecond):
		}
	}
}

// fileState identifies a file's content. The hash is what makes a match
// safe, since an agent can restore size and mtime.
type fileState struct {
	path    string
	present bool
	isDir   bool
	size    int64
	mtime   int64
	sum     [sha256.Size]byte
}

// repoLayout is the git dir and common dir that git derives from dir/.git,
// with the state of every file that decides them or the repository config.
type repoLayout struct {
	gitDir, commonDir string
	files             []fileState
	// irregular names a FIFO, device or socket found where git reads a
	// file. Git would block on it, so nothing may run there.
	irregular string
}

// irregularFile reports whether path exists and is neither a regular file
// nor a directory.
func irregularFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.Mode().IsRegular() && !info.IsDir()
}

// readLayout resolves dir/.git the way git does and reads the files that
// decide the config git sees. It reports false for anything it does not
// model, which sends the caller to the full scrub.
func readLayout(dir string) (repoLayout, bool) {
	var l repoLayout
	dotGit := filepath.Join(dir, ".git")
	info, err := os.Lstat(dotGit)
	switch {
	case err != nil:
		return l, false
	case info.IsDir():
		l.gitDir = dotGit
		l.files = append(l.files, fileState{path: dotGit, present: true, isDir: true})
	case info.Mode().IsRegular():
		state, data, ok := readState(dotGit)
		target, found := strings.CutPrefix(strings.TrimRight(string(data), "\r\n"), "gitdir: ")
		if !ok || !found {
			return l, false
		}
		if !filepath.IsAbs(target) {
			target = filepath.Join(dir, target)
		}
		l.gitDir = target
		l.files = append(l.files, state)
	default:
		if irregularFile(dotGit) {
			l.irregular = dotGit
		}
		return l, false
	}
	state, data, ok := readState(filepath.Join(l.gitDir, "commondir"))
	if !ok {
		if irregularFile(state.path) {
			l.irregular = state.path
		}
		return l, false
	}
	l.files = append(l.files, state)
	l.commonDir = l.gitDir
	if state.present {
		common := strings.TrimRight(string(data), "\n")
		if !filepath.IsAbs(common) {
			common = filepath.Join(l.gitDir, common)
		}
		l.commonDir = common
	}
	for _, path := range []string{filepath.Join(l.commonDir, "config"), filepath.Join(l.gitDir, "config.worktree")} {
		state, _, ok := readState(path)
		if !ok {
			if irregularFile(path) {
				l.irregular = path
			}
			return l, false
		}
		l.files = append(l.files, state)
	}
	return l, true
}

func readState(path string) (fileState, []byte, bool) {
	state := fileState{path: path}
	f, err := openRegular(path)
	if errors.Is(err, fs.ErrNotExist) {
		return state, nil, true
	}
	if err != nil {
		return state, nil, false
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxConfigSize {
		return state, nil, false
	}
	data, err := io.ReadAll(io.LimitReader(f, maxConfigSize+1))
	if err != nil || len(data) > maxConfigSize {
		return state, nil, false
	}
	state.present, state.size, state.mtime, state.sum = true, info.Size(), info.ModTime().UnixNano(), sha256.Sum256(data)
	return state, data, true
}

func knownClean(dir string, current repoLayout) bool {
	scrubMu.Lock()
	defer scrubMu.Unlock()
	last, ok := cleanLayouts[dir]
	return ok && slices.Equal(last.files, current.files)
}

func rememberClean(dir string, l repoLayout) {
	scrubMu.Lock()
	defer scrubMu.Unlock()
	if len(cleanLayouts) >= maxCleanLayouts {
		clear(cleanLayouts)
	}
	cleanLayouts[dir] = l
}

func repoLock(key string) *sync.Mutex {
	scrubMu.Lock()
	defer scrubMu.Unlock()
	lock, ok := repoLocks[key]
	if !ok {
		lock = &sync.Mutex{}
		repoLocks[key] = lock
	}
	return lock
}

func sameDir(a, b string) bool {
	ai, err := os.Stat(a)
	if err != nil {
		return false
	}
	bi, err := os.Stat(b)
	return err == nil && os.SameFile(ai, bi)
}
