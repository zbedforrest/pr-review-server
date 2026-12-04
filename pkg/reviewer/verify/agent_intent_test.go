package verify

import (
	"testing"

	"pr-review-server/pkg/reviewer/types"
)

func TestAgentReply_AMediumAgainstStatedIntentIsHeldNotPostedAsANote(t *testing.T) {
	reply := `{"decisions":[
		{"key":"F1","decision":"keep","worth_posting":false,"value_kind":"stated_intent","value_reason":"The PR description says the click handler lands in a follow-up.","cites":[],"reason":"r"},
		{"key":"F2","decision":"keep","worth_posting":false,"value_kind":"not_this_pr","value_reason":"The merge-base behaves the same way.","cites":[],"reason":"r"}]}`
	decisions, err := ResolveAgentReply(reply, t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	medium := types.LineComment{FilePath: "a.go", LineNumber: 1, Importance: "MEDIUM", CommentBody: "Clicking the checkbox does nothing."}

	intent, _ := ApplyAgent(medium, decisions[0])
	intent.Verification.Applied = true
	if !intent.Verification.Suppresses() || intent.Importance != "MEDIUM" || intent.Verification.DemotedFrom != "" {
		t.Errorf("stated intent: importance %q verification %+v, want a held MEDIUM", intent.Importance, intent.Verification)
	}

	other, _ := ApplyAgent(medium, decisions[1])
	other.Verification.Applied = true
	if other.Verification.Suppresses() || other.Importance != "LOW" || other.Verification.DemotedFrom != "MEDIUM" {
		t.Errorf("another ground: importance %q verification %+v, want a LOW note", other.Importance, other.Verification)
	}
}
