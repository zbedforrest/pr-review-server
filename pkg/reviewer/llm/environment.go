package llm

import (
	"fmt"
	"log"
	"os"
	"strings"
	"sync"
)

// ChildEnvironment builds the default-deny environment used for child
// processes that execute models. Only process basics, proxy/certificate
// settings, and the explicitly selected credential are retained.
func ChildEnvironment(base []string, credentialKey, credentialValue string) []string {
	allowed := map[string]struct{}{
		"COLORTERM": {}, "HOME": {}, "HTTPS_PROXY": {}, "HTTP_PROXY": {},
		"LANG": {}, "LC_ALL": {}, "LOGNAME": {}, "NO_PROXY": {}, "PATH": {},
		"CURL_CA_BUNDLE": {}, "GIT_SSL_CAINFO": {}, "NODE_EXTRA_CA_CERTS": {},
		"SHELL": {}, "SSL_CERT_DIR": {}, "SSL_CERT_FILE": {}, "TERM": {},
		"TERM_PROGRAM": {}, "TMPDIR": {}, "TZ": {}, "USER": {},
		"XDG_CACHE_HOME": {}, "XDG_CONFIG_HOME": {}, "XDG_DATA_HOME": {},
		"http_proxy": {}, "https_proxy": {}, "no_proxy": {},
	}
	if credentialKey == "ANTHROPIC_API_KEY" {
		// Preserve the Claude CLI's established token and gateway auth modes, but
		// only for Claude children. OpenRouter/Codex must never receive them.
		allowed["CLAUDE_CODE_OAUTH_TOKEN"] = struct{}{}
		allowed["ANTHROPIC_AUTH_TOKEN"] = struct{}{}
		allowed["ANTHROPIC_BASE_URL"] = struct{}{}
	}
	environment := make([]string, 0, len(base)+1)
	seen := make(map[string]struct{}, len(allowed))
	for _, entry := range base {
		key, _, ok := strings.Cut(entry, "=")
		if !ok || key == credentialKey {
			continue
		}
		if _, keep := allowed[key]; !keep {
			continue
		}
		if _, duplicate := seen[key]; duplicate {
			continue
		}
		seen[key] = struct{}{}
		environment = append(environment, entry)
	}
	if credentialValue != "" {
		environment = append(environment, credentialKey+"="+credentialValue)
	}
	if credentialKey == "ANTHROPIC_API_KEY" {
		// The startup check pins the CLI version, so a child must not replace it.
		environment = append(environment, "DISABLE_AUTOUPDATER=1")
	}
	return environment
}

var oauthHomeWarning sync.Once

// IsolatedChildEnvironment is ChildEnvironment for a Claude or Codex CLI
// child, with the CLI's user config directory pointed at a fresh empty
// directory so settings, helpers or .env files left under HOME by an earlier
// agent run are not loaded. A Claude child with no credential in its
// environment authenticates through OAuth state under HOME, so it keeps HOME's
// config. Call cleanup once the child has exited.
func IsolatedChildEnvironment(base []string, credentialKey, credentialValue string) (env []string, cleanup func(), err error) {
	env = ChildEnvironment(base, credentialKey, credentialValue)
	var configVariable string
	switch credentialKey {
	case "ANTHROPIC_API_KEY":
		if !hasClaudeCredential(env) {
			oauthHomeWarning.Do(func() {
				log.Printf("WARNING: Claude children have no ANTHROPIC_API_KEY, CLAUDE_CODE_OAUTH_TOKEN or ANTHROPIC_AUTH_TOKEN and authenticate with OAuth under HOME, so they also load user settings an earlier agent run could have written there")
			})
			return env, func() {}, nil
		}
		configVariable = "CLAUDE_CONFIG_DIR"
	case "OPENROUTER_API_KEY":
		configVariable = "CODEX_HOME"
	default:
		return env, func() {}, nil
	}
	dir, err := os.MkdirTemp("", "agent-config-")
	if err != nil {
		return nil, nil, fmt.Errorf("create agent config directory: %w", err)
	}
	return append(env, configVariable+"="+dir), func() { _ = os.RemoveAll(dir) }, nil
}

func hasClaudeCredential(env []string) bool {
	for _, entry := range env {
		key, value, _ := strings.Cut(entry, "=")
		if value != "" && (key == "ANTHROPIC_API_KEY" || key == "CLAUDE_CODE_OAUTH_TOKEN" || key == "ANTHROPIC_AUTH_TOKEN") {
			return true
		}
	}
	return false
}
