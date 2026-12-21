package config

import (
	"os"
	"reflect"
	"strings"
	"testing"

	"pr-review-server/pkg/reviewer/llm"
	"pr-review-server/pkg/reviewer/runconfig"
)

// TestLoad_RequiredChecksFlag locks in the default-off contract: the
// required-checks feature only activates on the exact string "true".
func TestLoad_RequiredChecksFlag(t *testing.T) {
	cases := []struct {
		name string
		env  string
		want bool
	}{
		{"unset defaults off", "", false},
		{"true enables", "true", true},
		{"other values stay off", "1", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv("REQUIRED_CHECKS", c.env)
			if got := Load().RequiredChecks; got != c.want {
				t.Errorf("REQUIRED_CHECKS=%q: got %v want %v", c.env, got, c.want)
			}
		})
	}
}

func TestLoad_PriorFindingsFlags(t *testing.T) {
	t.Setenv("AGENT_PRIOR_FINDINGS", "")
	t.Setenv("PUBLISH_PRIOR_ID_ALIAS", "")
	if cfg := Load(); cfg.AgentPriorFindings || cfg.PublishNoPriorIDAlias {
		t.Fatalf("defaults: prompt block off, alias on; got %+v %+v", cfg.AgentPriorFindings, cfg.PublishNoPriorIDAlias)
	}
	t.Setenv("AGENT_PRIOR_FINDINGS", "true")
	t.Setenv("PUBLISH_PRIOR_ID_ALIAS", "false")
	if cfg := Load(); !cfg.AgentPriorFindings || !cfg.PublishNoPriorIDAlias {
		t.Fatalf("flags set: got %+v %+v", cfg.AgentPriorFindings, cfg.PublishNoPriorIDAlias)
	}
	t.Setenv("AGENT_PRIOR_FINDINGS", " true ")
	if !Load().AgentPriorFindings {
		t.Fatal("the flag is parsed like the publish switches")
	}
	t.Setenv("AGENT_PRIOR_FINDINGS", "yes")
	if Load().AgentPriorFindings {
		t.Fatal("an unparseable value keeps the default")
	}
}

func TestLoad_SkipUnchangedDiffDefaultsOff(t *testing.T) {
	t.Setenv("AUTO_REVIEW_SKIP_UNCHANGED_DIFF", "")
	if Load().AutoReviewSkipUnchangedDiff {
		t.Fatal("default: every push is reviewed")
	}
	t.Setenv("AUTO_REVIEW_SKIP_UNCHANGED_DIFF", "true")
	if !Load().AutoReviewSkipUnchangedDiff {
		t.Fatal("true opts in to the unchanged-diff skip")
	}
}

func TestLoadAgentBackendDefaultsToClaude(t *testing.T) {
	t.Setenv("AGENT_BACKEND", "")
	t.Setenv("OPENROUTER_BASE_URL", "")
	cfg := Load()
	if cfg.AgentBackend != "claude" {
		t.Errorf("AgentBackend=%q want claude", cfg.AgentBackend)
	}
	if cfg.OpenRouterBaseURL != "" {
		t.Errorf("OpenRouterBaseURL=%q want empty service default", cfg.OpenRouterBaseURL)
	}
}

func TestLoadOpenRouterAgentConfig(t *testing.T) {
	t.Setenv("AGENT_BACKEND", "openrouter")
	t.Setenv("AGENT_MAX_TURNS", "")
	t.Setenv("REVIEW_MAX_TURNS", "")
	t.Setenv("AGENT_MODEL", "openai/gpt-5.6-sol")
	t.Setenv("AGENT_EFFORT", "xhigh")
	t.Setenv("OPENROUTER_API_KEY", "sk-or-test")
	t.Setenv("OPENROUTER_BASE_URL", "https://router.example/v1")
	cfg := Load()
	if cfg.AgentBackend != "openrouter" || cfg.AgentModel != "openai/gpt-5.6-sol" || cfg.AgentEffort != "xhigh" {
		t.Errorf("agent config: backend=%q model=%q effort=%q", cfg.AgentBackend, cfg.AgentModel, cfg.AgentEffort)
	}
	if cfg.OpenRouterBaseURL != "https://router.example/v1" {
		t.Errorf("OpenRouterBaseURL=%q", cfg.OpenRouterBaseURL)
	}
	if cfg.OpenRouterAPIKey != "sk-or-test" {
		t.Error("OpenRouterAPIKey was not loaded")
	}
	if cfg.AgentMaxTurns != defaultOpenRouterAgentMaxTurns || cfg.ReviewMaxTurns != 0 {
		t.Errorf("OpenRouter turn defaults: active=%d ceiling=%d", cfg.AgentMaxTurns, cfg.ReviewMaxTurns)
	}
	if cfg.ReviewMaxTurnsConfigured {
		t.Error("unset REVIEW_MAX_TURNS was reported as operator-configured")
	}
}

func TestLoadFreezesAgentCredentials(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-test")
	t.Setenv("OPENROUTER_API_KEY", "sk-or-test")
	cfg := Load()
	t.Setenv("ANTHROPIC_API_KEY", "changed")
	t.Setenv("OPENROUTER_API_KEY", "changed")
	if cfg.AnthropicAPIKey != "sk-ant-test" || cfg.OpenRouterAPIKey != "sk-or-test" {
		t.Fatalf("credentials were not frozen at load: anthropic=%q openrouter=%q", cfg.AnthropicAPIKey, cfg.OpenRouterAPIKey)
	}
}

