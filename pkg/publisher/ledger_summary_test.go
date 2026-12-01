package publisher

import (
	"context"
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
	publishThreads(t, gh, ledger, ledgerRoundOne())
	gh.resolveAsUser(threadNode(ledger.get(db.PublishedKindFinding, c1ID).CommentID))

	rep := publishThreads(t, gh, ledger, secondRound(ledgerRoundOne(), "sha-2"))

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
	gh.resolveAsUser(threadNode(ledger.get(db.PublishedKindFinding, c1ID).CommentID))

	r2 := summaryOnly("sha-2")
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
