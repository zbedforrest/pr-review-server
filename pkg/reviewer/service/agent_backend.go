package service

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"pr-review-server/pkg/reviewer/llm"
	"pr-review-server/pkg/reviewer/runconfig"
)

const (
	// AgentBackendClaude preserves the original Claude Code review runner.
	AgentBackendClaude = "claude"

	// AgentBackendOpenRouter runs Codex CLI against OpenRouter's Responses API.
	AgentBackendOpenRouter = "openrouter"

	// DefaultOpenRouterAgentModel is the exact OpenRouter slug used when an
	// OpenRouter review does not explicitly set AgentConfig.Model.
	DefaultOpenRouterAgentModel = "openai/gpt-5.6-sol"

	// DefaultOpenRouterBaseURL is OpenRouter's OpenAI-compatible API root.
	DefaultOpenRouterBaseURL = "https://openrouter.ai/api/v1"
)

// claudeDeniedTools is denied by name on every Claude child without a shell,
// so a sub-agent cannot be handed a tool its parent was not given.
const claudeDeniedTools = "Bash,Write,Edit,NotebookEdit,WebFetch,WebSearch"

type agentStreamParser func(SpawnedProcess, io.Writer, int) (*agentParseResult, error)

// agentRuntime is the fully resolved, validated backend configuration for one
// review. Keeping this separate from AgentConfig lets us fail before cloning a
// repository when a backend is unknown or its credential is missing.
type agentRuntime struct {
	backend             string
	command             string
	model               string
	effort              string
	openRouterBaseURL   string
	parseStream         agentStreamParser
	reportsServingModel bool
}

func resolveAgentRuntime(cfg AgentConfig) (agentRuntime, error) {
	backend := strings.ToLower(strings.TrimSpace(cfg.Backend))
	if backend == "" {
		backend = AgentBackendClaude
	}

	effort := strings.TrimSpace(cfg.Effort)
	if effort == "" {
		effort = DefaultAgentEffort
	}

	switch backend {
	case AgentBackendClaude:
		model := strings.TrimSpace(cfg.Model)
		if model == "" {
			model = DefaultAgentModel
		}
		parseFn := parseAgentStream
		if cfg.RecordSpans {
			secret := cfg.AnthropicAPIKey
			parseFn = func(proc SpawnedProcess, logFile io.Writer, maxTurns int) (*agentParseResult, error) {
				return parseAgentStreamWithRecorder(proc, logFile, maxTurns, newTurnRecorder(time.Now(), secret))
			}
		}
		return agentRuntime{
			backend:             backend,
			command:             claudeCommand,
			model:               model,
			effort:              effort,
			parseStream:         parseFn,
			reportsServingModel: true,
		}, nil

	case AgentBackendOpenRouter:
		if strings.TrimSpace(cfg.OpenRouterAPIKey) == "" {
			return agentRuntime{}, errors.New("agent: OPENROUTER_API_KEY is required when AGENT_BACKEND=openrouter")
		}
		model := strings.TrimSpace(cfg.Model)
		if model == "" {
			model = DefaultOpenRouterAgentModel
		}
		baseURL := strings.TrimSpace(cfg.OpenRouterBaseURL)
		if baseURL == "" {
			baseURL = DefaultOpenRouterBaseURL
		}
		return agentRuntime{
			backend:           backend,
			command:           codexCommand,
			model:             model,
			effort:            effort,
			openRouterBaseURL: baseURL,
			parseStream: func(proc SpawnedProcess, logFile io.Writer, maxTurns int) (*agentParseResult, error) {
				var rec *turnRecorder
				if cfg.RecordSpans {
					rec = newTurnRecorder(time.Now(), cfg.OpenRouterAPIKey)
				}
				return parseCodexStreamModelWithRecorder(proc, logFile, maxTurns, baseURL, model, rec)
			},
			reportsServingModel: false,
		}, nil

	default:
		return agentRuntime{}, fmt.Errorf("agent: unsupported backend %q (want %q or %q)",
			cfg.Backend, AgentBackendClaude, AgentBackendOpenRouter)
	}
}

func (r agentRuntime) args(prompt string) []string {
	return r.argsWithTools(prompt, "")
}

// argsWithTools is args with the Claude tool allowlist chosen by the caller
// (empty means runconfig.DefaultTools); the Codex backend's sandbox is
// fixed by its own flags.
func (r agentRuntime) argsWithTools(prompt, tools string) []string {
	return r.argsWithToolsAndSchema(prompt, tools, "")
}

