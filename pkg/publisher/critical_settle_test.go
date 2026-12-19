package publisher

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"pr-review-server/db"
	"pr-review-server/pkg/reviewer/payload"
)

func TestCriticalResolvedOnGitHubByThePRAuthorStaysOpenAndCounted(t *testing.T) {
	for name, resolver := range map[string]string{"author": "Alice", "unnamed resolver": ""} {
		gh, ledger := newFakeThreadGitHub(), newFakeLedger()
		r1 := ledgerRoundOne()
		r1.Author = "alice"
		publishThreads(t, gh, ledger, r1)
		gh.resolveAs(threadNode(ledger.get(db.PublishedKindFinding, c1ID).CommentID), resolver)

		rep := publishThreads(t, gh, ledger, secondRound(r1, "sha-2"))

		summary := gh.issueEdits[501]
		if !strings.Contains(summary, "**"+authorDisputedMarker+"** Critical thing") {
			t.Errorf("%s: the critical must stay listed and marked disputed:\n%s", name, summary)
		}
		if rep.SettledOnGitHub != 0 || rep.StillOpen != 3 {
			t.Errorf("%s: report = %+v", name, rep)
		}
		if row := ledger.get(db.PublishedKindFinding, c1ID); row.State != db.PublishedStateOpen {
			t.Errorf("%s: c1 = %+v, want open", name, row)
		}
	}
}

func TestCriticalResolvedOnGitHubByThePRAuthorStaysOpenWhenAbsentOrGuarded(t *testing.T) {
	gh, ledger := newFakeThreadGitHub(), newFakeLedger()
	r1 := ledgerRoundOne()
	r1.Author = "alice"
	r1.Scope = &payload.ReviewScope{MergeBase: "mb-1"}
	publishThreads(t, gh, ledger, r1)
	gh.resolveAs(threadNode(ledger.get(db.PublishedKindFinding, c1ID).CommentID), "alice")

	r2 := summaryOnly("sha-2")
	r2.Author = "alice"
	r2.Scope = &payload.ReviewScope{MergeBase: "mb-2"}
	rep := publishThreads(t, gh, ledger, r2)
	if rep.SettledOnGitHub != 0 || ledger.get(db.PublishedKindFinding, c1ID).State != db.PublishedStateOpen {
		t.Fatalf("guarded: report = %+v", rep)
	}

	r3 := summaryOnly("sha-3")
	r3.Author = "alice"
	r3.Scope = &payload.ReviewScope{MergeBase: "mb-2"}
	rep = publishThreads(t, gh, ledger, r3)
	if rep.SettledOnGitHub != 0 || ledger.get(db.PublishedKindFinding, c1ID).State != db.PublishedStateOpen {
		t.Fatalf("absent: report = %+v", rep)
	}
}

func TestNonCriticalResolvedOnGitHubByThePRAuthorStillSettles(t *testing.T) {
	gh, ledger := newFakeThreadGitHub(), newFakeLedger()
	r1 := ledgerRoundOne()
	r1.Author = "alice"
	publishThreads(t, gh, ledger, r1)
	gh.resolveAs(threadNode(ledger.get(db.PublishedKindFinding, m1ID).CommentID), "alice")

	rep := publishThreads(t, gh, ledger, secondRound(r1, "sha-2"))
	if rep.SettledOnGitHub != 1 || ledger.get(db.PublishedKindFinding, m1ID).State != db.PublishedStateDismissed {
		t.Fatalf("report = %+v", rep)
	}
	if strings.Contains(gh.issueEdits[501], authorDisputedMarker) {
		t.Fatalf("nothing is disputed:\n%s", gh.issueEdits[501])
	}
}