func TestLoadReviewCustomizationPolicyDefaults(t *testing.T) {
	for _, key := range []string{
		"AGENT_BACKEND",
		"AGENT_MODEL",
		"AGENT_EFFORT",
		"AGENT_WALL_CLOCK_SEC",
		"AGENT_MAX_TURNS",
		"REVIEW_AGENT_MODELS_CLAUDE",
		"REVIEW_AGENT_MODELS_OPENROUTER",
		"REVIEW_AGENT_EFFORTS_CLAUDE",
		"REVIEW_AGENT_EFFORTS_OPENROUTER",
		"REVIEW_MAX_WALL_CLOCK_SEC",
		"REVIEW_MAX_TURNS",
		"REVIEW_MAX_FIRST_PASS_SAMPLES",
		"REVIEW_MAX_FIRST_PASS_CONCURRENT",
	} {
		t.Setenv(key, "")
	}

	cfg := Load()
	assertStringsEqual(t, cfg.ReviewAgentModelsClaude, []string{"claude-fable-5-1", "claude-fable-5", "claude-opus-4-8"})
	assertStringsEqual(t, cfg.ReviewAgentModelsOpenRouter, []string{"openai/gpt-5.6-sol"})
	assertStringsEqual(t, cfg.ReviewAgentEffortsClaude, []string{"low", "medium", "high"})
	assertStringsEqual(t, cfg.ReviewAgentEffortsOpenRouter, []string{"low", "medium", "high", "xhigh", "max"})
	if cfg.ReviewMaxWallClockSec != runconfig.LargestSizeWallClockSeconds() || cfg.ReviewMaxTurns != 0 || cfg.ReviewMaxFirstPassSamples != defaultReviewFirstPassSamples {
		t.Fatalf("review limits: wall=%d turns=%d samples=%d", cfg.ReviewMaxWallClockSec, cfg.ReviewMaxTurns, cfg.ReviewMaxFirstPassSamples)
	}
	if cfg.ReviewMaxFirstPassConcurrent != defaultReviewFirstPassConcurrent {
		t.Fatalf("first-pass concurrency=%d want %d", cfg.ReviewMaxFirstPassConcurrent, defaultReviewFirstPassConcurrent)
	}
	if cfg.ReviewMaxTurnsConfigured {
		t.Error("default REVIEW_MAX_TURNS was reported as operator-configured")
	}
	// The policy is additive; it must not switch the active runtime defaults.
	if cfg.AgentBackend != "claude" || cfg.AgentModel != "" || cfg.AgentEffort != "" {
		t.Fatalf("active agent config changed: backend=%q model=%q effort=%q", cfg.AgentBackend, cfg.AgentModel, cfg.AgentEffort)
	}
}

func TestLoadReviewCustomizationPolicyNormalizesAndDeduplicatesLists(t *testing.T) {
	t.Setenv("AGENT_BACKEND", "claude")
	t.Setenv("AGENT_MODEL", "")
	t.Setenv("AGENT_EFFORT", "")
	t.Setenv("REVIEW_AGENT_MODELS_CLAUDE", " claude-fable-5,claude-opus-4-8,claude-fable-5, ,Vendor/CaseSensitive,Vendor/CaseSensitive ")
	t.Setenv("REVIEW_AGENT_MODELS_OPENROUTER", " openai/gpt-5.6-sol, anthropic/claude-opus-4.8 ,openai/gpt-5.6-sol")
	t.Setenv("REVIEW_AGENT_EFFORTS_CLAUDE", " HIGH, medium,high, low, ")
	t.Setenv("REVIEW_AGENT_EFFORTS_OPENROUTER", " XHIGH,max, Medium, xhigh ")

	cfg := Load()
	assertStringsEqual(t, cfg.ReviewAgentModelsClaude, []string{"claude-fable-5", "claude-opus-4-8", "Vendor/CaseSensitive", "claude-fable-5-1"})
	assertStringsEqual(t, cfg.ReviewAgentModelsOpenRouter, []string{"openai/gpt-5.6-sol", "anthropic/claude-opus-4.8"})
	assertStringsEqual(t, cfg.ReviewAgentEffortsClaude, []string{"high", "medium", "low"})
	assertStringsEqual(t, cfg.ReviewAgentEffortsOpenRouter, []string{"xhigh", "max", "medium"})
}

func TestLoadReviewCustomizationPolicyIncludesActiveRuntimeValues(t *testing.T) {
	t.Setenv("AGENT_BACKEND", " OpenRouter ")
	t.Setenv("AGENT_MODEL", "vendor/frontier-experimental")
	t.Setenv("AGENT_EFFORT", "ULTRA")
	t.Setenv("REVIEW_AGENT_MODELS_OPENROUTER", "openai/gpt-5.6-sol")
	t.Setenv("REVIEW_AGENT_EFFORTS_OPENROUTER", "medium,high")

	cfg := Load()
	assertStringsEqual(t, cfg.ReviewAgentModelsOpenRouter, []string{"openai/gpt-5.6-sol", "vendor/frontier-experimental"})
	assertStringsEqual(t, cfg.ReviewAgentEffortsOpenRouter, []string{"medium", "high", "ultra"})
	if cfg.AgentBackend != " OpenRouter " || cfg.AgentModel != "vendor/frontier-experimental" || cfg.AgentEffort != "ULTRA" {
		t.Fatalf("active config was normalized or replaced: backend=%q model=%q effort=%q", cfg.AgentBackend, cfg.AgentModel, cfg.AgentEffort)
	}
}