// argsWithToolsAndSchema additionally hands the Claude CLI a JSON schema for
// its structured output (--json-schema); empty means none. Codex has no
// equivalent flag, so the schema is ignored there.
func (r agentRuntime) argsWithToolsAndSchema(prompt, tools, jsonSchema string) []string {
	return r.argsWithToolsSystemAndSchema(prompt, tools, "", jsonSchema)
}

func (r agentRuntime) argsWithToolsSystemAndSchema(prompt, tools, systemPrompt, jsonSchema string) []string {
	if strings.TrimSpace(tools) == "" {
		tools = runconfig.DefaultTools(false)
	}
	if r.backend == AgentBackendClaude {
		args := []string{
			"-p", prompt,
			"--model", r.model,
			"--effort", r.effort,
		}
		if runconfig.AgentShellEnabled() {
			args = append(args, "--tools", tools, "--permission-mode", "bypassPermissions")
		} else {
			// A stored config from a shell deployment may still name Bash.
			tools = runconfig.WithoutShell(tools)
			args = append(args,
				"--tools", tools,
				"--permission-mode", "dontAsk",
				"--allowedTools", tools,
				"--disallowedTools", claudeDeniedTools,
				// Confines Read, Grep and Glob to the cwd and --add-dir, symlinks resolved.
				"--restricted",
			)
		}
		args = append(args,
			"--output-format", "stream-json",
			"--verbose", // required by `claude` when combining --print + stream-json
		)
		args = append(args, llm.ClaudeCodeIsolationArgs()...)
		if systemPrompt != "" {
			args = append(args, "--system-prompt", systemPrompt)
		}
		if jsonSchema != "" {
			args = append(args, "--json-schema", jsonSchema)
		}
		return args
	}

	if systemPrompt != "" {
		prompt = systemPrompt + "\n\n" + prompt
	}
	// Every provider setting is an explicit CLI override so a developer's
	// ~/.codex/config.toml cannot silently route a review somewhere else.
	// env_key names the environment variable; the secret itself never appears
	// in argv or the raw JSONL log.
	return []string{
		"exec",
		"--json",
		"--ephemeral",
		"--ignore-user-config",
		"--ignore-rules",
		"--sandbox", "read-only",
		"-c", `approval_policy="never"`,
		"-c", `model_provider="openrouter"`,
		"-c", `model_providers.openrouter.name="OpenRouter"`,
		"-c", "model_providers.openrouter.base_url=" + strconv.Quote(r.openRouterBaseURL),
		"-c", `model_providers.openrouter.env_key="OPENROUTER_API_KEY"`,
		"-c", `model_providers.openrouter.wire_api="responses"`,
		"-c", `model_providers.openrouter.request_max_retries=8`,
		"-c", `model_providers.openrouter.stream_max_retries=8`,
		"-c", `web_search="disabled"`,
		// The reviewed checkout's AGENTS.md and skills must not become instructions.
		"-c", "project_doc_max_bytes=0",
		"-c", "skills.include_instructions=false",
		"-c", "model_reasoning_effort=" + strconv.Quote(r.effort),
		// These settings affect model-invoked shell commands, not the Codex
		// process itself. Codex can still authenticate to OpenRouter, while its
		// shell tool cannot inspect credentials inherited from the server.
		"-c", `shell_environment_policy.ignore_default_excludes=false`,
		"-c", `shell_environment_policy.exclude=["DATABASE_URL","GOOGLE_APPLICATION_CREDENTIALS","GITHUB_TOKEN","GEMINI_API_KEY","OPENROUTER_API_KEY","ANTHROPIC_API_KEY","GITHUB_APP_PRIVATE_KEY_PATH","GITHUB_APP_PRIVATE_KEY","GITHUB_APP_CLIENT_SECRET","SESSION_SECRET"]`,
		"-m", r.model,
		prompt,
	}
}

// tomlSafePath admits the absolute paths the server builds for checkouts.
// Anything else could change the meaning of the inline TOML profile.
var tomlSafePath = regexp.MustCompile(`^/[A-Za-z0-9._/@+-]+$`)

