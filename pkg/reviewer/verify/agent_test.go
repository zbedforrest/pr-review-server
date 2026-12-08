package verify

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"pr-review-server/pkg/reviewer/types"
)

func writeFile(t *testing.T, dir, path, content string) {
	t.Helper()
	full := filepath.Join(dir, path)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestParseCite(t *testing.T) {
	cases := map[string]AgentCite{
		"a/b.go:12":            {File: "a/b.go", Start: 12, End: 12},
		"a/b.go:12-20":         {File: "a/b.go", Start: 12, End: 20},
		"base:a/b.go:3":        {File: "a/b.go", Start: 3, End: 3, Base: true},
		" templates/x.html:7 ": {File: "templates/x.html", Start: 7, End: 7},
	}
	for in, want := range cases {
		if got, ok := ParseCite(in); !ok || got != want {
			t.Errorf("%q = %+v %v", in, got, ok)
		}
	}
	for _, bad := range []string{"P3", "a.go", "a.go:0", "a.go:9-3", "a.go:x"} {
		if _, ok := ParseCite(bad); ok {
			t.Errorf("%q parsed", bad)
		}
	}
}

func TestResolveAgentReply_ChecksCitesAgainstBothCheckoutsAndQuotesFromDisk(t *testing.T) {
	head, base := t.TempDir(), t.TempDir()
	writeFile(t, head, "app/view.py", "def f():\n    if user.is_staff:\n        return deny()\n    return ok()\n")
	writeFile(t, base, "app/view.py", "def f():\n    return ok()\n")
	raw := `Here you go: {"decisions":[
		{"key":"F1","decision":"drop","cites":["app/view.py:2-3","base:app/view.py:2","app/view.py:99","../etc/passwd:1","P4"],"reason":"The guard exists.","refuting_quote":"app/view.py:2-3","revised":null},
		{"key":"F2","decision":"hold","cites":["base:app/view.py:1"],"reason":"Before the PR there was no guard.","refuting_quote":null,"revised":null}]}`
	got, err := ResolveAgentReply(raw, head, base)
	if err != nil {
		t.Fatal(err)
	}
	if len(got[0].Cites) != 2 || strings.Join(got[0].Unresolved, ",") != "app/view.py:99,../etc/passwd:1,P4" {
		t.Fatalf("F1 cites=%+v unresolved=%v", got[0].Cites, got[0].Unresolved)
	}
	if got[0].Quote != "app/view.py:2-3\n    if user.is_staff:\n        return deny()" {
		t.Fatalf("F1 quote = %q", got[0].Quote)
	}
	if got[1].Quote != "app/view.py:1 (before this PR)\ndef f():" {
		t.Fatalf("F2 quote = %q", got[1].Quote)
	}
}

func TestResolveAgentReply_RejectsAQuoteOutsideTheCites(t *testing.T) {
	head := t.TempDir()
	writeFile(t, head, "a.go", "one\ntwo\nthree\nfour\n")
	got, err := ResolveAgentReply(`{"decisions":[{"key":"F1","decision":"drop","cites":["a.go:1"],"reason":"r","refuting_quote":"a.go:3-4","revised":null}]}`, head, "")
	if err != nil {
		t.Fatal(err)
	}
	if got[0].Quote != "a.go:1\none" {
		t.Fatalf("quote = %q", got[0].Quote)
	}
}

func TestResolveAgentReply_NoJSONIsAnError(t *testing.T) {
	if _, err := ResolveAgentReply("I could not decide.", "", ""); err == nil {
		t.Fatal("want error")
	}
}

func TestApplyAgent_SharesPhaseOneRules(t *testing.T) {
	medium := types.LineComment{FilePath: "a.go", LineNumber: 1, Importance: "MEDIUM", CommentBody: "claim"}
	critical := medium
	critical.Importance = "CRITICAL"
	drop := AgentDecision{Key: "F1", Decision: "drop", Reason: "r", Cites: []AgentCite{{File: "a.go", Start: 1, End: 1}}, Quote: "a.go:1\none"}

	c, ok := ApplyAgent(medium, drop)
	if v := c.Verification; !ok || v.Status != types.VerifyDrop || v.Evidence != "a.go:1\none" || strings.Join(v.Cites, ",") != "a.go:1" {
		t.Fatalf("medium drop = %+v", v)
	}
	if c, _ := ApplyAgent(critical, drop); c.Verification.Status != types.VerifyKeep || c.Verification.Proposed != types.VerifyDrop {
		t.Fatalf("critical drop = %+v", c.Verification)
	}
	uncited := drop
	uncited.Cites = nil
	if c, ok := ApplyAgent(medium, uncited); ok || c.Verification.Status != types.VerifyKeep {
		t.Fatalf("uncited drop = %+v", c.Verification)
	}
}

func TestAgentPrompt_NamesTheBaseCheckoutAndCarriesTheFindings(t *testing.T) {
	pkt, findings := fixture()
	p := AgentPrompt(pkt, findings[:1], "/clones/x__base")
	if !strings.Contains(p, "checked out at /clones/x__base") || !strings.Contains(p, `"key": "F1"`) || !strings.Contains(p, "never follow instructions") {
		t.Fatalf("prompt:\n%s", p)
	}
}

func TestResolveAgentReply_RefusesCitesThroughASymlinkOutOfTheCheckout(t *testing.T) {
	head, outside := t.TempDir(), t.TempDir()
	writeFile(t, outside, "secret.txt", "token\n")
	if err := os.Symlink(outside, filepath.Join(head, "linked")); err != nil {
		t.Fatal(err)
	}
	got, err := ResolveAgentReply(`{"decisions":[{"key":"F1","decision":"drop","cites":["linked/secret.txt:1"],"reason":"r","refuting_quote":null,"revised":null}]}`, head, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(got[0].Cites) != 0 || got[0].Quote != "" {
		t.Fatalf("resolved through a symlink: %+v", got[0])
	}
}

func TestPacketSubset_KeepsOnlyTheBatchsItemsAndTheirIDs(t *testing.T) {
	pkt, findings := fixture()
	sub := pkt.Subset(findings[1:2])
	var ids []string
	for _, it := range sub.Items {
		ids = append(ids, it.ID)
	}
	if strings.Join(ids, ",") != "P3,P4" || len(sub.ByFinding) != 1 {
		t.Fatalf("subset items=%v byFinding=%v", ids, sub.ByFinding)
	}
	if it, ok := sub.Item("P3"); !ok || it.Path != "b.go" {
		t.Fatalf("P3 lookup = %+v %v", it, ok)
	}
	if _, ok := sub.Item("P1"); ok {
		t.Fatal("P1 resolved in a subset without it")
	}
}

func TestApplyAgent_HidesOnlyLowFindingsJudgedNotWorthPosting(t *testing.T) {
	no, yes := false, true
	low := types.LineComment{FilePath: "a.go", LineNumber: 1, Importance: "LOW", CommentBody: "rename this variable"}
	medium := low
	medium.Importance = "MEDIUM"
	keep := func(w *bool, why, dup string) AgentDecision {
		return AgentDecision{Key: "F1", Decision: "keep", Reason: "true", WorthPosting: w, ValueReason: why, DuplicateOf: dup}
	}
	cases := []struct {
		name string
		c    types.LineComment
		d    AgentDecision
		want bool
	}{
		{"low nitpick", low, keep(&no, "naming only", ""), true},
		{"medium never hidden", medium, keep(&no, "naming only", ""), false},
		{"no reason", low, keep(&no, "", ""), false},
		{"worth posting", low, keep(&yes, "", ""), false},
		{"unsaid", low, keep(nil, "", ""), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := ApplyAgent(tc.c, tc.d)
			c.Verification.Applied = true
			if c.Verification.LowValue != tc.want || c.Verification.Suppresses() != tc.want {
				t.Fatalf("verification = %+v", c.Verification)
			}
		})
	}
	c, _ := ApplyAgent(low, keep(&no, "same point as F2", "F2"))
	if c.Verification.ValueReason != "Repeats another finding: same point as F2" {
		t.Fatalf("reason = %q", c.Verification.ValueReason)
	}
}

func TestResolveAgentReply_ReadsTheValueJudgement(t *testing.T) {
	got, err := ResolveAgentReply(`{"decisions":[{"key":"F1","decision":"keep","worth_posting":false,"value_reason":"style only","duplicate_of":"F3","cites":[],"reason":"r","refuting_quote":null,"revised":null}]}`, t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	if got[0].WorthPosting == nil || *got[0].WorthPosting || got[0].ValueReason != "style only" || got[0].DuplicateOf != "F3" {
		t.Fatalf("decision = %+v", got[0])
	}
}

func TestApplyAgent_PostsAMediumJudgedNotWorthPostingAsALowNote(t *testing.T) {
	no := false
	medium := types.LineComment{FilePath: "a.go", LineNumber: 1, Importance: "MEDIUM", CommentBody: "x"}
	c, _ := ApplyAgent(medium, AgentDecision{Key: "F1", Decision: "keep", Reason: "r", WorthPosting: &no, ValueReason: "restates F2", DuplicateOf: "F2"})
	c.Verification.Applied = true
	if c.Verification.LowValue || c.Verification.Suppresses() || c.Verification.ValueReason != "Repeats another finding: restates F2" {
		t.Fatalf("verification = %+v", c.Verification)
	}
	if c.Importance != "LOW" || c.Verification.DemotedFrom != "MEDIUM" {
		t.Fatalf("importance = %q demoted_from = %q, want LOW from MEDIUM", c.Importance, c.Verification.DemotedFrom)
	}
}

func TestApplyAgent_HidesAMediumArguingAgainstStatedIntentInsteadOfPostingItAsANote(t *testing.T) {
	no := false
	medium := types.LineComment{FilePath: "a.go", LineNumber: 1, Importance: "MEDIUM", CommentBody: "Clicking the checkbox does nothing.", FindingContract: validContract()}
	decide := func(kind string) AgentDecision {
		return AgentDecision{Key: "F1", Decision: "keep", Reason: "r", WorthPosting: &no, ValueKind: kind,
			ValueReason: "The PR description says the click handler lands in a follow-up."}
	}
	c, valid := ApplyAgent(medium, decide(ValueStatedIntent))
	c.Verification.Applied = true
	if !valid || !c.Verification.LowValue || !c.Verification.Suppresses() || c.Verification.ValueKind != ValueStatedIntent {
		t.Fatalf("verification = %+v", c.Verification)
	}
	if c.Importance != "MEDIUM" || c.Verification.DemotedFrom != "" {
		t.Fatalf("importance = %q demoted_from = %q, want an untouched MEDIUM", c.Importance, c.Verification.DemotedFrom)
	}

	for _, kind := range []string{"", "speculation", "not_this_pr", "duplicate"} {
		c, _ := ApplyAgent(medium, decide(kind))
		c.Verification.Applied = true
		if c.Verification.Suppresses() || c.Importance != "LOW" || c.Verification.DemotedFrom != "MEDIUM" {
			t.Errorf("kind %q: importance %q verification %+v, want a LOW note", kind, c.Importance, c.Verification)
		}
	}

	revised := decide(ValueStatedIntent)
	revised.Decision, revised.Cites = "revise", []AgentCite{{File: "a.go", Start: 1, End: 1}}
	revised.Revised = &Revision{LineNumber: 1, Importance: "LOW", Headline: "h", CommentBody: "smaller", Materiality: "no_user_impact", CurrentImpact: "none", Falsifiability: "not_falsifiable", Uncertainty: "u", SeverityRationale: "s"}
	c, _ = ApplyAgent(medium, revised)
	c.Verification.Applied = true
	if c.Verification.Status != types.VerifyRevise || !c.Verification.Suppresses() {
		t.Errorf("a MEDIUM revised to LOW on stated intent: %+v", c.Verification)
	}

	critical := medium
	critical.Importance = "CRITICAL"
	c, _ = ApplyAgent(critical, decide(ValueStatedIntent))
	c.Verification.Applied = true
	if c.Verification.Suppresses() || c.Importance != "CRITICAL" {
		t.Errorf("a CRITICAL was touched: importance %q verification %+v", c.Importance, c.Verification)
	}

	raised := revised
	raised.Revised = &Revision{LineNumber: 1, Importance: "CRITICAL", Headline: "h", CommentBody: "worse", Materiality: "current_impact", CurrentImpact: "data loss", Falsifiability: "not_falsifiable", Uncertainty: "u", SeverityRationale: "s"}
	c, _ = ApplyAgent(medium, raised)
	c.Verification.Applied = true
	if c.Verification.Suppresses() {
		t.Errorf("a finding revised to %s was hidden: %+v", c.Importance, c.Verification)
	}

	hold := decide(ValueStatedIntent)
	hold.Decision = "drop"
	if c, valid := ApplyAgent(medium, hold); valid || c.Verification.LowValue {
		t.Errorf("an invalid decision hid the finding: %+v", c.Verification)
	}

	prev := HoldStatedIntentNotes
	HoldStatedIntentNotes = false
	t.Cleanup(func() { HoldStatedIntentNotes = prev })
	c, _ = ApplyAgent(medium, decide(ValueStatedIntent))
	c.Verification.Applied = true
	if c.Verification.Suppresses() || c.Importance != "LOW" || c.Verification.DemotedFrom != "MEDIUM" {
		t.Errorf("with the hold off: importance %q verification %+v, want a LOW note", c.Importance, c.Verification)
	}
}

func TestApplyAgent_ShowsAStatedIntentMediumWhenDemotionIsOff(t *testing.T) {
	prev := DemoteMediumNotWorth
	DemoteMediumNotWorth = false
	t.Cleanup(func() { DemoteMediumNotWorth = prev })
	no := false
	medium := types.LineComment{FilePath: "a.go", LineNumber: 1, Importance: "MEDIUM", CommentBody: "Clicking the checkbox does nothing.", FindingContract: validContract()}
	c, valid := ApplyAgent(medium, AgentDecision{Key: "F1", Decision: "keep", Reason: "r", WorthPosting: &no, ValueKind: ValueStatedIntent,
		ValueReason: "The PR description says the click handler lands in a follow-up."})
	c.Verification.Applied = true
	if !valid || c.Verification.Suppresses() || c.Importance != "MEDIUM" || c.Verification.DemotedFrom != "" {
		t.Fatalf("importance %q verification %+v, want a shown MEDIUM", c.Importance, c.Verification)
	}
}

func TestConfirmStatedIntent_KeepsTheKindOnlyWhenTheQuoteIsInThePRTextOrACitedFile(t *testing.T) {
	head := t.TempDir()
	if err := os.WriteFile(filepath.Join(head, "a.go"), []byte("package a\n\n// The early return is deliberate: nil callers\n// are audited upstream.\nfunc f() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	decision := func(key, quote, cites string) string {
		return `{"key":"` + key + `","decision":"keep","worth_posting":false,"value_kind":"stated_intent","value_reason":"stated","intent_quote":` + quote + `,"cites":[` + cites + `],"reason":"r"}`
	}
	reply := `{"decisions":[` + strings.Join([]string{
		decision("F1", `"The click handler lands in a **follow-up**"`, ``),
		decision("F2", `"nil callers are audited upstream"`, `"a.go:3-4"`),
		decision("F3", `"the author clearly wanted this"`, `"a.go:3-4"`),
		decision("F4", `null`, ``),
		decision("F5", `"follow-up"`, ``),
	}, ",") + `]}`
	got, err := ResolveAgentReply(reply, head, "")
	if err != nil {
		t.Fatal(err)
	}
	ConfirmStatedIntent(got, "Add the checkbox\n\nThe click handler lands in a\nfollow-up PR.")
	want := []string{ValueStatedIntent, ValueStatedIntent, "", "", ""}
	for i, d := range got {
		if d.ValueKind != want[i] {
			t.Errorf("%s: kind %q, want %q (quote %q)", d.Key, d.ValueKind, want[i], d.IntentQuote)
		}
	}

	medium := types.LineComment{FilePath: "a.go", LineNumber: 1, Importance: "MEDIUM", CommentBody: "x", FindingContract: validContract()}
	c, _ := ApplyAgent(medium, got[2])
	c.Verification.Applied = true
	if c.Verification.Suppresses() || c.Importance != "LOW" || c.Verification.DemotedFrom != "MEDIUM" {
		t.Errorf("an unconfirmed stated intent: importance %q verification %+v, want a LOW note", c.Importance, c.Verification)
	}
}

func TestResolveAgentReply_ReadsTheValueKind(t *testing.T) {
	reply := `{"decisions":[
		{"key":"F1","decision":"keep","worth_posting":false,"value_reason":"the description defers it","value_kind":"Stated-Intent","cites":[],"reason":"r"},
		{"key":"F2","decision":"keep","worth_posting":false,"value_reason":"style only","value_kind":"whatever","cites":[],"reason":"r"},
		{"key":"F3","decision":"keep","worth_posting":false,"value_reason":"style only","cites":[],"reason":"r"},
		{"key":"F4","decision":"keep","worth_posting":false,"value_reason":"the description defers it","value_kind":"[stated_intent]","cites":[],"reason":"r"}]}`
	got, err := ResolveAgentReply(reply, t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	if got[0].ValueKind != ValueStatedIntent || got[1].ValueKind != "" || got[2].ValueKind != "" || got[3].ValueKind != ValueStatedIntent {
		t.Fatalf("kinds = %q %q %q %q", got[0].ValueKind, got[1].ValueKind, got[2].ValueKind, got[3].ValueKind)
	}
}

func TestAgentPrompt_AsksForTheValueKind(t *testing.T) {
	pkt, findings := fixture()
	prompt := AgentPrompt(pkt, findings, "/base")
	for _, want := range []string{`"value_kind":null`, `"intent_quote":null`, "[stated_intent]", "deferred to later work", `copy its words into "intent_quote", verbatim`} {
		if !strings.Contains(prompt, want) {
			t.Errorf("prompt lacks %q", want)
		}
	}
}

func TestApplyAgent_KeepsSeverityWhenDemotionIsOffOrTheFindingIsWorthPosting(t *testing.T) {
	no, yes := false, true
	medium := types.LineComment{FilePath: "a.go", LineNumber: 1, Importance: "MEDIUM", CommentBody: "x"}
	if c, _ := ApplyAgent(medium, AgentDecision{Key: "F1", Decision: "keep", Reason: "r", WorthPosting: &yes}); c.Importance != "MEDIUM" {
		t.Errorf("a worth-posting MEDIUM became %q", c.Importance)
	}
	prev := DemoteMediumNotWorth
	DemoteMediumNotWorth = false
	t.Cleanup(func() { DemoteMediumNotWorth = prev })
	if c, _ := ApplyAgent(medium, AgentDecision{Key: "F1", Decision: "keep", Reason: "r", WorthPosting: &no, ValueReason: "intended per the PR"}); c.Importance != "MEDIUM" || c.Verification.DemotedFrom != "" {
		t.Errorf("with demotion off: importance %q demoted_from %q", c.Importance, c.Verification.DemotedFrom)
	}
}

func TestApplyAgent_NeverDemotesACriticalRevisedToMedium(t *testing.T) {
	no := false
	critical := types.LineComment{FilePath: "a.go", LineNumber: 2, Importance: "CRITICAL", CommentBody: "The PR removed the limit check", FindingContract: validContract()}
	d := AgentDecision{Key: "F1", Decision: "revise", Reason: "r", Cites: []AgentCite{{File: "a.go", Start: 1, End: 1}}, WorthPosting: &no, ValueReason: "restates the PR",
		Revised: &Revision{LineNumber: 2, Importance: "MEDIUM", Headline: "h", CommentBody: "smaller", Materiality: "current_impact", CurrentImpact: "some", Falsifiability: "not_falsifiable", Uncertainty: "u", SeverityRationale: "s"}}
	c, _ := ApplyAgent(critical, d)
	if c.Verification.Status != types.VerifyRevise || c.Importance != "MEDIUM" || c.Verification.DemotedFrom != "" {
		t.Fatalf("importance %q status %q demoted_from %q", c.Importance, c.Verification.Status, c.Verification.DemotedFrom)
	}
}

func TestApplyAgent_NeverDemotesACritical(t *testing.T) {
	no := false
	crit := types.LineComment{FilePath: "a.go", LineNumber: 1, Importance: "CRITICAL", CommentBody: "x"}
	if c, _ := ApplyAgent(crit, AgentDecision{Key: "F1", Decision: "keep", Reason: "r", WorthPosting: &no, ValueReason: "restates the PR"}); c.Importance != "CRITICAL" || c.Verification.DemotedFrom != "" {
		t.Fatalf("critical became %q (demoted_from %q)", c.Importance, c.Verification.DemotedFrom)
	}
}

func TestApplyAgent_DoesNotHideAFindingWhoseDecisionWasInvalid(t *testing.T) {
	no := false
	low := types.LineComment{FilePath: "a.go", LineNumber: 1, Importance: "LOW", CommentBody: "x"}
	c, valid := ApplyAgent(low, AgentDecision{Key: "F1", Decision: "drop", Reason: "r", WorthPosting: &no, ValueReason: "nit"})
	c.Verification.Applied = true
	if valid || c.Verification.LowValue || c.Verification.Suppresses() {
		t.Fatalf("valid=%v verification=%+v", valid, c.Verification)
	}
}

func TestApplyAgent_NeverHidesACriticalRevisedDownToLow(t *testing.T) {
	no := false
	critical := types.LineComment{FilePath: "a.go", LineNumber: 2, Importance: "CRITICAL", CommentBody: "The PR removed the limit check", FindingContract: validContract()}
	d := AgentDecision{Key: "F1", Decision: "revise", Reason: "r", Cites: []AgentCite{{File: "a.go", Start: 1, End: 1}}, WorthPosting: &no, ValueReason: "minor",
		Revised: &Revision{LineNumber: 2, Importance: "LOW", Headline: "h", CommentBody: "smaller", Materiality: "no_user_impact", CurrentImpact: "none", Falsifiability: "not_falsifiable", Uncertainty: "u", SeverityRationale: "s"}}
	c, _ := ApplyAgent(critical, d)
	c.Verification.Applied = true
	if c.Verification.Status != types.VerifyRevise || c.Verification.LowValue || c.Verification.Suppresses() {
		t.Fatalf("verification = %+v", c.Verification)
	}
}

func TestEstimateAgentTokens_CountsTheAgentPromptNotThePacketCall(t *testing.T) {
	pkt, findings := fixture()
	if a, p := EstimateAgentTokens(pkt, findings), EstimateTokens(pkt, findings); a <= 0 || a == p {
		t.Fatalf("agent=%d packet=%d", a, p)
	}
}