func TestLoadReviewCustomizationPolicyLimits(t *testing.T) {
	t.Setenv("REVIEW_MAX_WALL_CLOCK_SEC", " 1800 ")
	t.Setenv("REVIEW_MAX_TURNS", "240")
	t.Setenv("REVIEW_MAX_FIRST_PASS_SAMPLES", "5")
	t.Setenv("REVIEW_MAX_FIRST_PASS_CONCURRENT", "7")

	cfg := Load()
	if cfg.ReviewMaxWallClockSec != 1800 || cfg.ReviewMaxTurns != 240 || cfg.ReviewMaxFirstPassSamples != 5 {
		t.Fatalf("review limits: wall=%d turns=%d samples=%d", cfg.ReviewMaxWallClockSec, cfg.ReviewMaxTurns, cfg.ReviewMaxFirstPassSamples)
	}
	if cfg.ReviewMaxFirstPassConcurrent != 7 {
		t.Fatalf("first-pass concurrency=%d", cfg.ReviewMaxFirstPassConcurrent)
	}
	if !cfg.ReviewMaxTurnsConfigured {
		t.Error("positive REVIEW_MAX_TURNS was not reported as operator-configured")
	}
}

func TestLoadReviewCustomizationPolicyRejectsNonPositiveOrMalformedLimits(t *testing.T) {
	invalidValues := []string{"0", "-1", "not-a-number", "1.5"}
	for _, value := range invalidValues {
		t.Run(value, func(t *testing.T) {
			t.Setenv("AGENT_WALL_CLOCK_SEC", "900")
			t.Setenv("AGENT_MAX_TURNS", "120")
			t.Setenv("REVIEW_MAX_WALL_CLOCK_SEC", value)
			t.Setenv("REVIEW_MAX_TURNS", value)
			t.Setenv("REVIEW_MAX_FIRST_PASS_SAMPLES", value)
			t.Setenv("REVIEW_MAX_FIRST_PASS_CONCURRENT", value)

			cfg := Load()
			if cfg.ReviewMaxWallClockSec != 900 || cfg.ReviewMaxTurns != 0 || cfg.ReviewMaxFirstPassSamples != defaultReviewFirstPassSamples {
				t.Fatalf("invalid %q yielded wall=%d turns=%d samples=%d", value, cfg.ReviewMaxWallClockSec, cfg.ReviewMaxTurns, cfg.ReviewMaxFirstPassSamples)
			}
			if cfg.ReviewMaxFirstPassConcurrent != defaultReviewFirstPassConcurrent {
				t.Fatalf("invalid %q yielded first-pass concurrency=%d", value, cfg.ReviewMaxFirstPassConcurrent)
			}
			if cfg.ReviewMaxTurnsConfigured {
				t.Fatalf("invalid %q was reported as operator-configured", value)
			}
		})
	}
}

func TestLoadReviewCustomizationPolicyUsesPositiveFallbackWhenActiveBudgetIsInvalid(t *testing.T) {
	t.Setenv("AGENT_WALL_CLOCK_SEC", "-10")
	t.Setenv("AGENT_MAX_TURNS", "0")
	t.Setenv("REVIEW_MAX_WALL_CLOCK_SEC", "")
	t.Setenv("REVIEW_MAX_TURNS", "")

	cfg := Load()
	if cfg.ReviewMaxWallClockSec != runconfig.LargestSizeWallClockSeconds() || cfg.ReviewMaxTurns != 0 {
		t.Fatalf("review limit fallback: wall=%d turns=%d", cfg.ReviewMaxWallClockSec, cfg.ReviewMaxTurns)
	}
	// Existing active-budget parsing remains unchanged for backwards compatibility.
	if cfg.AgentWallClockSec != -10 || cfg.AgentMaxTurns != 0 {
		t.Fatalf("active budgets changed: wall=%d turns=%d", cfg.AgentWallClockSec, cfg.AgentMaxTurns)
	}
}

func TestLoadFirstPassDefaultsToGemini(t *testing.T) {
	t.Setenv("FIRST_PASS_PROVIDER", "")
	t.Setenv("FIRST_PASS_MODEL", "")

	cfg := Load()
	if cfg.FirstPassProvider != "gemini" || cfg.FirstPassModel != "" {
		t.Fatalf("first-pass defaults: provider=%q model=%q", cfg.FirstPassProvider, cfg.FirstPassModel)
	}
}

func TestLoadFirstPassThinking(t *testing.T) {
	t.Setenv("FIRST_PASS_THINKING", "")
	if cfg := Load(); cfg.FirstPassThinking != "" {
		t.Fatalf("thinking default: %q", cfg.FirstPassThinking)
	}

	t.Setenv("FIRST_PASS_THINKING", " High ")
	if cfg := Load(); cfg.FirstPassThinking != "high" {
		t.Fatalf("thinking normalization: %q", cfg.FirstPassThinking)
	}

	t.Setenv("FIRST_PASS_THINKING", "medium")
	if cfg := Load(); cfg.FirstPassThinking != "medium" {
		t.Fatalf("thinking passthrough: %q", cfg.FirstPassThinking)
	}
}

