package publisher

import (
	"bytes"
	"context"
	"errors"
	"log"
	"strings"
	"testing"

	"pr-review-server/db"
	"pr-review-server/pkg/reviewer/payload"
	"pr-review-server/pkg/reviewer/types"
)

func secondRound(r Round, head string) Round {
	r.HeadSHA, r.RoundNumber = head, 0
	return r
}

func TestThreadResolvedOnGitHubIsSettledInsteadOfListedAsHeld(t *testing.T) {
	gh, ledger := newFakeThreadGitHub(), newFakeLedger()
	publishThreads(t, gh, ledger, withoutCriticalAndOffHunk(ledgerRoundOne()))
	gh.resolveAsUser(threadNode(ledger.get(db.PublishedKindFinding, m1ID).CommentID))

	r2 := secondRound(withM1(withoutCriticalAndOffHunk(ledgerRoundOne()), verified(f(m1ID, "medium", "b.go", 20, "Medium thing."), types.VerifyHold, true)), "sha-2")
	r2.Changes = changed("b.go")
	rep := publishThreads(t, gh, ledger, r2)

	summary := gh.issueEdits[501]
	if strings.Contains(summary, unbackedMarker) || strings.Contains(summary, "Medium thing") {
		t.Fatalf("a thread resolved on GitHub is still listed:\n%s", summary)
	}
	if rep.SettledOnGitHub != 1 || rep.StillOpen != 0 {
		t.Fatalf("report = %+v", rep)
	}
	if row := ledger.get(db.PublishedKindFinding, m1ID); row.State != db.PublishedStateDismissed {
		t.Fatalf("m1 = %+v, want dismissed so the point is not raised again", row)
	}
}

func TestThreadResolvedOnGitHubSettlesAFindingStillReported(t *testing.T) {
	gh, ledger := newFakeThreadGitHub(), newFakeLedger()
	r1 := ledgerRoundOne()
	r1.Author = "alice"
	publishThreads(t, gh, ledger, r1)
	gh.resolveAs(threadNode(ledger.get(db.PublishedKindFinding, c1ID).CommentID), "reviewer")

	rep := publishThreads(t, gh, ledger, secondRound(r1, "sha-2"))

	if summary := gh.issueEdits[501]; strings.Contains(summary, "Critical thing") || !strings.Contains(summary, "Medium thing") {
		t.Fatalf("summary:\n%s", summary)
	}
	if rep.SettledOnGitHub != 1 || rep.StillOpen != 2 || len(gh.resolves) != 0 {
		t.Fatalf("report = %+v resolves=%v", rep, gh.resolves)
	}
}

func TestFixedCountNamesWhatWasFixed(t *testing.T) {
	gh, ledger := newFakeGitHub(), newFakeLedger()
	publishRound(t, gh, ledger, ledgerRoundOne())

	r2 := summaryOnly("sha-2")
	r2.Changes = changed("b.go")
	publishRound(t, gh, ledger, r2)

	summary := gh.issueEdits[501]
	if !strings.Contains(summary, "· 1 fixed") || !strings.Contains(summary, "<details><summary>1 fixed since last review</summary>") {
		t.Fatalf("summary:\n%s", summary)
	}
	fixed := summary[strings.Index(summary, "fixed since last review"):]
	if !strings.Contains(fixed, "Medium thing") || !strings.Contains(fixed, "#discussion_r1002") {
		t.Fatalf("the fixed list does not name the fixed point and its thread:\n%s", fixed)
	}
}

