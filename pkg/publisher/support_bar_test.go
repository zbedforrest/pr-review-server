package publisher

import (
	"context"
	"strings"
	"testing"

	"pr-review-server/db"
	"pr-review-server/pkg/reviewer/payload"
	"pr-review-server/pkg/reviewer/types"
)

func TestSupportBarRule1_TwoIndependentSourcesPassInlineBar(t *testing.T) {
	commentable := map[string]map[int]bool{"a.go": {10: true, 12: true}}
	lowSupport2 := f("low-2", "low", "a.go", 10, "real low bug seen twice")
	lowSupport2.Support = 2
	lowSupport1 := f("low-1", "low", "a.go", 12, "real low bug seen once")
	lowSupport1.Support = 1

	off := DefaultPolicy()
	selOff := Select([]payload.Finding{lowSupport2, lowSupport1}, nil, commentable, off)
	if len(selOff.Inline) != 0 {
		t.Fatalf("SupportBar off: Inline = %v, want empty", ids(selOff.Inline))
	}

	on := DefaultPolicy()
	on.SupportBar = true
	selOn := Select([]payload.Finding{lowSupport2, lowSupport1}, nil, commentable, on)
	if got := ids(selOn.Inline); len(got) != 1 || got[0] != "low-2" {
		t.Fatalf("SupportBar on: Inline = %v, want [low-2]", got)
	}
}

func TestSupportBarRule2_ReanchorNearestAddedOrContainingHunk(t *testing.T) {
	added := map[string]map[int]bool{
		"a.go": {11: true, 60: true},
	}
	hunks := map[string][]Hunk{
		"a.go": {
			{OldStart: 10, OldLines: 2, NewStart: 10, NewLines: 3},
			{OldStart: 40, OldLines: 25, NewStart: 40, NewLines: 26},
		},
	}
	commentable := map[string]map[int]bool{
		"a.go": {10: true, 11: true, 12: true, 40: true, 42: true, 60: true},
	}

	nearOutside := f("near", "medium", "a.go", 5, "outside hunk but within 10 lines of added 11")
	inHunkFar := f("hunk", "medium", "a.go", 42, "inside hunk 40..65, >10 lines from added 60")
	tooFar := f("far", "medium", "a.go", 100, "far from every added line and outside hunks")
	onAdded := f("exact", "medium", "a.go", 11, "already on added line")

	reanchored, moved := Reanchor([]payload.Finding{nearOutside, inHunkFar, tooFar, onAdded}, added, hunks, commentable)
	byID := map[string]payload.Finding{}
	for _, x := range reanchored {
		byID[x.ID] = x
	}
	if byID["near"].Line != 11 || !moved["near"] {
		t.Fatalf("near = line %d moved=%v, want line 11 moved=true", byID["near"].Line, moved["near"])
	}
	if byID["hunk"].Line != 60 || !moved["hunk"] {
		t.Fatalf("hunk = line %d moved=%v, want line 60 moved=true", byID["hunk"].Line, moved["hunk"])
	}
	if byID["far"].Line != 100 || moved["far"] {
		t.Fatalf("far = line %d moved=%v, want line 100 moved=false", byID["far"].Line, moved["far"])
	}
	if byID["exact"].Line != 11 || moved["exact"] {
		t.Fatalf("exact = line %d moved=%v, want line 11 moved=false", byID["exact"].Line, moved["exact"])
	}

	nearWithSuggestion := nearOutside
	nearWithSuggestion.Comment = "Bad nil check.\n```suggestion\nif x != nil {\n```"
	roundBase := Round{
		Owner: "acme", Repo: "example", Number: 10, HeadSHA: "abc1234",
		Findings:    []payload.Finding{nearWithSuggestion},
		Commentable: commentable,
		AddedLines:  added,
		Hunks:       hunks,
	}

	ghOff := newFakeGitHub()
	pubOff := &Publisher{GH: ghOff, Ledger: newFakeLedger(), Policy: DefaultPolicy()}
	repOff, err := pubOff.Publish(context.Background(), roundBase)
	if err != nil {
		t.Fatalf("Publish off: %v", err)
	}
	if repOff.InlinePosted != 0 {
		t.Fatalf("SupportBar off: InlinePosted = %d, want 0", repOff.InlinePosted)
	}

	ghOn := newFakeGitHub()
	polOn := DefaultPolicy()
	polOn.SupportBar = true
	pubOn := &Publisher{GH: ghOn, Ledger: newFakeLedger(), Policy: polOn}
	repOn, err := pubOn.Publish(context.Background(), roundBase)
	if err != nil {
		t.Fatalf("Publish on: %v", err)
	}
	if repOn.InlinePosted != 1 || len(ghOn.reviews) != 1 || ghOn.reviews[0].comments[0].Line != 11 {
		t.Fatalf("SupportBar on: rep=%+v reviews=%+v", repOn, ghOn.reviews)
	}
	if strings.Contains(ghOn.reviews[0].comments[0].Body, "```suggestion") {
		t.Fatalf("re-anchored comment must demote suggestion fence, got:\n%s", ghOn.reviews[0].comments[0].Body)
	}
}