func TestLoadFirstPassCacheStagger(t *testing.T) {
	t.Setenv("FIRST_PASS_CACHE_STAGGER_SEC", "")
	if cfg := Load(); cfg.FirstPassCacheStaggerSec != 8 {
		t.Fatalf("stagger default: %d", cfg.FirstPassCacheStaggerSec)
	}

	t.Setenv("FIRST_PASS_CACHE_STAGGER_SEC", "0")
	if cfg := Load(); cfg.FirstPassCacheStaggerSec != 0 {
		t.Fatalf("explicit zero must disable the stagger: %d", cfg.FirstPassCacheStaggerSec)
	}

	t.Setenv("FIRST_PASS_CACHE_STAGGER_SEC", " 12 ")
	if cfg := Load(); cfg.FirstPassCacheStaggerSec != 12 {
		t.Fatalf("stagger passthrough: %d", cfg.FirstPassCacheStaggerSec)
	}

	t.Setenv("FIRST_PASS_CACHE_STAGGER_SEC", "-3")
	if cfg := Load(); cfg.FirstPassCacheStaggerSec != 8 {
		t.Fatalf("negative must fall back to default: %d", cfg.FirstPassCacheStaggerSec)
	}

	t.Setenv("FIRST_PASS_CACHE_STAGGER_SEC", "soon")
	if cfg := Load(); cfg.FirstPassCacheStaggerSec != 8 {
		t.Fatalf("malformed must fall back to default: %d", cfg.FirstPassCacheStaggerSec)
	}
}

func TestLoadFirstPassNormalizesProvider(t *testing.T) {
	t.Setenv("FIRST_PASS_PROVIDER", " Claude ")
	t.Setenv("FIRST_PASS_MODEL", " claude-opus-5 ")

	cfg := Load()
	if cfg.FirstPassProvider != "claude" || cfg.FirstPassModel != "claude-opus-5" {
		t.Fatalf("first-pass parsing: provider=%q model=%q", cfg.FirstPassProvider, cfg.FirstPassModel)
	}
}

func TestLoadFirstPassCanonicalizesClaudeCodeAliases(t *testing.T) {
	clearFirstPassAllowlistEnv(t)
	for _, alias := range []string{"claude_code", "claudecode", " Claude_Code "} {
		t.Run(alias, func(t *testing.T) {
			t.Setenv("FIRST_PASS_PROVIDER", alias)

			cfg := Load()
			if cfg.FirstPassProvider != "claude-code" {
				t.Fatalf("FirstPassProvider=%q want claude-code", cfg.FirstPassProvider)
			}
			assertStringsEqual(t, cfg.ReviewFirstPassModelsClaudeCode, []string{defaultFirstPassClaudeCodeModel})
			assertStringsEqual(t, cfg.ReviewFirstPassModelsGemini, []string{defaultFirstPassGeminiModel})
			if got := cfg.FirstPassAPIKey(); got != "" {
				t.Fatalf("claude-code alias resolved API key %q", got)
			}
		})
	}
}

func TestLoadFirstPassProviderAgreesWithLLMParseProvider(t *testing.T) {
	clearFirstPassAllowlistEnv(t)
	for _, input := range []string{"", "gemini", "claude", "claude-code", "claude_code", "claudecode", "openrouter", " OpenRouter "} {
		t.Run(input, func(t *testing.T) {
			t.Setenv("FIRST_PASS_PROVIDER", input)
			want, err := llm.ParseProvider(input)
			if err != nil {
				t.Fatal(err)
			}
			if got := Load().FirstPassProvider; got != string(want) {
				t.Fatalf("Load()=%q but llm.ParseProvider=%q", got, want)
			}
		})
	}
}

func TestFirstPassAPIKeySelection(t *testing.T) {
	cfg := &Config{
		GeminiAPIKey:     "gem",
		AnthropicAPIKey:  "ant",
		OpenRouterAPIKey: "opr",
	}

	cases := []struct {
		provider string
		want     string
	}{
		{"gemini", "gem"},
		{"", "gem"},
		{"claude", "ant"},
		{"claude-code", ""},
		{"openrouter", "opr"},
	}
	for _, c := range cases {
		cfg.FirstPassProvider = c.provider
		if got := cfg.FirstPassAPIKey(); got != c.want {
			t.Errorf("provider %q: got key %q want %q", c.provider, got, c.want)
		}
	}
}

func clearFirstPassAllowlistEnv(t *testing.T) {
	t.Helper()
	for _, key := range []string{
		"FIRST_PASS_PROVIDER",
		"FIRST_PASS_MODEL",
		"GEMINI_PRO_MODEL",
		"REVIEW_FIRST_PASS_MODELS_GEMINI",
		"REVIEW_FIRST_PASS_MODELS_CLAUDE",
		"REVIEW_FIRST_PASS_MODELS_CLAUDE_CODE",
		"REVIEW_FIRST_PASS_MODELS_OPENROUTER",
	} {
		t.Setenv(key, "")
	}
}

func TestLoadFirstPassModelAllowlistDefaults(t *testing.T) {
	clearFirstPassAllowlistEnv(t)

	cfg := Load()
	assertStringsEqual(t, cfg.ReviewFirstPassModelsGemini, []string{defaultFirstPassGeminiModel})
	assertStringsEqual(t, cfg.ReviewFirstPassModelsClaude, []string{defaultFirstPassClaudeModel})
	assertStringsEqual(t, cfg.ReviewFirstPassModelsClaudeCode, []string{defaultFirstPassClaudeCodeModel})
	assertStringsEqual(t, cfg.ReviewFirstPassModelsOpenRouter, []string{defaultFirstPassOpenRouterModel})
}

