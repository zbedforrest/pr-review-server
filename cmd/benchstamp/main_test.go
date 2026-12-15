package main

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"pr-review-server/pkg/publisher"
	"pr-review-server/pkg/reviewer/payload"
	"pr-review-server/pkg/reviewer/types"
)

func fixtureSidecar(t *testing.T) []byte {
	t.Helper()
	finding := func(line int, comment string, extra map[string]any) map[string]any {
		out := map[string]any{
			"id": fmt.Sprintf("flows.json:%d:aaaaaaaaaaaa", line), "severity": "medium", "provenance": "agent",
			"state": "confirmed", "active": true, "file": "flows.json", "line": line, "comment": comment,
		}
		for k, v := range extra {
			out[k] = v
		}
		return out
	}
	body, err := json.Marshal(map[string]any{
		"schema_version": "1", "owner": "acme", "repo": "example", "pr_number": 1, "commit_sha": "abc",
		"kept_as_is": map[string]int{"x": 1},
		"findings": []any{
			finding(233, "Add the GET route.\n\n```suggestion\n      \"routes\": [\n        \"GET /admin/v1/journeys\",\n        \"POST /admin/entries\",\n        \"POST /admin/v1/journeys\"\n      ],\n```", map[string]any{
				"extra_field": "kept", "suggestion_start_line": 1,
				"source_before": []string{`    {`, `      "name": "list filters",`, `      "routes": [`},
				"source_after":  []string{`        "POST /admin/entries",`, `        "POST /admin/v1/journeys"`, `      ],`, `      "tests": []`, `    },`},
			}),
			finding(240, "Rename it.\n\n```suggestion\n-old\n+new\n```", map[string]any{"source_before": []string{"old"}}),
			finding(241, "The list is missing a route.", nil),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return body
}

func fixtureDiff() string {
	return "diff --git a/flows.json b/flows.json\n--- a/flows.json\n+++ b/flows.json\n@@ -219,0 +220,30 @@\n" + strings.Repeat("+x\n", 30)
}

func TestStampWritesTheStampsAndKeepsEveryOtherField(t *testing.T) {
	out, err := stamp(fixtureSidecar(t), fixtureDiff(), false)
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		KeptAsIs map[string]int `json:"kept_as_is"`
		Findings []struct {
			ExtraField          string `json:"extra_field"`
			WouldPost           *bool  `json:"would_post"`
			WouldPostReason     string `json:"would_post_reason"`
			SuggestionPost      string `json:"suggestion_post"`
			SuggestionStartLine int    `json:"suggestion_start_line"`
			SuggestionEndLine   int    `json:"suggestion_end_line"`
		} `json:"findings"`
	}
	if err := json.Unmarshal(out, &doc); err != nil {
		t.Fatal(err)
	}
	if doc.KeptAsIs["x"] != 1 || len(doc.Findings) != 3 || doc.Findings[0].ExtraField != "kept" {
		t.Fatalf("unrelated fields changed: %s", out)
	}
	want := []struct {
		post       string
		start, end int
	}{{"committable", 233, 236}, {"demoted", 0, 0}, {"none", 0, 0}}
	for i, w := range want {
		got := doc.Findings[i]
		if got.WouldPost == nil || got.SuggestionPost != w.post || got.SuggestionStartLine != w.start || got.SuggestionEndLine != w.end {
			t.Errorf("finding %d = %+v, want %+v", i, got, w)
		}
	}
	again, err := stamp(out, fixtureDiff(), false)
	if err != nil || string(again) != string(out) {
		t.Errorf("restamping must be stable, err=%v", err)
	}
}

func gateFindings() []payload.Finding {
	condition, observable := "Send the request.", "A 500 instead of a 200."
	contract := func(kind string) *types.FindingContract {
		return &types.FindingContract{
			SchemaVersion: 1, FindingKind: kind, Materiality: "current_impact", Falsifiability: "falsifiable",
			CurrentImpact: "Every request on this path returns a 500.", FalsifiableCondition: &condition,
			ExpectedObservable: &observable, Uncertainty: "None, the path is read directly from the handler.",
			SeverityRationale: "Hard failure on a live path.", Subjects: []types.FindingSubject{{Kind: "file", Path: "flows.json"}},
		}
	}
	finding := func(line int, kind string, v types.Verification) payload.Finding {
		v.Applied, v.Status, v.GateApplied = true, types.VerifyKeep, true
		return payload.Finding{
			ID: fmt.Sprintf("flows.json:%d:bbbbbbbbbbbb", line), Severity: "low", Provenance: "agent", State: "confirmed", Active: true,
			File: "flows.json", Line: line, Comment: fmt.Sprintf("Request %d fails on this path.", line),
			FindingContract: contract(kind), FindingContractStatus: "valid", Verification: &v,
		}
	}
	return []payload.Finding{
		finding(221, "production_behavior", types.Verification{Gate: "OK", GateLoweredFrom: "MEDIUM"}),
		finding(222, "operational_risk", types.Verification{Gate: "OK", GateLoweredFrom: "MEDIUM"}),
		finding(223, "test_quality", types.Verification{Gate: "GOOD"}),
		finding(224, "test_quality", types.Verification{Gate: "OK"}),
	}
}

func wouldPost(t *testing.T, sidecar []byte) []bool {
	t.Helper()
	var pl payload.Payload
	if err := json.Unmarshal(sidecar, &pl); err != nil {
		t.Fatal(err)
	}
	out := make([]bool, len(pl.Findings))
	for i, f := range pl.Findings {
		if f.WouldPost == nil {
			t.Fatalf("finding %s has no would_post", f.ID)
		}
		out[i] = *f.WouldPost
	}
	return out
}

func serverSidecar(t *testing.T, gateGoodInline, operationalRisk string, recordSettings bool) []byte {
	t.Helper()
	t.Setenv(publisher.GateEndorsedInlineEnv, gateGoodInline)
	t.Setenv(publisher.InlineOperationalRiskEnv, operationalRisk)
	pl := payload.Payload{SchemaVersion: "1", Owner: "acme", Repo: "example", PRNumber: 1, Findings: gateFindings()}
	settings := publisher.StampInlinePreview(pl.Findings, fixtureDiff(), publisher.DefaultPolicy())
	if recordSettings {
		pl.InlinePreview = settings
	}
	body, err := json.Marshal(pl)
	if err != nil {
		t.Fatal(err)
	}
	return body
}

func TestStampReproducesAServerStampFromItsRecordedSwitches(t *testing.T) {
	live := serverSidecar(t, "true", "true", true)
	if got := wouldPost(t, live); !reflect.DeepEqual(got, []bool{true, true, true, false}) {
		t.Fatalf("in-process stamps = %v", got)
	}
	t.Setenv(publisher.GateEndorsedInlineEnv, "")
	t.Setenv(publisher.InlineOperationalRiskEnv, "")

	out, err := stamp(live, fixtureDiff(), false)
	if err != nil {
		t.Fatal(err)
	}
	if got := wouldPost(t, out); !reflect.DeepEqual(got, wouldPost(t, live)) {
		t.Fatalf("restamped %v, the server stamped %v", got, wouldPost(t, live))
	}
}

func TestStampRefusesAnOlderSidecarItCannotReproduce(t *testing.T) {
	live := serverSidecar(t, "true", "true", false)
	t.Setenv(publisher.GateEndorsedInlineEnv, "")
	t.Setenv(publisher.InlineOperationalRiskEnv, "")

	if _, err := stamp(live, fixtureDiff(), false); err == nil || !strings.Contains(err.Error(), "cannot reproduce the would_post stamps of 2 of 4") {
		t.Fatalf("err = %v, want the two switch-dependent findings named", err)
	}

	kept, err := stamp(live, fixtureDiff(), true)
	if err != nil {
		t.Fatal(err)
	}
	if got := wouldPost(t, kept); !reflect.DeepEqual(got, wouldPost(t, live)) {
		t.Fatalf("--keep-would-post changed the stamps: %v", got)
	}
	if !strings.Contains(string(kept), `"suggestion_post":"none"`) || strings.Contains(string(kept), "inline_preview") {
		t.Fatalf("want suggestion stamps and no recorded settings: %s", kept)
	}

	t.Setenv(publisher.GateEndorsedInlineEnv, "true")
	t.Setenv(publisher.InlineOperationalRiskEnv, "true")
	if _, err := stamp(live, fixtureDiff(), false); err != nil {
		t.Fatalf("with the server's switches set the stamps reproduce: %v", err)
	}
}