// confinedTo limits what the child can read to dirs: the working directory
// first, then any extra directory. Claude takes the extras as --add-dir on
// top of --restricted. Codex swaps its read-only sandbox, which can read the
// whole filesystem, for a permissions profile that mounts only dirs and the
// system paths its shell needs. With AGENT_SHELL on, args are returned as is.
// A directory that cannot be named safely in the profile is an error: the
// run must fail rather than start with unscoped reads.
func (r agentRuntime) confinedTo(args []string, dirs ...string) ([]string, error) {
	if runconfig.AgentShellEnabled() {
		return args, nil
	}
	// An empty directory would resolve to the server's own working directory.
	if len(dirs) == 0 {
		return nil, fmt.Errorf("agent: no directory to confine the run to")
	}
	for _, dir := range dirs {
		if strings.TrimSpace(dir) == "" {
			return nil, fmt.Errorf("agent: empty directory in the confinement list")
		}
	}
	if r.backend == AgentBackendClaude {
		for _, dir := range dirs[1:] {
			args = append(args, "--add-dir", dir)
		}
		return args, nil
	}
	roots := []string{`":minimal"="read"`}
	for _, dir := range dirs {
		real, err := realPath(dir)
		if err != nil {
			return nil, fmt.Errorf("agent: resolve %q for the Codex permissions profile: %w", dir, err)
		}
		if !tomlSafePath.MatchString(real) {
			return nil, fmt.Errorf("agent: %q cannot be named in the Codex permissions profile", real)
		}
		roots = append(roots, strconv.Quote(real)+`="read"`)
	}
	profile := []string{
		"-c", `default_permissions="review"`,
		"-c", "permissions.review.filesystem={ " + strings.Join(roots, ", ") + " }",
		"-c", "permissions.review.network={ enabled=false }",
	}
	confined := make([]string, 0, len(args)+len(profile))
	swapped := false
	for i := 0; i < len(args); i++ {
		if args[i] == "--sandbox" && i+1 < len(args) && args[i+1] == "read-only" {
			confined = append(confined, profile...)
			swapped = true
			i++
			continue
		}
		confined = append(confined, args[i])
	}
	if !swapped {
		return nil, fmt.Errorf("agent: Codex args carry no sandbox selection to replace")
	}
	return confined, nil
}

// realPath is the absolute, symlink-free form of dir, which is what a mount
// namespace matches on.
func realPath(dir string) (string, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(abs)
}

// parseCodexStream parses `codex exec --json` JSONL. Codex reports the final
// response as a completed agent_message item and failures as turn.failed or
// error events. Unlike Claude's stream, it does not currently expose the
// serving model, so model verification is handled by the pinned runtime model.
func parseCodexStream(proc SpawnedProcess, logFile io.Writer, maxTurns int) (*agentParseResult, error) {
	return parseCodexStreamModel(proc, logFile, maxTurns, DefaultOpenRouterBaseURL, "")
}

func parseCodexStreamModel(proc SpawnedProcess, logFile io.Writer, maxTurns int, baseURL, modelSlug string) (*agentParseResult, error) {
	return parseCodexStreamModelWithRecorder(proc, logFile, maxTurns, baseURL, modelSlug, nil)
}