func TestLoadClaudeCodeFirstPassAllowlistAndDefault(t *testing.T) {
	clearFirstPassAllowlistEnv(t)
	t.Setenv("FIRST_PASS_PROVIDER", "claude-code")
	t.Setenv("REVIEW_FIRST_PASS_MODELS_CLAUDE_CODE", " claude-opus-5-5 , claude-opus-5-5 ")

	cfg := Load()
	assertStringsEqual(t, cfg.ReviewFirstPassModelsClaudeCode,
		[]string{"claude-opus-5-5", defaultFirstPassClaudeCodeModel})
	if got := cfg.FirstPassProviderAPIKey("claude-code"); got != "" {
		t.Fatalf("claude-code first pass returned API key %q", got)
	}
}

func TestLoadFirstPassGeminiAllowlistFollowsProModelEnv(t *testing.T) {
	clearFirstPassAllowlistEnv(t)
	t.Setenv("GEMINI_PRO_MODEL", "gemini-9-pro")

	cfg := Load()
	assertStringsEqual(t, cfg.ReviewFirstPassModelsGemini, []string{"gemini-9-pro"})
}

func TestLoadFirstPassModelAllowlistsParseAndAppendActiveModel(t *testing.T) {
	clearFirstPassAllowlistEnv(t)
	t.Setenv("FIRST_PASS_PROVIDER", "claude")
	t.Setenv("FIRST_PASS_MODEL", "claude-fable-5")
	t.Setenv("REVIEW_FIRST_PASS_MODELS_CLAUDE", " claude-opus-5 , claude-opus-5, claude-opus-5-5")
	t.Setenv("REVIEW_FIRST_PASS_MODELS_GEMINI", "gemini-2.5-pro")

	cfg := Load()
	assertStringsEqual(t, cfg.ReviewFirstPassModelsClaude, []string{"claude-opus-5", "claude-opus-5-5", "claude-fable-5"})
	assertStringsEqual(t, cfg.ReviewFirstPassModelsGemini, []string{"gemini-2.5-pro"})
	assertStringsEqual(t, cfg.ReviewFirstPassModelsClaudeCode, []string{defaultFirstPassClaudeCodeModel})
	assertStringsEqual(t, cfg.ReviewFirstPassModelsOpenRouter, []string{defaultFirstPassOpenRouterModel})
}

func TestLoadFirstPassAllowlistAppendsProviderDefaultWhenModelUnset(t *testing.T) {
	clearFirstPassAllowlistEnv(t)
	t.Setenv("FIRST_PASS_PROVIDER", "openrouter")
	t.Setenv("REVIEW_FIRST_PASS_MODELS_OPENROUTER", "anthropic/claude-opus-5.5")

	cfg := Load()
	assertStringsEqual(t, cfg.ReviewFirstPassModelsOpenRouter,
		[]string{"anthropic/claude-opus-5.5", defaultFirstPassOpenRouterModel})
}

func assertStringsEqual(t *testing.T, got, want []string) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %q want %q", got, want)
	}
}

func TestLoadJiraTicketContext(t *testing.T) {
	t.Setenv("JIRA_BASE_URL", "https://acme.atlassian.net/")
	t.Setenv("JIRA_EMAIL", "bot@acme.example")
	t.Setenv("JIRA_API_TOKEN", "tok")
	t.Setenv("JIRA_PROJECT_KEYS", " XO, ab ,,XO ")
	cfg := Load()
	if cfg.JiraBaseURL != "https://acme.atlassian.net" {
		t.Errorf("JiraBaseURL = %q, want trailing slash trimmed", cfg.JiraBaseURL)
	}
	if cfg.JiraEmail != "bot@acme.example" || cfg.JiraAPIToken != "tok" {
		t.Errorf("credentials not loaded: %q %q", cfg.JiraEmail, cfg.JiraAPIToken)
	}
	if got := cfg.JiraProjectKeys; len(got) != 2 || got[0] != "XO" || got[1] != "AB" {
		t.Errorf("JiraProjectKeys = %v, want [XO AB]", got)
	}
	if !cfg.JiraEnabled() {
		t.Error("JiraEnabled must be true with url, email and token set")
	}
}

func TestLoadJiraDisabledUnlessAllThreeSet(t *testing.T) {
	t.Setenv("JIRA_BASE_URL", "https://acme.atlassian.net")
	t.Setenv("JIRA_EMAIL", "bot@acme.example")
	t.Setenv("JIRA_API_TOKEN", "")
	t.Setenv("JIRA_PROJECT_KEYS", "")
	cfg := Load()
	if cfg.JiraEnabled() {
		t.Error("JiraEnabled must be false without a token")
	}
	if len(cfg.JiraProjectKeys) != 0 {
		t.Errorf("JiraProjectKeys = %v, want empty", cfg.JiraProjectKeys)
	}
}

func TestLoadAdminLoginsNormalizesAndLowercases(t *testing.T) {
	t.Setenv("ADMIN_LOGINS", "Alice, bob")
	assertStringsEqual(t, Load().AdminLogins, []string{"alice", "bob"})
}