func TestStillOpenCountsOnlyTheListedFindings(t *testing.T) {
	gh, ledger := newFakeGitHub(), newFakeLedger()
	publishRound(t, gh, ledger, ledgerRoundOne())

	r2 := secondRound(withoutCriticalAndOffHunk(ledgerRoundOne()), "sha-2")
	publishRound(t, gh, ledger, r2)

	summary := gh.issueEdits[501]
	main, _, _ := strings.Cut(summary, "<details>")
	listed := strings.Count(main, "\n- ")
	if !strings.Contains(summary, "0 new · 1 still open · 0 fixed") || listed != 1 {
		t.Fatalf("want one listed and one counted, got %d bullets:\n%s", listed, summary)
	}
	if row := ledger.get(db.PublishedKindFinding, c1ID); row.State != db.PublishedStateOpen {
		t.Fatalf("the unlisted finding's row must stay open: %+v", row)
	}
}

func TestRefreshKeepsTheFixedList(t *testing.T) {
	gh, ledger := newFakeGitHub(), newFakeLedger()
	publishRound(t, gh, ledger, ledgerRoundOne())
	r2 := summaryOnly("sha-2")
	r2.Changes = changed("b.go")
	publishRound(t, gh, ledger, r2)
	posted := gh.issueEdits[501]
	gh.existingIssueComments = []IssueComment{{ID: 501, Body: posted}}
	delete(gh.issueEdits, 501)

	p := &Publisher{GH: gh, Ledger: ledger, Policy: testPolicy()}
	refresh := summaryOnly("")
	refresh.RoundNumber, refresh.Previous = 0, nil
	if err := p.RefreshSummary(context.Background(), refresh); err != nil {
		t.Fatal(err)
	}
	if body, edited := gh.issueEdits[501]; edited && !strings.Contains(body, "1 fixed since last review") {
		t.Fatalf("refresh dropped the fixed list:\n%s", body)
	}
	if !strings.Contains(posted, "1 fixed since last review") {
		t.Fatalf("round summary lacks the fixed list:\n%s", posted)
	}
}

func TestThreadPRismResolvedIsNotReadAsAHumanSettlement(t *testing.T) {
	gh, ledger := newFakeThreadGitHub(), newFakeLedger()
	publishThreads(t, gh, ledger, ledgerRoundOne())
	gh.resolved[threadNode(ledger.get(db.PublishedKindFinding, c1ID).CommentID)] = true

	rep := publishThreads(t, gh, ledger, secondRound(ledgerRoundOne(), "sha-3"))
	if rep.SettledOnGitHub != 0 || ledger.get(db.PublishedKindFinding, c1ID).State == db.PublishedStateDismissed {
		t.Fatalf("a thread an app resolved settled a reported finding: %+v", rep)
	}
}

func TestThreadResolvedOnGitHubSettlesEvenWhenTheScopeGuardBlocksFixes(t *testing.T) {
	gh, ledger := newFakeThreadGitHub(), newFakeLedger()
	r1 := ledgerRoundOne()
	r1.Scope = &payload.ReviewScope{MergeBase: "mb-1"}
	publishThreads(t, gh, ledger, r1)
	gh.resolveAs(threadNode(ledger.get(db.PublishedKindFinding, c1ID).CommentID), "reviewer")

	r2 := summaryOnly("sha-2")
	r2.Author = "alice"
	r2.Scope = &payload.ReviewScope{MergeBase: "mb-2"}
	rep := publishThreads(t, gh, ledger, r2)
	if rep.SettledOnGitHub != 1 || ledger.get(db.PublishedKindFinding, c1ID).State != db.PublishedStateDismissed {
		t.Fatalf("report = %+v", rep)
	}
}

func TestFixedListNamesARowWrittenBeforeCommentTextExisted(t *testing.T) {
	gh, ledger := newFakeThreadGitHub(), newFakeLedger()
	publishThreads(t, gh, ledger, ledgerRoundOne())
	ledger.get(db.PublishedKindFinding, m1ID).CommentText = ""

	r2 := summaryOnly("sha-2")
	r2.Changes = changed("b.go")
	r2.PriorComments = map[string]PriorComment{m1ID: {Line: 20, Text: "**[MEDIUM] Medium thing.** More detail."}}
	publishThreads(t, gh, ledger, r2)
	if summary := gh.issueEdits[501]; strings.Contains(summary, "Earlier finding") || !strings.Contains(summary, "Medium thing") {
		t.Fatalf("summary:\n%s", summary)
	}
}