func parseCodexStreamModelWithRecorder(proc SpawnedProcess, logFile io.Writer, maxTurns int, baseURL, modelSlug string, rec *turnRecorder) (*agentParseResult, error) {
	result := &agentParseResult{}
	defer func() {
		if rec != nil {
			result.spans = rec.Finish(time.Now())
		}
	}()
	turnCompleted := false
	consecutiveExemptItems := 0
	exemptItemCeiling := 2*maxTurns + 16
	scanner := bufio.NewScanner(proc.Stdout())
	scanner.Buffer(make([]byte, 64*1024), 8*1024*1024)

	for scanner.Scan() {
		line := scanner.Bytes()
		_, _ = logFile.Write(line)
		_, _ = logFile.Write([]byte{'\n'})
		if len(bytes.TrimSpace(line)) > 0 {
			result.lastEvent = truncate(string(line), 2000)
		}

		var ev map[string]any
		if err := json.Unmarshal(line, &ev); err != nil {
			continue
		}
		if rec != nil {
			rec.ObserveCodex(ev, time.Now())
		}

		eventType, _ := ev["type"].(string)
		switch eventType {
		case "item.completed":
			item, _ := ev["item"].(map[string]any)
			itemType, _ := item["type"].(string)
			if itemType == "" || itemType == "reasoning" || itemType == "agent_message" {
				consecutiveExemptItems++
				if consecutiveExemptItems > exemptItemCeiling {
					_ = proc.Kill()
					return result, fmt.Errorf("exceeded consecutive budget-exempt item ceiling (%d)", exemptItemCeiling)
				}
			} else {
				consecutiveExemptItems = 0
			}
			// Preserve the completed terminal response. It represents the result of
			// prior work, not another work item, so it does not consume budget.
			if itemType == "agent_message" {
				result.assistantTurns++
				if text, ok := item["text"].(string); ok {
					result.finalOutput = text
				}
			}
			// Count completed concrete work items so MaxTurns remains a meaningful
			// work bound. Provider-internal reasoning and the terminal answer are
			// excluded because neither represents another tool/file operation.
			if codexToolItemTypes[itemType] && codexItemExecuted(item) {
				result.toolCalls++
			}
			if itemType != "" && itemType != "reasoning" && itemType != "agent_message" {
				result.budgetUnits++
				if result.budgetUnits%5 == 0 || result.budgetUnits == 1 {
					log.Printf("[AGENT] turn-budget unit %d/%d (completed non-reasoning items)", result.budgetUnits, maxTurns)
				}
				if result.budgetUnits > maxTurns {
					_ = proc.Kill()
					return result, fmt.Errorf("exceeded max-turns (%d) after %d budget units", maxTurns, result.budgetUnits)
				}
			}
		case "turn.completed":
			turnCompleted = true
			result.streamErr = ""
			noteCodexUsage(result, ev, baseURL, modelSlug)

		case "turn.failed":
			result.streamErr = codexErrorMessage(ev["error"], "turn failed")

		case "error":
			if !turnCompleted {
				result.streamErr = codexErrorMessage(ev, "unspecified Codex error")
			}
		}
	}

	if err := scanner.Err(); err != nil {
		_ = proc.Kill()
		return result, fmt.Errorf("read stdout: %w", err)
	}
	return result, nil
}

// codexToolItemTypes are the items that show the agent touched the checkout
// or the network rather than answering from the prompt alone.
var codexToolItemTypes = map[string]bool{
	"command_execution": true, "file_change": true, "mcp_tool_call": true, "web_search": true,
}

// codexItemExecuted is true for a tool item that actually ran. A search
// that found nothing exits 1 and still read the checkout; a missing
// executable (126, 127) or a sandbox refusal, which bubblewrap reports on
// the command's own output, did not. The item.completed envelope already
// says the item finished, so an absent status counts as completed.
func codexItemExecuted(item map[string]any) bool {
	if status, ok := item["status"].(string); ok && status != "completed" {
		return false
	}
	if code, ok := item["exit_code"].(float64); ok && (code == 126 || code == 127) {
		return false
	}
	output, _ := item["aggregated_output"].(string)
	return !strings.HasPrefix(strings.TrimSpace(output), "bwrap:")
}

func codexErrorMessage(v any, fallback string) string {
	if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
		return truncate(s, 2000)
	}
	if obj, ok := v.(map[string]any); ok {
		if s, ok := obj["message"].(string); ok && strings.TrimSpace(s) != "" {
			return truncate(s, 2000)
		}
		if nested, exists := obj["error"]; exists {
			if msg := codexErrorMessage(nested, ""); msg != "" {
				return msg
			}
		}
	}
	if b, err := json.Marshal(v); err == nil && string(b) != "null" && string(b) != "{}" {
		return truncate(string(b), 2000)
	}
	return fallback
}

func noteCodexUsage(r *agentParseResult, ev map[string]any, baseURL, modelSlug string) {
	usage, ok := ev["usage"].(map[string]any)
	if !ok {
		return
	}
	count := func(key string) float64 {
		v, _ := usage[key].(float64)
		return v
	}
	input, cached, output := count("input_tokens"), count("cached_input_tokens"), count("output_tokens")
	reasoning := count("reasoning_output_tokens")
	r.inputTokens += int64(input)
	r.cachedInputTokens += int64(cached)
	r.outputTokens += int64(output)
	r.reasoningOutputTokens += int64(reasoning)
	if modelSlug != "" {
		if price, ok := openRouterPrices.price(baseURL, modelSlug); ok {
			r.costUSD += ((input-cached)*price[0] + cached*price[1] + output*price[2]) / 1e6
		}
	}
	log.Printf("[AGENT] codex usage input=%d cached=%d output=%d reasoning=%d", int64(input), int64(cached), int64(output), int64(reasoning))
}