func TestLoadAdminLoginsEmptyWhenUnsetOrBlank(t *testing.T) {
	os.Unsetenv("ADMIN_LOGINS")
	if got := Load().AdminLogins; len(got) != 0 {
		t.Errorf("unset ADMIN_LOGINS = %v, want empty", got)
	}
	t.Setenv("ADMIN_LOGINS", " , ")
	if got := Load().AdminLogins; len(got) != 0 {
		t.Errorf("blank ADMIN_LOGINS = %v, want empty", got)
	}
}

func TestMentionHandleCanBeDisabledWithAnEmptyValue(t *testing.T) {
	t.Setenv("MENTION_HANDLE", "")
	if got := getEnvOrDefaultAllowEmpty("MENTION_HANDLE", "prism-pr-review-server"); got != "" {
		t.Fatalf("an explicitly empty handle must stay empty, got %q", got)
	}
	os.Unsetenv("MENTION_HANDLE")
	if got := getEnvOrDefaultAllowEmpty("MENTION_HANDLE", "prism-pr-review-server"); got != "prism-pr-review-server" {
		t.Fatalf("an unset handle takes the default, got %q", got)
	}
}

func TestLoad_ReplyPolicyV2DefaultsOn(t *testing.T) {
	cases := []struct {
		env  string
		want bool
	}{{"", true}, {"true", true}, {"false", false}, {"0", true}}
	for _, c := range cases {
		t.Run("REPLY_POLICY_V2="+c.env, func(t *testing.T) {
			t.Setenv("REPLY_POLICY_V2", c.env)
			if got := Load().ReplyPolicyV2; got != c.want {
				t.Errorf("got %v want %v", got, c.want)
			}
		})
	}
}

func TestLoad_SettleFooterKillSwitch(t *testing.T) {
	t.Setenv("PUBLISH_SETTLE_FOOTER", "")
	if Load().DisableSettleFooter {
		t.Fatal("the footer is on by default")
	}
	t.Setenv("PUBLISH_SETTLE_FOOTER", "false")
	if !Load().DisableSettleFooter {
		t.Fatal("PUBLISH_SETTLE_FOOTER=false turns it off")
	}
}

func TestGetEnvFloatOrDefaultRejectsNonFiniteValues(t *testing.T) {
	for _, v := range []string{"NaN", "Inf", "+Inf", "-Inf"} {
		t.Setenv("VERIFY_TEST_FLOAT", v)
		if got := getEnvFloatOrDefault("VERIFY_TEST_FLOAT", 150); got != 150 {
			t.Errorf("%s -> %v", v, got)
		}
	}
	t.Setenv("VERIFY_TEST_FLOAT", "42.5")
	if got := getEnvFloatOrDefault("VERIFY_TEST_FLOAT", 150); got != 42.5 {
		t.Errorf("42.5 -> %v", got)
	}
}

func TestVerifyBudgetKeepsTheDefaultForANegativeValue(t *testing.T) {
	if got := verifyBudget(-150); got != 150 {
		t.Fatalf("negative -> %v", got)
	}
	if got := verifyBudget(0); got != 0 {
		t.Fatalf("zero -> %v", got)
	}
}

func TestLoadOpenRouterProviderPreferences(t *testing.T) {
	t.Setenv("OPENROUTER_PROVIDER_ORDER", "digitalocean, fireworks")
	t.Setenv("OPENROUTER_PROVIDER_IGNORE", "google-vertex")
	t.Setenv("OPENROUTER_PROVIDER_MATCH", " deepseek/ ")
	cfg := Load()
	if strings.Join(cfg.OpenRouterProviderOrder, ",") != "digitalocean,fireworks" || strings.Join(cfg.OpenRouterProviderIgnore, ",") != "google-vertex" {
		t.Errorf("order=%q ignore=%q", cfg.OpenRouterProviderOrder, cfg.OpenRouterProviderIgnore)
	}
	if cfg.OpenRouterProviderMatch != "deepseek/" {
		t.Errorf("match=%q, want the trimmed prefix", cfg.OpenRouterProviderMatch)
	}

	t.Setenv("OPENROUTER_PROVIDER_ORDER", "")
	t.Setenv("OPENROUTER_PROVIDER_IGNORE", "")
	t.Setenv("OPENROUTER_PROVIDER_MATCH", "")
	cfg = Load()
	if len(cfg.OpenRouterProviderOrder) != 0 || len(cfg.OpenRouterProviderIgnore) != 0 || cfg.OpenRouterProviderMatch != "deepseek/" {
		t.Errorf("defaults: order=%q ignore=%q match=%q", cfg.OpenRouterProviderOrder, cfg.OpenRouterProviderIgnore, cfg.OpenRouterProviderMatch)
	}
}

func TestLoadReviewMaxWallClockDefaultCoversSizeTiers(t *testing.T) {
	for _, c := range []struct {
		agent, ceiling string
		want           int
	}{
		{"", "", 900},
		{"300", "", 900},
		{"1200", "", 1200},
		{"", "500", 500},
	} {
		t.Setenv("AGENT_WALL_CLOCK_SEC", c.agent)
		t.Setenv("REVIEW_MAX_WALL_CLOCK_SEC", c.ceiling)
		if got := Load().ReviewMaxWallClockSec; got != c.want {
			t.Errorf("agent %q ceiling %q: ReviewMaxWallClockSec=%d want %d", c.agent, c.ceiling, got, c.want)
		}
	}
}