func TestRefreshKeepsAFixedCountItCannotName(t *testing.T) {
	gh, ledger := newFakeGitHub(), newFakeLedger()
	publishRound(t, gh, ledger, ledgerRoundOne())
	r2 := summaryOnly("sha-2")
	r2.Changes = changed("b.go")
	publishRound(t, gh, ledger, r2)
	ledger.get(db.PublishedKindFinding, m1ID).Rounds = 0
	gh.existingIssueComments = []IssueComment{{ID: 501, Body: "stale\n**Since last review:** 0 new · 1 still open · 1 fixed\n"}}
	delete(gh.issueEdits, 501)

	p := &Publisher{GH: gh, Ledger: ledger, Policy: testPolicy()}
	refresh := summaryOnly("")
	refresh.RoundNumber, refresh.Previous = 0, nil
	if err := p.RefreshSummary(context.Background(), refresh); err != nil {
		t.Fatal(err)
	}
	if body := gh.issueEdits[501]; !strings.Contains(body, "· 1 fixed") {
		t.Fatalf("a fix recorded before rows carried their round was dropped:\n%s", body)
	}
}

func TestRetryDoesNotListAFixTheSameAttemptReopened(t *testing.T) {
	gh, ledger := newFakeGitHub(), newFakeLedger()
	publishRound(t, gh, ledger, ledgerRoundOne())
	row := ledger.get(db.PublishedKindFinding, m1ID)
	row.State, row.Rounds = db.PublishedStateFixed, 2

	r2 := secondRound(ledgerRoundOne(), "sha-2")
	r2.Changes = changed("a.go")
	publishRound(t, gh, ledger, r2)
	if summary := gh.issueEdits[501]; strings.Contains(summary, "fixed since last review") && strings.Contains(summary[strings.Index(summary, "fixed since last review"):], "Medium thing") {
		t.Fatalf("a reopened row is listed as fixed:\n%s", summary)
	}
}

func TestPublish_RetryCountsNewFindingFromThisHeadAsNew(t *testing.T) {
	gh, ledger := newFakeGitHub(), newFakeLedger()
	publishRound(t, gh, ledger, ledgerRoundOne())

	n1ID := fid("c.go", 30, "New medium thing.")
	r2 := secondRound(ledgerRoundOne(), "sha-2")
	r2.Changes = changed("b.go")
	r2.Commentable["c.go"] = map[int]bool{30: true}
	r2.Findings = []payload.Finding{
		f("sum", "unknown", "SUMMARY", 0, "Narrative."),
		f(c1ID, "critical", "a.go", 10, "Critical thing."),
		f(n1ID, "medium", "c.go", 30, "New medium thing."),
	}

	gh.editErr = errors.New("temporary 500")
	p := &Publisher{GH: gh, Ledger: ledger, Policy: testPolicy()}
	if _, err := p.Publish(context.Background(), r2); err == nil {
		t.Fatal("expected first attempt to fail on summary edit")
	}

	gh.editErr = nil
	rep := publishRound(t, gh, ledger, r2)
	summary := gh.issueEdits[501]
	main, _, _ := strings.Cut(summary, "<details>")
	listed := strings.Count(main, "\n- ")
	if listed != 2 || !strings.Contains(summary, "**Since last review:** 1 new · 1 still open · 1 fixed") {
		t.Fatalf("retry header wrong (listed=%d):\n%s", listed, summary)
	}
	if !strings.Contains(summary, "<details><summary>1 fixed since last review</summary>") {
		t.Fatalf("retry summary missing fixed list:\n%s", summary)
	}
	if rep.StillOpen != 1 || rep.Fixed != 1 {
		t.Fatalf("report = %+v, want StillOpen=1 Fixed=1", rep)
	}
}

