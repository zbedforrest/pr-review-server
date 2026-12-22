package llm

import (
	"os"
	"strings"
	"testing"
)

func TestChildEnvironmentDefaultDenyAndClaudeOAuth(t *testing.T) {
	environment := ChildEnvironment([]string{
		"PATH=/usr/bin",
		"HOME=/home/reviewer",
		"ANTHROPIC_API_KEY=metered-key-must-not-pass",
		"CLAUDE_CODE_OAUTH_TOKEN=oauth-token",
		"ANTHROPIC_AUTH_TOKEN=auth-token",
		"ANTHROPIC_BASE_URL=https://gateway.example",
		"DATABASE_URL=postgres://secret",
		"UNRELATED_FUTURE_SECRET=drop-me",
		"PATH=/duplicate",
	}, "ANTHROPIC_API_KEY", "")
	joined := strings.Join(environment, "\n")
	for _, want := range []string{
		"PATH=/usr/bin",
		"HOME=/home/reviewer",
		"CLAUDE_CODE_OAUTH_TOKEN=oauth-token",
		"ANTHROPIC_AUTH_TOKEN=auth-token",
		"ANTHROPIC_BASE_URL=https://gateway.example",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("child environment missing %q: %q", want, environment)
		}
	}
	for _, forbidden := range []string{
		"metered-key-must-not-pass",
		"postgres://secret",
		"drop-me",
		"PATH=/duplicate",
	} {
		if strings.Contains(joined, forbidden) {
			t.Errorf("child environment retained %q: %q", forbidden, environment)
		}
	}
}

func TestChildEnvironmentInjectsOnlySelectedCredential(t *testing.T) {
	environment := strings.Join(ChildEnvironment([]string{
		"CLAUDE_CODE_OAUTH_TOKEN=oauth-token",
		"ANTHROPIC_AUTH_TOKEN=auth-token",
		"ANTHROPIC_BASE_URL=https://gateway.example",
		"OPENROUTER_API_KEY=ambient",
	}, "OPENROUTER_API_KEY", "frozen"), "\n")
	if environment != "OPENROUTER_API_KEY=frozen" {
		t.Fatalf("unexpected non-Claude child environment: %q", environment)
	}
}

func TestIsolatedChildEnvironmentGivesCLIsAPrivateConfigDirectory(t *testing.T) {
	for _, tc := range []struct {
		name, key, value, variable string
		base                       []string
	}{
		{"claude with api key", "ANTHROPIC_API_KEY", "key", "CLAUDE_CONFIG_DIR", nil},
		{"claude with oauth token", "ANTHROPIC_API_KEY", "", "CLAUDE_CONFIG_DIR", []string{"CLAUDE_CODE_OAUTH_TOKEN=token"}},
		{"codex", "OPENROUTER_API_KEY", "key", "CODEX_HOME", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := append([]string{"HOME=/home/reviewer", "CLAUDE_CONFIG_DIR=/home/reviewer/.claude", "CODEX_HOME=/home/reviewer/.codex"}, tc.base...)
			env, cleanup, err := IsolatedChildEnvironment(base, tc.key, tc.value)
			if err != nil {
				t.Fatal(err)
			}
			var dirs []string
			for _, entry := range env {
				if value, ok := strings.CutPrefix(entry, tc.variable+"="); ok {
					dirs = append(dirs, value)
				}
			}
			if len(dirs) != 1 || strings.HasPrefix(dirs[0], "/home/reviewer") {
				t.Fatalf("%s = %q", tc.variable, dirs)
			}
			entries, err := os.ReadDir(dirs[0])
			if err != nil || len(entries) != 0 {
				t.Fatalf("config directory not fresh and empty: %v, %v", entries, err)
			}
			cleanup()
			if _, err := os.Stat(dirs[0]); !os.IsNotExist(err) {
				t.Fatalf("config directory left behind: %v", err)
			}
		})
	}
}

func TestIsolatedChildEnvironmentKeepsHomeConfigForOAuthFromHome(t *testing.T) {
	env, cleanup, err := IsolatedChildEnvironment([]string{"HOME=/home/reviewer"}, "ANTHROPIC_API_KEY", "")
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	if joined := strings.Join(env, "\n"); strings.Contains(joined, "CLAUDE_CONFIG_DIR") || !strings.Contains(joined, "HOME=/home/reviewer") {
		t.Fatalf("env = %q", env)
	}
}