func TestLoadEnsembleFinderAlertConfig(t *testing.T) {
	t.Setenv("ENSEMBLE_FINDER_ALERT_FLOOR", "")
	t.Setenv("ENSEMBLE_FINDER_ALERT_MIN_SAMPLES", "")
	t.Setenv("ENSEMBLE_FINDER_ALERT_WINDOW_MINUTES", "")
	t.Setenv("ENSEMBLE_FINDER_ALERT_COOLDOWN_MINUTES", "")
	cfg := Load()
	if cfg.EnsembleFinderAlertFloor != 0.5 || cfg.EnsembleFinderAlertMinSamples != 10 || cfg.EnsembleFinderAlertWindowMinutes != 60 || cfg.EnsembleFinderAlertCooldownMinutes != 60 {
		t.Fatalf("unexpected defaults: floor=%g min=%d window=%d cooldown=%d",
			cfg.EnsembleFinderAlertFloor, cfg.EnsembleFinderAlertMinSamples, cfg.EnsembleFinderAlertWindowMinutes, cfg.EnsembleFinderAlertCooldownMinutes)
	}

	t.Setenv("ENSEMBLE_FINDER_ALERT_FLOOR", "0.25")
	t.Setenv("ENSEMBLE_FINDER_ALERT_MIN_SAMPLES", "12")
	t.Setenv("ENSEMBLE_FINDER_ALERT_WINDOW_MINUTES", "30")
	t.Setenv("ENSEMBLE_FINDER_ALERT_COOLDOWN_MINUTES", "45")
	cfg = Load()
	if cfg.EnsembleFinderAlertFloor != 0.25 || cfg.EnsembleFinderAlertMinSamples != 12 || cfg.EnsembleFinderAlertWindowMinutes != 30 || cfg.EnsembleFinderAlertCooldownMinutes != 45 {
		t.Fatalf("unexpected custom values: floor=%g min=%d window=%d cooldown=%d",
			cfg.EnsembleFinderAlertFloor, cfg.EnsembleFinderAlertMinSamples, cfg.EnsembleFinderAlertWindowMinutes, cfg.EnsembleFinderAlertCooldownMinutes)
	}

	t.Setenv("ENSEMBLE_FINDER_ALERT_FLOOR", "1.5")
	if got := Load().EnsembleFinderAlertFloor; got != 0.5 {
		t.Fatalf("out-of-range floor=%g, want default 0.5", got)
	}
}

func TestLoadReviewSpansAndTranscripts(t *testing.T) {
	spanCases := []struct {
		env  string
		want bool
	}{
		{"", false},
		{"off", false},
		{"OFF", false},
		{"on", true},
		{" ON ", true},
		{"true", false},
		{"invalid", false},
	}
	for _, tc := range spanCases {
		t.Run("spans_"+tc.env, func(t *testing.T) {
			t.Setenv("REVIEW_SPANS", tc.env)
			if got := Load().ReviewSpans; got != tc.want {
				t.Errorf("REVIEW_SPANS=%q: got %v want %v", tc.env, got, tc.want)
			}
		})
	}

	transcriptCases := []struct {
		env  string
		want string
	}{
		{"", "failed"},
		{"failed", "failed"},
		{"FAILED", "failed"},
		{"all", "all"},
		{" ALL ", "all"},
		{"sample:10", "sample:10"},
		{"sample:1", "sample:1"},
		{"sample:0", "failed"},
		{"sample:-3", "failed"},
		{"sample:abc", "failed"},
		{"bogus", "failed"},
	}
	for _, tc := range transcriptCases {
		t.Run("transcripts_"+tc.env, func(t *testing.T) {
			t.Setenv("REVIEW_TRANSCRIPTS", tc.env)
			if got := Load().ReviewTranscripts; got != tc.want {
				t.Errorf("REVIEW_TRANSCRIPTS=%q: got %q want %q", tc.env, got, tc.want)
			}
		})
	}
}

func TestLoadLiteStackSwitches(t *testing.T) {
	t.Setenv("LITE_FIRST_PASS", "")
	t.Setenv("LITE_FIRST_PASS_SAMPLES", "")
	t.Setenv("PUBLISH_SUPPORT_BAR", "")
	cfg := Load()
	if cfg.LiteFirstPass || cfg.LiteFirstPassSamples != 2 || cfg.PublishSupportBar {
		t.Fatalf("unexpected defaults: lite_fp=%v samples=%d support_bar=%v",
			cfg.LiteFirstPass, cfg.LiteFirstPassSamples, cfg.PublishSupportBar)
	}

	for _, tc := range []struct {
		raw  string
		want bool
	}{
		{"", false},
		{"off", false},
		{"OFF", false},
		{"on", true},
		{" ON ", true},
		{"true", false},
		{"invalid", false},
	} {
		t.Setenv("LITE_FIRST_PASS", tc.raw)
		t.Setenv("PUBLISH_SUPPORT_BAR", tc.raw)
		got := Load()
		if got.LiteFirstPass != tc.want || got.PublishSupportBar != tc.want {
			t.Errorf("raw=%q: LiteFirstPass=%v PublishSupportBar=%v want %v",
				tc.raw, got.LiteFirstPass, got.PublishSupportBar, tc.want)
		}
	}

	for _, tc := range []struct {
		raw  string
		want int
	}{
		{"", 2},
		{"1", 1},
		{"4", 4},
		{"0", 2},
		{"-1", 2},
		{"abc", 2},
	} {
		t.Setenv("LITE_FIRST_PASS_SAMPLES", tc.raw)
		if got := Load().LiteFirstPassSamples; got != tc.want {
			t.Errorf("LITE_FIRST_PASS_SAMPLES=%q: got %d want %d", tc.raw, got, tc.want)
		}
	}
}

