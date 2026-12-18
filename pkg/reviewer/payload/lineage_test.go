package payload

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"pr-review-server/pkg/reviewer/types"
)

func TestBuildLineageOffMatchesBaseGolden(t *testing.T) {
	comments := []types.LineComment{
		{
			FilePath:    "main.go",
			LineNumber:  10,
			Importance:  "CRITICAL",
			CommentBody: "nil dereference on empty request",
			State:       "confirmed",
			LineageID:   "ensemble_merge:i1:a1.1",
			Parents:     []string{"agent:i1:a1.1", "agent:i2:a1.1"},
			LineageEvents: []types.LineageEvent{
				{Stage: "ensemble_merge", Action: types.LineageActionClustered, Reason: "author"},
				{Stage: "verify", Action: types.LineageActionKept},
			},
		},
		{
			FilePath:    "util.go",
			LineNumber:  20,
			Importance:  "LOW",
			CommentBody: "unused helper",
			State:       "rejected",
			Inactive:    true,
			LineageID:   "first_pass:i1:a1.1",
			LineageEvents: []types.LineageEvent{
				{Stage: "dispositions", Action: types.LineageActionDropped, Reason: "agent_rejected"},
			},
		},
		{
			FilePath:    "SUMMARY",
			LineNumber:  0,
			CommentBody: "One critical issue found.",
			Summary:     &types.SummaryBlock{Verdict: "request_changes", Upshot: "Fix nil dereference."},
		},
	}

	off, err := json.Marshal(Build("acme", "example", 7, "abc1234567890", comments, "", nil,
		WithLineage(false),
		WithKilledFindings([]types.LineComment{{FilePath: "old.go", LineNumber: 5, CommentBody: "inherited", LineageID: "agent:i1:a1.2"}}),
	))
	if err != nil {
		t.Fatalf("marshal off: %v", err)
	}

	goldenPath := filepath.Join("testdata", "sidecar_lineage_off.golden.json")
	golden, err := os.ReadFile(goldenPath)
	if err != nil {
		t.Fatalf("read golden %s: %v", goldenPath, err)
	}
	golden = bytes.TrimRight(golden, "\r\n")
	if !bytes.Equal(golden, off) {
		t.Fatalf("sidecar with lineage off differs from base golden:\ngolden: %s\ngot:    %s", golden, off)
	}
	for _, key := range []string{`"lineage_id"`, `"parents"`, `"lineage_events"`, `"killed_findings"`} {
		if strings.Contains(string(off), key) {
			t.Errorf("sidecar with lineage off must not contain %s", key)
		}
	}
}

func TestBuildLineageOnCopiesLineageAndListsKilledFindings(t *testing.T) {
	survivor := types.LineComment{
		FilePath:    "main.go",
		LineNumber:  10,
		Importance:  "CRITICAL",
		CommentBody: "nil pointer dereference",
		LineageID:   "ensemble_merge:i1:a1.1",
		Parents:     []string{"agent:i1:a1.1", "agent:i2:a1.1"},
	}
	survivor.AppendLineageEvent("ensemble_merge", types.LineageActionClustered, "author")
	survivor.AppendLineageEvent("verify", types.LineageActionKept, "")

	gateDropped := types.LineComment{
		FilePath:    "handler.go",
		LineNumber:  22,
		Importance:  "MEDIUM",
		CommentBody: "speculative race",
		LineageID:   "ensemble_merge:i1:a1.2",
		Parents:     []string{"agent:i1:a1.2"},
		Verification: &types.Verification{
			Status:       types.VerifyKeep,
			Applied:      true,
			Gate:         "BAD",
			GateCategory: "speculative",
			GateApplied:  true,
		},
	}
	gateDropped.AppendLineageEvent("quality_gate", types.LineageActionDropped, "speculative")

	verifierHeld := types.LineComment{
		FilePath:    "store.go",
		LineNumber:  30,
		Importance:  "LOW",
		CommentBody: "minor naming note",
		LineageID:   "ensemble_merge:i1:a1.3",
		Verification: &types.Verification{
			Status:    types.VerifyKeep,
			Applied:   true,
			LowValue:  true,
			ValueKind: "nitpick",
		},
	}
	verifierHeld.AppendLineageEvent("verify_agent", types.LineageActionHeld, "nitpick")

	scopeDropped := types.LineComment{
		FilePath:    "base_only.go",
		LineNumber:  4,
		Importance:  "MEDIUM",
		CommentBody: "inherited issue",
		LineageID:   "agent:i1:a1.9",
	}
	scopeDropped.AppendLineageEvent("scope_filter", types.LineageActionDropped, "inherited_path")

	pl := Build("acme", "example", 1, "abc1234",
		[]types.LineComment{survivor, gateDropped, verifierHeld},
		"", nil,
		WithLineage(true),
		WithKilledFindings([]types.LineComment{scopeDropped}),
	)

	raw, err := json.Marshal(pl)
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	decoded, err := Decode(raw)
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if len(decoded.Findings) != 3 {
		t.Fatalf("len(Findings)=%d, want 3", len(decoded.Findings))
	}
	if decoded.Findings[0].LineageID != "ensemble_merge:i1:a1.1" {
		t.Errorf("survivor lineage_id=%q", decoded.Findings[0].LineageID)
	}
	if len(decoded.Findings[0].Parents) != 2 {
		t.Errorf("survivor parents=%v", decoded.Findings[0].Parents)
	}
	if len(decoded.Findings[0].LineageEvents) != 2 {
		t.Errorf("survivor events=%+v", decoded.Findings[0].LineageEvents)
	}

	if len(decoded.KilledFindings) != 3 {
		t.Fatalf("len(KilledFindings)=%d, want 3: %+v", len(decoded.KilledFindings), decoded.KilledFindings)
	}
	byID := map[string]KilledFinding{}
	for _, kf := range decoded.KilledFindings {
		byID[kf.LineageID] = kf
	}
	if kf := byID["agent:i1:a1.9"]; kf.Stage != "scope_filter" || kf.Action != types.LineageActionDropped || kf.Reason != "inherited_path" {
		t.Errorf("unexpected scope_filter killed finding: %+v", kf)
	}
	if kf := byID["ensemble_merge:i1:a1.2"]; kf.Stage != "quality_gate" || kf.Action != types.LineageActionDropped || kf.Reason != "speculative" {
		t.Errorf("unexpected quality_gate killed finding: %+v", kf)
	}
	if kf := byID["ensemble_merge:i1:a1.3"]; kf.Stage != "verify_agent" || kf.Action != types.LineageActionHeld || kf.Reason != "nitpick" {
		t.Errorf("unexpected verify_agent killed finding: %+v", kf)
	}
}