func TestPublish_DuplicateHeldFindingDoesNotZeroStillOpenCount(t *testing.T) {
	gh, ledger := newFakeGitHub(), newFakeLedger()
	publishRound(t, gh, ledger, ledgerRoundOne())

	r2 := secondRound(ledgerRoundOne(), "sha-2")
	r2.Findings = []payload.Finding{
		f("sum", "unknown", "SUMMARY", 0, "Narrative."),
		f(m2ID, "medium", "a.go", 99, "Medium outside hunk."),
		verified(f(m2ID, "medium", "a.go", 99, "Medium outside hunk."), types.VerifyHold, true),
	}

	rep := publishRound(t, gh, ledger, r2)
	summary := gh.issueEdits[501]
	main, _, _ := strings.Cut(summary, "<details>")
	listed := strings.Count(main, "\n- ")
	if listed != 1 || !strings.Contains(summary, "**Since last review:** 0 new · 1 still open · 0 fixed") {
		t.Fatalf("listed = %d, want 1 with 1 still open:\n%s", listed, summary)
	}
	if rep.StillOpen != 1 {
		t.Fatalf("rep.StillOpen = %d, want 1", rep.StillOpen)
	}
}

func TestRefreshSummary_KeepsClampedSeverityStillOpen(t *testing.T) {
	gh, ledger := newFakeGitHub(), newFakeLedger()
	publishRound(t, gh, ledger, ledgerRoundOne())

	r2 := secondRound(ledgerRoundOne(), "sha-2")
	r2.Changes = changed("a.go")
	r2.Findings = []payload.Finding{
		f("sum", "unknown", "SUMMARY", 0, "Narrative."),
		f(m1ID, "low", "b.go", 20, "Medium thing."),
	}
	publishRound(t, gh, ledger, r2)
	posted := gh.issueEdits[501]
	if !strings.Contains(posted, "**Since last review:** 0 new · 1 still open · 2 fixed") {
		t.Fatalf("round 2 summary:\n%s", posted)
	}
	gh.existingIssueComments = []IssueComment{{ID: 501, Body: posted}}
	delete(gh.issueEdits, 501)

	p := &Publisher{GH: gh, Ledger: ledger, Policy: testPolicy()}
	refresh := r2
	refresh.RoundNumber, refresh.HeadSHA, refresh.Previous = 0, "", nil
	if err := p.RefreshSummary(context.Background(), refresh); err != nil {
		t.Fatal(err)
	}
	if body, edited := gh.issueEdits[501]; edited {
		t.Fatalf("refresh changed clamped finding counts:\n%s", body)
	}
}

func TestReconcileSummaryDiff_LogsWarningOnMismatch(t *testing.T) {
	var logs bytes.Buffer
	origOut := log.Writer()
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(origOut) })

	gh, ledger := newFakeGitHub(), newFakeLedger()
	publishRound(t, gh, ledger, ledgerRoundOne())
	r2 := secondRound(ledgerRoundOne(), "sha-2")
	publishRound(t, gh, ledger, r2)
	gh.existingIssueComments = []IssueComment{{ID: 501, Body: gh.issueEdits[501]}}
	delete(gh.issueEdits, 501)

	delete(ledger.rows, m1ID)

	p := &Publisher{GH: gh, Ledger: ledger, Policy: testPolicy()}
	refresh := r2
	refresh.RoundNumber, refresh.Previous = 0, nil
	if err := p.RefreshSummary(context.Background(), refresh); err != nil {
		t.Fatal(err)
	}
	summary := gh.issueEdits[501]
	main, _, _ := strings.Cut(summary, "<details>")
	listed := strings.Count(main, "\n- ")
	if listed != 3 || !strings.Contains(summary, "**Since last review:** 1 new · 2 still open · 0 fixed") {
		t.Fatalf("listed = %d, want 3 matching 1 new + 2 still open:\n%s", listed, summary)
	}
	if !strings.Contains(logs.String(), "[PUBLISH] WARN:") {
		t.Fatalf("expected [PUBLISH] WARN log on count correction, got %q", logs.String())
	}
}