func TestReplyReactor_ConcedeOrWithdrawOnACriticalKeepsItOpenAndUnresolved(t *testing.T) {
	for _, decision := range []string{DecisionConcede, DecisionWithdraw} {
		r, gh, ledger := respondFixture(ReplyModeRespond, func(_ context.Context, _ ReplyRequest) (ReplyDecision, error) {
			return ReplyDecision{Decision: decision, Reply: "You're right, the caller guards it. Withdrawn."}, nil
		})
		r.ResolveThreads = true
		ledger.findings = []db.PublishedFinding{{Fingerprint: "a.go:1:abc", Severity: "critical", State: db.PublishedStateOpen}}
		dismissed := 0
		r.OnDismissed = func(context.Context, string, string, int) { dismissed++ }
		rep, err := r.Run(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if len(gh.posted) != 1 || !strings.HasPrefix(gh.posted[0], "The caller guards it") || rep.Responded != 1 || ledger.rows[0].Outcome != "posted" {
			t.Errorf("%s: the reply still goes out: posted=%q rep=%+v", decision, gh.posted, rep)
		}
		if ledger.states["a.go:1:abc"] != "" || len(gh.resolved) != 0 || dismissed != 0 {
			t.Errorf("%s: states=%v resolved=%v dismissed=%d", decision, ledger.states, gh.resolved, dismissed)
		}
	}
}

func TestReplyReactor_ConcedeOnANonCriticalStillDismisses(t *testing.T) {
	r, gh, ledger := respondFixture(ReplyModeRespond, func(_ context.Context, _ ReplyRequest) (ReplyDecision, error) {
		return ReplyDecision{Decision: DecisionConcede, Reply: "You're right, the caller guards it. Withdrawn."}, nil
	})
	r.ResolveThreads = true
	ledger.findings = []db.PublishedFinding{{Fingerprint: "a.go:1:abc", Severity: "medium", State: db.PublishedStateOpen}}
	if _, err := r.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if ledger.states["a.go:1:abc"] != db.PublishedStateDismissed || fmt.Sprint(gh.resolved) != "[T100]" {
		t.Fatalf("states=%v resolved=%v", ledger.states, gh.resolved)
	}
}

func TestPublishMarksACriticalTheReplyModelConcededAsDisputed(t *testing.T) {
	gh, ledger := newFakeGitHub(), newFakeLedger()
	first := publishRound(t, gh, ledger, roundOne())
	dl := disputeLedger{fakeLedger: ledger, replies: []db.PublishedReply{
		{Fingerprint: "c1", Class: string(ReplyPushback), Decision: DecisionConcede, Outcome: "posted"},
		{Fingerprint: "m1", Class: string(ReplyPushback), Decision: DecisionConcede, Outcome: "posted"},
	}}

	r2 := roundOne()
	r2.HeadSHA, r2.RoundNumber = "sha-round-2", 0
	p := &Publisher{GH: gh, Ledger: dl, Policy: testPolicy()}
	rep, err := p.Publish(context.Background(), r2)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Confidence != first.Confidence {
		t.Errorf("Confidence = %d, want %d", rep.Confidence, first.Confidence)
	}
	edited := gh.issueEdits[501]
	if !strings.Contains(edited, "**"+authorDisputedMarker+"** Critical thing") || strings.Count(edited, authorDisputedMarker) != 1 {
		t.Errorf("only the conceded critical is marked:\n%s", edited)
	}
}

func TestReplyReactor_AConcededFixClaimOrAHoldOnACriticalKeepsItOpenAndUnresolved(t *testing.T) {
	for _, decision := range []string{DecisionConcede, DecisionHold} {
		r, gh, ledger := respondFixture(ReplyModeRespond, func(_ context.Context, _ ReplyRequest) (ReplyDecision, error) {
			return ReplyDecision{Decision: decision, Reply: "Checked a.go:12, handleSetupClose returns early there.", Cited: holdCite}, nil
		})
		r.ResolveThreads = true
		gh.threads["acme/example#7"][1].Body = "fixed in 519f006"
		ledger.findings = []db.PublishedFinding{{Fingerprint: "a.go:1:abc", Severity: "critical", State: db.PublishedStateOpen}}
		rep, err := r.Run(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if rep.Responded != 1 || len(gh.posted) != 1 {
			t.Errorf("%s: the reply still goes out: posted=%q rep=%+v", decision, gh.posted, rep)
		}
		if ledger.states["a.go:1:abc"] != "" || len(gh.resolved) != 0 {
			t.Errorf("%s: states=%v resolved=%v", decision, ledger.states, gh.resolved)
		}
	}
}

func TestReplyReactor_AConcededFixClaimOrAHoldOnANonCriticalStillSettles(t *testing.T) {
	for decision, want := range map[string]string{DecisionConcede: db.PublishedStateFixed, DecisionHold: db.PublishedStateContested} {
		r, gh, ledger := respondFixture(ReplyModeRespond, func(_ context.Context, _ ReplyRequest) (ReplyDecision, error) {
			return ReplyDecision{Decision: decision, Reply: "Checked a.go:12, handleSetupClose returns early there.", Cited: holdCite}, nil
		})
		r.ResolveThreads = true
		gh.threads["acme/example#7"][1].Body = "fixed in 519f006"
		ledger.findings = []db.PublishedFinding{{Fingerprint: "a.go:1:abc", Severity: "medium", State: db.PublishedStateOpen}}
		if _, err := r.Run(context.Background()); err != nil {
			t.Fatal(err)
		}
		if ledger.states["a.go:1:abc"] != want {
			t.Errorf("%s: states=%v", decision, ledger.states)
		}
	}
}
