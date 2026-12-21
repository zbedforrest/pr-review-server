package service

import (
	"bufio"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
)

// redactedSecret replaces a secret wherever child output or git output is
// kept, logged or published.
const redactedSecret = "***"

// minRedactedSecretLen keeps short values, which occur in ordinary text, out
// of the replacement.
const minRedactedSecretLen = 8

// childSecretKeys are the child environment variables that carry a
// credential (see llm.ChildEnvironment).
var childSecretKeys = map[string]bool{
	"ANTHROPIC_API_KEY":       true,
	"OPENROUTER_API_KEY":      true,
	"CLAUDE_CODE_OAUTH_TOKEN": true,
	"ANTHROPIC_AUTH_TOKEN":    true,
}

// childSecrets lists the credential values in a child's environment, plus
// any others the server used for the run, such as the clone token.
func childSecrets(env []string, others ...string) []string {
	var secrets []string
	for _, entry := range env {
		if key, value, ok := strings.Cut(entry, "="); ok && childSecretKeys[key] {
			secrets = append(secrets, value)
		}
	}
	return append(secrets, others...)
}

// secretForms is every spelling of secret that is replaced: the value, its
// JSON string escape, its base64 (standard and URL alphabets, padded and
// not) and its hex.
func secretForms(secret string) []string {
	raw := []byte(secret)
	forms := []string{
		secret,
		base64.StdEncoding.EncodeToString(raw),
		base64.RawStdEncoding.EncodeToString(raw),
		base64.URLEncoding.EncodeToString(raw),
		base64.RawURLEncoding.EncodeToString(raw),
		hex.EncodeToString(raw),
		strings.ToUpper(hex.EncodeToString(raw)),
	}
	if escaped, err := json.Marshal(secret); err == nil {
		forms = append(forms, strings.Trim(string(escaped), `"`))
	}
	return forms
}

// secretReplacer replaces every form of every secret of at least
// minRedactedSecretLen characters. It is nil when there is nothing to replace.
func secretReplacer(secrets []string) *strings.Replacer {
	seen := map[string]bool{}
	var forms []string
	for _, secret := range secrets {
		if len(secret) < minRedactedSecretLen {
			continue
		}
		for _, form := range secretForms(secret) {
			if !seen[form] {
				seen[form] = true
				forms = append(forms, form)
			}
		}
	}
	if len(forms) == 0 {
		return nil
	}
	// Longest first, so a padded encoding is not left with its padding.
	sort.SliceStable(forms, func(i, j int) bool { return len(forms[i]) > len(forms[j]) })
	pairs := make([]string, 0, 2*len(forms))
	for _, form := range forms {
		pairs = append(pairs, form, redactedSecret)
	}
	return strings.NewReplacer(pairs...)
}

// redactSecrets replaces every form of the given secrets in s.
func redactSecrets(s string, secrets ...string) string {
	replacer := secretReplacer(secrets)
	if replacer == nil {
		return s
	}
	return replacer.Replace(s)
}

// redactChildOutput wraps proc so that nothing read from its stdout or
// stderr carries a credential the server gave it. An agent can read its own
// environment from disk and repeat it, so this runs before the output is
// parsed, written to the transcript, stored or published.
func redactChildOutput(proc SpawnedProcess, env []string, others ...string) SpawnedProcess {
	replacer := secretReplacer(childSecrets(env, others...))
	if replacer == nil {
		return proc
	}
	return &redactedProcess{
		SpawnedProcess: proc,
		stdout:         &lineRedactor{src: bufio.NewReader(proc.Stdout()), replacer: replacer},
		stderr:         &lineRedactor{src: bufio.NewReader(proc.Stderr()), replacer: replacer},
	}
}

type redactedProcess struct {
	SpawnedProcess
	stdout, stderr io.Reader
}

func (p *redactedProcess) Stdout() io.Reader { return p.stdout }
func (p *redactedProcess) Stderr() io.Reader { return p.stderr }

// lineRedactor redacts a stream one line at a time. A credential holds no
// newline, so none can straddle two lines.
type lineRedactor struct {
	src      *bufio.Reader
	replacer *strings.Replacer
	pending  []byte
	err      error
}

// The stream parsers refuse a longer line, so nothing more is worth holding.
const maxRedactedLineBytes = 8 << 20

func (r *lineRedactor) Read(p []byte) (int, error) {
	for len(r.pending) == 0 {
		if r.err != nil {
			return 0, r.err
		}
		var line []byte
		for {
			chunk, err := r.src.ReadSlice('\n')
			if len(line)+len(chunk) > maxRedactedLineBytes {
				r.err = fmt.Errorf("agent output line exceeds %d bytes", maxRedactedLineBytes)
				return 0, r.err
			}
			line = append(line, chunk...)
			r.err = err
			if !errors.Is(err, bufio.ErrBufferFull) {
				break
			}
		}
		r.pending = []byte(r.replacer.Replace(string(line)))
	}
	n := copy(p, r.pending)
	r.pending = r.pending[n:]
	return n, nil
}