func TestSupportBarRule3_LibraryClaimHoldLiftedOnlyForRule1AndOtherHoldsWin(t *testing.T) {
	libClaim := func(id string, support int) payload.Finding {
		x := f(id, "medium", "a.go", 10, "This library default is recalled from memory and fails.")
		x.Support = support
		return x
	}

	polOff := DefaultPolicy()
	if got := HoldReason(libClaim("c1", 2), polOff); got != HoldLibraryClaim {
		t.Fatalf("SupportBar off: HoldReason = %q, want %q", got, HoldLibraryClaim)
	}

	polOn := DefaultPolicy()
	polOn.SupportBar = true
	if got := HoldReason(libClaim("c2", 2), polOn); got != "" {
		t.Fatalf("SupportBar on + support 2: HoldReason = %q, want empty", got)
	}
	if got := HoldReason(libClaim("c3", 1), polOn); got != HoldLibraryClaim {
		t.Fatalf("SupportBar on + support 1: HoldReason = %q, want %q", got, HoldLibraryClaim)
	}

	verHeld := libClaim("vheld", 3)
	verHeld.Verification = &types.Verification{Status: types.VerifyHold, Applied: true}
	if got := HoldReason(verHeld, polOn); got != HoldVerifierHold {
		t.Fatalf("verifier hold must still win: got %q, want %q", got, HoldVerifierHold)
	}

	gateBad := libClaim("gbad", 3)
	gateBad.Verification = &types.Verification{Status: types.VerifyKeep, Applied: true, Gate: "BAD", GateApplied: true}
	if got := HoldReason(gateBad, polOn); got != HoldQualityGate {
		t.Fatalf("quality-gate BAD must still win: got %q, want %q", got, HoldQualityGate)
	}

	regClaim := f("reg", "medium", "a.go", 10, "Previously this handler kept `checkAuth` but this PR removed the guard `checkAuth`.")
	regClaim.Support = 3
	regClaim.DiffHunk = "@@ -1,3 +1,4 @@\n func h() {\n+    log()\n     checkAuth()\n }"
	if got := HoldReason(regClaim, polOn); got != HoldRegressionClaim {
		t.Fatalf("uncited regression hold must still win: got %q, want %q", got, HoldRegressionClaim)
	}
}

func TestSupportBarRule4_LowFirstPassCapPerPR(t *testing.T) {
	commentable := map[string]map[int]bool{"a.go": {1: true, 2: true, 3: true, 4: true, 5: true}}
	makeLowFP := func(id string, line int) payload.Finding {
		x := f(id, "low", "a.go", line, "low first-pass issue")
		x.Provenance = payload.ProvenanceCheckedFirstPass
		x.Support = 1
		x.Verification = &types.Verification{Gate: "GOOD", GateApplied: true}
		return x
	}
	t.Setenv(GateEndorsedInlineEnv, "true")

	pol := DefaultPolicy()
	pol.SupportBar = true
	pol.InlineCap = 10
	pol.InlinePRCap = 10

	findings := []payload.Finding{
		makeLowFP("fp1", 1), makeLowFP("fp2", 2), makeLowFP("fp3", 3), makeLowFP("fp4", 4), makeLowFP("fp5", 5),
	}
	sel := Select(findings, nil, commentable, pol)
	if got := ids(sel.Inline); len(got) != 3 {
		t.Fatalf("single round LOW first-pass inline = %v (len %d), want 3", got, len(got))
	}
	if len(sel.Annotations) != 2 {
		t.Fatalf("overflow LOW first-pass annotations = %v, want 2", ids(sel.Annotations))
	}

	ledger := newFakeLedger()
	gh := newFakeGitHub()
	pub := &Publisher{GH: gh, Ledger: ledger, Policy: pol}

	r1 := Round{
		Owner: "acme", Repo: "example", Number: 55, HeadSHA: "sha1",
		Findings:    []payload.Finding{makeLowFP("fp1", 1), makeLowFP("fp2", 2)},
		Commentable: commentable,
	}
	rep1, err := pub.Publish(context.Background(), r1)
	if err != nil || rep1.InlinePosted != 2 {
		t.Fatalf("round 1: rep=%+v err=%v", rep1, err)
	}

	r2 := Round{
		Owner: "acme", Repo: "example", Number: 55, HeadSHA: "sha2",
		Findings:    []payload.Finding{makeLowFP("fp1", 1), makeLowFP("fp2", 2), makeLowFP("fp3", 3), makeLowFP("fp4", 4)},
		Commentable: commentable,
	}
	rep2, err := pub.Publish(context.Background(), r2)
	if err != nil || rep2.InlinePosted != 1 {
		t.Fatalf("round 2: InlinePosted=%d (want 1 to stay at 3 per PR), err=%v", rep2.InlinePosted, err)
	}
	rows, _ := ledger.GetPublishedFindingsForPR("acme", "example", 55)
	lowFPPosted := 0
	for _, row := range rows {
		if row.Kind == db.PublishedKindFinding && row.CommentID != 0 && row.Provenance == payload.ProvenanceCheckedFirstPass {
			lowFPPosted++
		}
	}
	if lowFPPosted != 3 {
		t.Fatalf("total posted LOW first-pass rows = %d, want 3", lowFPPosted)
	}
}

