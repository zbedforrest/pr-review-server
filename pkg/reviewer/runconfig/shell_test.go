package runconfig

import (
	"strings"
	"testing"
)

func agentShellOn(t *testing.T) {
	t.Helper()
	SetAgentShell(true)
	t.Cleanup(func() { SetAgentShell(false) })
}

func TestEveryProfileIsShellFreeByDefault(t *testing.T) {
	want := map[string]string{
		ProfileFull: "Read,Grep,Glob", ProfileLite: "Read,Grep,Glob",
		ProfileLiteClassic: "Read,Grep,Glob", ProfileLitePlus: "Read,Grep,Glob,Agent",
	}
	for _, profile := range Profiles() {
		effective, err := Expand(profile, testDefaults())
		if err != nil {
			t.Fatalf("%s: %v", profile, err)
		}
		if effective.Agent.Tools != want[profile] || strings.Contains(effective.Agent.Tools, "Bash") {
			t.Errorf("%s tools = %q, want %q", profile, effective.Agent.Tools, want[profile])
		}
		if !ValidTools(effective.Agent.Tools) {
			t.Errorf("%s tools %q must validate", profile, effective.Agent.Tools)
		}
	}
}

func TestAgentShellRestoresTheBashToolSets(t *testing.T) {
	agentShellOn(t)
	want := map[string]string{
		ProfileFull: "Read,Grep,Glob,Bash", ProfileLite: "Read,Grep,Glob,Bash",
		ProfileLiteClassic: "Read,Grep,Glob,Bash", ProfileLitePlus: "Read,Grep,Glob,Bash,Agent",
	}
	for _, profile := range Profiles() {
		effective, err := Expand(profile, testDefaults())
		if err != nil {
			t.Fatalf("%s: %v", profile, err)
		}
		if effective.Agent.Tools != want[profile] {
			t.Errorf("%s tools = %q, want %q", profile, effective.Agent.Tools, want[profile])
		}
		if !ValidTools(effective.Agent.Tools) {
			t.Errorf("%s tools %q must validate with the shell on", profile, effective.Agent.Tools)
		}
	}
}

func TestValidateRejectsBashWhileTheShellSwitchIsOff(t *testing.T) {
	for _, tools := range []string{"Read,Grep,Glob,Bash", "Read,Grep,Glob,Bash,Agent"} {
		cfg := testDefaults()
		cfg.Agent.Tools = tools
		if err := Validate(cfg, testPolicy()); err == nil {
			t.Errorf("tools %q must be rejected with the shell off", tools)
		}
	}
	agentShellOn(t)
	cfg := testDefaults()
	cfg.Agent.Tools = "Read,Grep,Glob,Bash"
	if err := Validate(cfg, testPolicy()); err != nil {
		t.Fatalf("Bash must validate with the shell on: %v", err)
	}
}

func TestWithoutShellDropsOnlyBash(t *testing.T) {
	for in, want := range map[string]string{
		"Read,Grep,Glob,Bash":        "Read,Grep,Glob",
		"Read, Grep,Glob,Bash,Agent": "Read,Grep,Glob,Agent",
		"Read,Grep,Glob":             "Read,Grep,Glob",
	} {
		if got := WithoutShell(in); got != want {
			t.Errorf("WithoutShell(%q) = %q, want %q", in, got, want)
		}
	}
}