func TestPublish_ForcePushBackToEarlierHeadCountsOpenAsStillOpen(t *testing.T) {
	gh, ledger := newFakeGitHub(), newFakeLedger()
	publishRound(t, gh, ledger, ledgerRoundOne())
	publishRound(t, gh, ledger, secondRound(ledgerRoundOne(), "sha-2"))

	rep := publishRound(t, gh, ledger, secondRound(ledgerRoundOne(), "sha-round-1"))
	summary := gh.issueEdits[501]
	if !strings.Contains(summary, "**Since last review:** 0 new · 3 still open · 0 fixed") {
		t.Fatalf("force-push back to prior head mislabeled open findings as new:\n%s", summary)
	}
	if rep.StillOpen != 3 {
		t.Fatalf("rep.StillOpen = %d, want 3", rep.StillOpen)
	}
}

func TestPublishLegacy_KeepsFoldedStillOpenCountWithoutWarn(t *testing.T) {
	var logs bytes.Buffer
	origOut := log.Writer()
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(origOut) })

	gh, ledger := newFakeGitHub(), newFakeLedger()
	pol := testPolicy()
	pol.LegacyLedger = true
	p := &Publisher{GH: gh, Ledger: ledger, Policy: pol}

	if _, err := p.Publish(context.Background(), ledgerRoundOne()); err != nil {
		t.Fatal(err)
	}

	r2 := secondRound(ledgerRoundOne(), "sha-2")
	r2.Findings = []payload.Finding{
		f("sum", "unknown", "SUMMARY", 0, "Narrative."),
		f(c1ID, "critical", "a.go", 10, "Critical thing."),
		f(m1ID, "low", "b.go", 20, "Medium thing."),
		f(m2ID, "medium", "a.go", 99, "Medium outside hunk."),
	}
	rep, err := p.Publish(context.Background(), r2)
	if err != nil {
		t.Fatal(err)
	}
	summary := gh.issueEdits[501]
	if !strings.Contains(summary, "**Since last review:** 0 new · 3 still open · 0 fixed") {
		t.Fatalf("legacy summary dropped folded still-open finding:\n%s", summary)
	}
	if rep.StillOpen != 3 {
		t.Fatalf("rep.StillOpen = %d, want 3", rep.StillOpen)
	}
	if strings.Contains(logs.String(), "[PUBLISH] WARN:") {
		t.Fatalf("unexpected WARN log for legacy folded finding: %q", logs.String())
	}
}

func TestRefreshSummary_SameHeadRepublishKeepsStillOpenSplit(t *testing.T) {
	gh, ledger := newFakeGitHub(), newFakeLedger()
	pol := testPolicy()
	pol.RepublishSameCommit = true
	p := &Publisher{GH: gh, Ledger: ledger, Policy: pol}

	if _, err := p.Publish(context.Background(), ledgerRoundOne()); err != nil {
		t.Fatal(err)
	}
	r2 := secondRound(ledgerRoundOne(), "sha-round-1")
	if _, err := p.Publish(context.Background(), r2); err != nil {
		t.Fatal(err)
	}
	posted := gh.issueEdits[501]
	if !strings.Contains(posted, "**Since last review:** 0 new · 3 still open · 0 fixed") {
		t.Fatalf("same-head republish summary:\n%s", posted)
	}
	gh.existingIssueComments = []IssueComment{{ID: 501, Body: posted}}
	delete(gh.issueEdits, 501)

	refresh := r2
	refresh.RoundNumber, refresh.HeadSHA, refresh.Previous = 0, "", nil
	if err := p.RefreshSummary(context.Background(), refresh); err != nil {
		t.Fatal(err)
	}
	if body, edited := gh.issueEdits[501]; edited {
		t.Fatalf("refresh flipped same-head republish split:\n%s", body)
	}
}