func TestLoad_GitHubAppPrivateKeyFromEnv(t *testing.T) {
	t.Setenv("GITHUB_APP_ID", "1")
	t.Setenv("GITHUB_APP_PRIVATE_KEY_PATH", "")
	t.Setenv("GITHUB_APP_PRIVATE_KEY", "-----BEGIN RSA PRIVATE KEY-----")
	cfg := Load()
	if cfg.GitHubAppPrivateKey != "-----BEGIN RSA PRIVATE KEY-----" {
		t.Fatalf("GitHubAppPrivateKey = %q", cfg.GitHubAppPrivateKey)
	}
	if !cfg.IsMultiUserMode() {
		t.Fatal("an inline key with an app id should count as App mode")
	}
}

func TestReviewTargetAllowed(t *testing.T) {
	t.Setenv("GITHUB_ORG_NAME", "Acme")
	t.Setenv("REVIEW_EXTRA_TARGETS", " Tools-Owner , other/Service ")
	cfg := Load()
	assertStringsEqual(t, cfg.ReviewExtraTargets, []string{"tools-owner", "other/service"})
	for _, tc := range []struct {
		owner, repo string
		want        bool
	}{
		{"acme", "example", true},
		{"ACME", "anything", true},
		{"tools-owner", "any-repo", true},
		{"Other", "service", true},
		{"other", "different", false},
		{"attacker", "example", false},
		{"acme-evil", "example", false},
	} {
		if got := cfg.ReviewTargetAllowed(tc.owner, tc.repo); got != tc.want {
			t.Errorf("ReviewTargetAllowed(%q, %q) = %t, want %t", tc.owner, tc.repo, got, tc.want)
		}
	}
	if !(&Config{}).ReviewTargetAllowed("anyone", "anything") {
		t.Error("without an org or extra targets every target is allowed")
	}
}

func TestReviewCapsDefaultAndKeepDefaultOnTypos(t *testing.T) {
	os.Unsetenv("USER_REVIEW_DAILY_CAP")
	os.Unsetenv("MENTION_DAILY_CAP")
	cfg := Load()
	if cfg.UserReviewDailyCap != 60 || cfg.MentionDailyCap != 6 {
		t.Fatalf("defaults = %d, %d, want 60, 6", cfg.UserReviewDailyCap, cfg.MentionDailyCap)
	}
	t.Setenv("USER_REVIEW_DAILY_CAP", "-1")
	t.Setenv("MENTION_DAILY_CAP", "0")
	cfg = Load()
	if cfg.UserReviewDailyCap != 60 || cfg.MentionDailyCap != 0 {
		t.Fatalf("got %d, %d, want 60, 0", cfg.UserReviewDailyCap, cfg.MentionDailyCap)
	}
}

func TestUserReviewDailyCapIsClampedToTheCountableRuns(t *testing.T) {
	t.Setenv("USER_REVIEW_DAILY_CAP", "501")
	if got := Load().UserReviewDailyCap; got != MaxUserReviewDailyCap {
		t.Fatalf("UserReviewDailyCap = %d, want %d", got, MaxUserReviewDailyCap)
	}
	t.Setenv("USER_REVIEW_DAILY_CAP", "500")
	if got := Load().UserReviewDailyCap; got != 500 {
		t.Fatalf("UserReviewDailyCap = %d, want 500", got)
	}
}

func TestListenAddrDefaultsPerMode(t *testing.T) {
	cases := []struct {
		name, devMode, clientID, bind, want string
	}{
		{"dev mode binds loopback", "true", "client", "", "127.0.0.1:8080"},
		{"no OAuth is dev mode", "", "", "", "127.0.0.1:8080"},
		{"prod binds every interface", "", "client", "", ":8080"},
		{"override in dev mode", "true", "client", "0.0.0.0", "0.0.0.0:8080"},
		{"override in prod", "", "client", "10.0.0.5", "10.0.0.5:8080"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("DEV_MODE", tc.devMode)
			t.Setenv("GITHUB_APP_CLIENT_ID", tc.clientID)
			t.Setenv("BIND_ADDRESS", tc.bind)
			t.Setenv("SERVER_PORT", "8080")
			if got := Load().ListenAddr(); got != tc.want {
				t.Fatalf("ListenAddr() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestAgentShellIsOffOutsideDevMode(t *testing.T) {
	cases := []struct {
		name, shell, devMode, clientID string
		want                           bool
	}{
		{"unset is off", "", "true", "client", false},
		{"on in dev mode", "on", "true", "client", true},
		{"on with no OAuth is dev mode", "on", "", "", true},
		{"on in production is refused", "on", "", "client", false},
		{"true is not on", "true", "true", "client", false},
		{"off", "off", "true", "client", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("AGENT_SHELL", tc.shell)
			t.Setenv("DEV_MODE", tc.devMode)
			t.Setenv("GITHUB_APP_CLIENT_ID", tc.clientID)
			if got := Load().AgentShell; got != tc.want {
				t.Fatalf("AgentShell = %t, want %t", got, tc.want)
			}
		})
	}
}
