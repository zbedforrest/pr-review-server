package types

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

func TestLineCommentLineageExcludedFromJSON(t *testing.T) {
	base := LineComment{
		FilePath:    "pkg/app.go",
		LineNumber:  42,
		CommentBody: "nil dereference in handler",
		Importance:  "CRITICAL",
		ID:          "A-1",
	}
	withLineage := base
	withLineage.LineageID = FormatLineageID("agent", 2, 1, 3)
	withLineage.Parents = []string{FormatLineageID("first_pass", 1, 1, 1)}
	withLineage.AppendLineageEvent("verify", LineageActionKept, "")

	rawBase, err := json.Marshal(base)
	if err != nil {
		t.Fatalf("marshal base: %v", err)
	}
	rawWith, err := json.Marshal(withLineage)
	if err != nil {
		t.Fatalf("marshal with lineage: %v", err)
	}
	if !bytes.Equal(rawBase, rawWith) {
		t.Fatalf("LineComment JSON changed when lineage was populated:\nbase: %s\nwith: %s", rawBase, rawWith)
	}
	text := string(rawWith)
	for _, forbidden := range []string{"lineage_id", "parents", "lineage_events", "agent:i2:a1.3", "first_pass:i1:a1.1"} {
		if strings.Contains(text, forbidden) {
			t.Errorf("LineComment JSON leaked %q: %s", forbidden, text)
		}
	}
}

func TestLineageIDFormatAndHelpers(t *testing.T) {
	if got := FormatLineageID("agent", 0, 0, 1); got != "agent:i1:a1.1" {
		t.Fatalf("FormatLineageID zero defaults = %q, want agent:i1:a1.1", got)
	}
	if got := FormatLineageID("first_pass", 2, 2, 4); got != "first_pass:i2:a2.4" {
		t.Fatalf("FormatLineageID = %q, want first_pass:i2:a2.4", got)
	}

	var empty LineComment
	empty.AppendLineageEvent("verify", LineageActionKept, "")
	if len(empty.LineageEvents) != 0 {
		t.Fatalf("AppendLineageEvent should be a no-op without LineageID, got %+v", empty.LineageEvents)
	}

	a := LineComment{LineageID: "ensemble_merge:i1:a1.1"}
	a.AddLineageParent("agent:i1:a1.1")
	a.AddLineageParent("agent:i1:a1.1")
	a.AddLineageParent("ensemble_merge:i1:a1.1")
	if len(a.Parents) != 1 || a.Parents[0] != "agent:i1:a1.1" {
		t.Fatalf("Parents = %v, want [agent:i1:a1.1]", a.Parents)
	}

	b := a
	b.AppendLineageEvent("verify", LineageActionRevised, "")
	b.AddLineageParent("agent:i2:a1.1")
	if len(a.LineageEvents) != 0 || len(a.Parents) != 1 {
		t.Fatalf("value copy mutated original slices: events=%v parents=%v", a.LineageEvents, a.Parents)
	}
}
