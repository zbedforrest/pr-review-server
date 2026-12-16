package service

import (
	"strings"
	"testing"
)

func TestAgentSeverityV2Prompt(t *testing.T) {
	t.Setenv("AGENT_CLAIM_EVIDENCE", "true")
	t.Setenv("AGENT_SEVERITY_V2", "")
	build := func() string {
		t.Helper()
		got, err := buildAgentPromptContent("main", nil, "", nil, nil, nil, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	lite := func() string {
		return buildLitePromptV2Content("main", liteDiff{Text: "diff"}, "", nil, false)
	}
	off, liteOff := build(), lite()
	if strings.Contains(off, "Importance rules.") || !strings.Contains(off, "keep the importance at LOW") {
		t.Fatal("default full prompt changed")
	}
	t.Setenv("AGENT_SEVERITY_V2", "true")
	on := build()
	if !strings.Contains(on, "Importance rules.") || strings.Contains(on, "keep the importance at LOW") {
		t.Fatal("severity rules not applied to the full prompt")
	}
	if !strings.Contains(on, "unverified against the pinned version") {
		t.Fatal("full prompt lost the unverified-claim wording the publisher hold reads")
	}
	if lite() != liteOff {
		t.Fatal("lite prompt changed under AGENT_SEVERITY_V2")
	}
}
