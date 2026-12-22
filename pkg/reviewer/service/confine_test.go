package service

import (
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"pr-review-server/pkg/reviewer/runconfig"
)

func TestCodexChildReadsOnlyItsCheckoutAndContext(t *testing.T) {
	runtime := agentRuntime{backend: AgentBackendOpenRouter, model: "acme/model", effort: "low", openRouterBaseURL: DefaultOpenRouterBaseURL}
	plain := runtime.args("review this")
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	checkout, ctxDir := filepath.Join(root, "acme__example__pr1"), filepath.Join(root, "acme__example__pr1.ctx")
	for _, dir := range []string{checkout, ctxDir} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	link := filepath.Join(root, "link")
	if err := os.Symlink(checkout, link); err != nil {
		t.Fatal(err)
	}
	args, err := runtime.confinedTo(plain, link, ctxDir)
	if err != nil {
		t.Fatal(err)
	}

	if slices.Contains(args, "--sandbox") {
		t.Fatalf("the whole-filesystem read-only sandbox is still selected: %v", args)
	}
	joined := strings.Join(args, "\x00")
	for _, want := range []string{
		"-c\x00default_permissions=\"review\"",
		"-c\x00permissions.review.filesystem={ \":minimal\"=\"read\", " + strconv.Quote(checkout) + "=\"read\", " + strconv.Quote(ctxDir) + "=\"read\" }",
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
	args, err := runtime.confinedTo(plain, "/clones/pr1", "/clones/pr1.ctx")
	if err != nil {
		t.Fatal(err)
	}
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
		got, err := runtime.confinedTo(plain, "/clones/pr1", "/clones/pr1.ctx")
		if err != nil || !slices.Equal(got, plain) {
			t.Errorf("%s: shell mode args changed: %v %v", backend, got, err)
		}
	}
}

func TestCodexRunIsRefusedWhenADirectoryCannotBeNamedInTheProfile(t *testing.T) {
	runtime := agentRuntime{backend: AgentBackendOpenRouter, model: "acme/model", effort: "low", openRouterBaseURL: DefaultOpenRouterBaseURL}
	plain := runtime.args("review this")
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ok := filepath.Join(root, "ok")
	if err := os.Mkdir(ok, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{`a"="write", "x"="read`, "a b", "{x}", "a\nb"} {
		dir := filepath.Join(root, name)
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if got, err := runtime.confinedTo(plain, ok, dir); err == nil {
			t.Errorf("%q was accepted: %v", name, got)
		}
	}
	if got, err := runtime.confinedTo(plain, ok, filepath.Join(root, "missing")); err == nil {
		t.Errorf("a directory that does not exist was accepted: %v", got)
	}
}

func TestRunIsRefusedWithoutADirectoryToConfineItTo(t *testing.T) {
	for _, backend := range []string{AgentBackendClaude, AgentBackendOpenRouter} {
		runtime := agentRuntime{backend: backend}
		plain := []string{"exec", "--sandbox", "read-only"}
		if got, err := runtime.confinedTo(plain); err == nil {
			t.Errorf("%s: no directories accepted: %v", backend, got)
		}
		if got, err := runtime.confinedTo(plain, "/clones/pr1", ""); err == nil {
			t.Errorf("%s: empty directory accepted: %v", backend, got)
		}
	}
}