func TestBuildKilledFindingsPreservesEarliestCauseAndNeutralNoEvent(t *testing.T) {
	multiKill := types.LineComment{
		FilePath:    "a.go",
		LineNumber:  10,
		Importance:  "MEDIUM",
		CommentBody: "killed twice",
		LineageID:   "ensemble_merge:i1:a1.1",
	}
	multiKill.AppendLineageEvent("verify", types.LineageActionDropped, "verifier_drop")
	multiKill.AppendLineageEvent("quality_gate", types.LineageActionDropped, "speculative")

	earlierDropped := types.LineComment{
		FilePath:    "b.go",
		LineNumber:  12,
		Importance:  "MEDIUM",
		CommentBody: "already killed earlier",
		LineageID:   "ensemble_merge:i1:a1.2",
	}
	earlierDropped.AppendLineageEvent("verify", types.LineageActionHeld, "verifier_hold")

	laterDuplicate := earlierDropped
	laterDuplicate.AppendLineageEvent("quality_gate", types.LineageActionDropped, "noise")

	inactiveNoEvent := types.LineComment{
		FilePath:    "c.go",
		LineNumber:  15,
		Importance:  "LOW",
		CommentBody: "inactive without event",
		State:       "unverified",
		Inactive:    true,
		LineageID:   "first_pass:i1:a1.1",
	}

	pl := Build("acme", "example", 1, "abc1234",
		[]types.LineComment{multiKill, laterDuplicate, inactiveNoEvent},
		"", nil,
		WithLineage(true),
		WithKilledFindings([]types.LineComment{earlierDropped}),
	)

	byID := map[string]KilledFinding{}
	for _, kf := range pl.KilledFindings {
		byID[kf.LineageID] = kf
	}

	if kf := byID["ensemble_merge:i1:a1.1"]; kf.Stage != "verify" || kf.Action != types.LineageActionDropped || kf.Reason != "verifier_drop" || len(kf.LineageEvents) != 2 {
		t.Errorf("multi-kill overwrote earliest cause: %+v", kf)
	}
	if kf := byID["ensemble_merge:i1:a1.2"]; kf.Stage != "verify" || kf.Action != types.LineageActionHeld || kf.Reason != "verifier_hold" || len(kf.LineageEvents) != 2 {
		t.Errorf("duplicate kill overwrote earliest cause or dropped later event: %+v", kf)
	}
	if kf := byID["first_pass:i1:a1.1"]; kf.Stage != "pipeline" || kf.Action != types.LineageActionDropped || kf.Reason != "no_event" {
		t.Errorf("inactive finding without events = %+v, want stage=pipeline action=dropped reason=no_event", kf)
	}
}
