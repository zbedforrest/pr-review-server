package main

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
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
				"extra_field": "kept", "would_post_reason": "stale", "suggestion_start_line": 1,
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
	out, err := stamp(fixtureSidecar(t), fixtureDiff())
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
	if doc.Findings[0].WouldPostReason == "stale" {
		t.Errorf("a stale stamp survived: %s", out)
	}
	again, err := stamp(out, fixtureDiff())
	if err != nil || string(again) != string(out) {
		t.Errorf("restamping must be stable, err=%v", err)
	}
}
