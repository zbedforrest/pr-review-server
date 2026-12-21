package service

import (
	"slices"
	"strings"
	"testing"

	"pr-review-server/pkg/reviewer/runconfig"
)

func TestCodexChildReadsOnlyItsCheckoutAndContext(t *testing.T) {
	runtime := agentRuntime{backend: AgentBackendOpenRouter, model: "acme/model", effort: "low", openRouterBaseURL: DefaultOpenRouterBaseURL}
	plain := runtime.args("review this")
	args := runtime.confinedTo(plain, "/clones/acme__example__pr1", "/clones/acme__example__pr1.ctx")

	if slices.Contains(args, "--sandbox") {
		t.Fatalf("the whole-filesystem read-only sandbox is still selected: %v", args)
	}
	joined := strings.Join(args, "\x00")
	for _, want := range []string{
		"-c\x00default_permissions=\"review\"",
		"-c\x00permissions.review.filesystem={ \":minimal\"=\"read\", \"/clones/acme__example__pr1\"=\"read\", \"/clones/acme__example__pr1.ctx\"=\"read\" }",
		"-c\x00permissions.review.network={ enabled=false }",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("missing %q in %v", want, args)
		}
	}
	if strings.Contains(joined, "write") {
		t.Errorf("a confined child must get no writable path: %v", args)
	}
	if args[len(args)-1] != "review this" {
		t.Errorf("the prompt must stay the last argument, got %q", args[len(args)-1])
	}
	if len(args) != len(plain)+4 {
		t.Errorf("only the sandbox selection may change: %d args became %d", len(plain), len(args))
	}
}

func TestClaudeChildAddsOnlyTheExtraDirectories(t *testing.T) {
	runtime := agentRuntime{backend: AgentBackendClaude, model: "m", effort: "low"}
	plain := runtime.args("review this")
	args := runtime.confinedTo(plain, "/clones/pr1", "/clones/pr1.ctx")
	if got := argValue(args, "--add-dir"); got != "/clones/pr1.ctx" {
		t.Errorf("--add-dir = %q, want only the context directory", got)
	}
	if len(args) != len(plain)+2 {
		t.Errorf("unexpected extra args: %v", args[len(plain):])
	}
}

func TestConfinementIsOffWithAgentShell(t *testing.T) {
	runconfig.SetAgentShell(true)
	t.Cleanup(func() { runconfig.SetAgentShell(false) })
	for _, backend := range []string{AgentBackendClaude, AgentBackendOpenRouter} {
		runtime := agentRuntime{backend: backend, model: "m", effort: "low", openRouterBaseURL: DefaultOpenRouterBaseURL}
		plain := runtime.args("review this")
		if got := runtime.confinedTo(plain, "/clones/pr1", "/clones/pr1.ctx"); !slices.Equal(got, plain) {
			t.Errorf("%s: shell mode args changed: %v", backend, got)
		}
	}
}

func TestCodexProfileRejectsPathsThatCouldRewriteIt(t *testing.T) {
	runtime := agentRuntime{backend: AgentBackendOpenRouter, model: "acme/model", effort: "low", openRouterBaseURL: DefaultOpenRouterBaseURL}
	plain := runtime.args("review this")
	for _, dir := range []string{`/clones/a"="write", "/"="read`, "/clones/a b", "/clones/a\nb", "/clones/{x}", "relative/dir", ""} {
		got := runtime.confinedTo(plain, "/clones/ok", dir)
		if !slices.Equal(got, plain) {
			t.Errorf("%q changed the args: %v", dir, got)
		}
	}
}