func TestSupportBarRule5_CapOrdering(t *testing.T) {
	commentable := map[string]map[int]bool{
		"a.go": {1: true, 2: true, 3: true, 4: true, 5: true, 6: true},
		"b.go": {1: true, 2: true},
	}
	mk := func(id, sev, prov, file string, line, support int, loweredFrom string) payload.Finding {
		x := f(id, sev, file, line, "issue "+id)
		x.Provenance = prov
		x.Support = support
		if loweredFrom != "" {
			x.Verification = &types.Verification{Gate: "OK", GateApplied: true, GateLoweredFrom: loweredFrom}
		}
		return x
	}

	findings := []payload.Finding{
		mk("med-lowered-sup4", "medium", "agent", "a.go", 1, 4, "CRITICAL"),
		mk("med-fp-sup2-a1", "medium", payload.ProvenanceCheckedFirstPass, "a.go", 1, 2, ""),
		mk("med-ens-sup2-b1", "medium", "agent", "b.go", 1, 2, ""),
		mk("med-ens-sup2-a3", "medium", "agent", "a.go", 3, 2, ""),
		mk("med-ens-sup2-a2", "medium", "agent", "a.go", 2, 2, ""),
		mk("med-ens-sup3-b2", "medium", "agent", "b.go", 2, 3, ""),
		mk("crit-fp-sup1", "critical", payload.ProvenanceCheckedFirstPass, "b.go", 1, 1, ""),
		mk("low-sup3", "low", "agent", "a.go", 5, 3, ""),
	}

	pol := DefaultPolicy()
	pol.SupportBar = true
	pol.InlineCap = 10
	sel := Select(findings, nil, commentable, pol)
	want := []string{
		"crit-fp-sup1",
		"med-ens-sup3-b2",
		"med-ens-sup2-a2",
		"med-ens-sup2-a3",
		"med-ens-sup2-b1",
		"med-fp-sup2-a1",
		"med-lowered-sup4",
		"low-sup3",
	}
	got := ids(sel.Inline)
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("order = %v\nwant  = %v", got, want)
	}
}

func TestSupportBarRule6_CheckedLowFirstPassPostsOnGateOK(t *testing.T) {
	commentable := map[string]map[int]bool{"a.go": {1: true, 2: true, 3: true, 4: true}}
	low := func(id string, line int, provenance, gate string, applied bool) payload.Finding {
		x := f(id, "low", "a.go", line, "low issue "+id)
		x.Provenance = provenance
		x.Support = 1
		x.Verification = &types.Verification{Gate: gate, GateApplied: applied}
		return x
	}
	findings := []payload.Finding{
		low("ok", 1, payload.ProvenanceCheckedFirstPass, "OK", true),
		low("bad", 2, payload.ProvenanceCheckedFirstPass, "BAD", true),
		low("unapplied", 3, payload.ProvenanceCheckedFirstPass, "OK", false),
		low("finder", 4, "agent", "OK", true),
	}
	posted := func(pol Policy) map[string]bool {
		got := map[string]bool{}
		for _, x := range Select(findings, nil, commentable, pol).Inline {
			got[x.ID] = true
		}
		return got
	}

	pol := DefaultPolicy()
	pol.SupportBar = true
	got := posted(pol)
	if !got["ok"] || got["bad"] || got["unapplied"] || got["finder"] {
		t.Fatalf("support bar on: posted %v, want only ok", got)
	}

	pol.SupportBar = false
	if got := posted(pol); len(got) != 0 {
		t.Fatalf("support bar off: posted %v, want none", got)
	}
}
