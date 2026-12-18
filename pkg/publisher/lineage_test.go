package publisher

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"pr-review-server/db"
	"pr-review-server/pkg/jev"
	"pr-review-server/pkg/reviewer/payload"
	"pr-review-server/pkg/reviewer/types"
)

func validPublisherContract() *types.FindingContract {
	cond := "call handler with empty body"
	obs := "returns 500 error"
	return &types.FindingContract{
		SchemaVersion:        1,
		FindingKind:          "production_behavior",
		Materiality:          "current_impact",
		CurrentImpact:        "returns 500 error",
		Falsifiability:       "falsifiable",
		FalsifiableCondition: &cond,
		ExpectedObservable:   &obs,
		Subjects:             []types.FindingSubject{{Kind: "symbol", Path: "app.go", Name: "Serve"}},
		Uncertainty:          "low",
		SeverityRationale:    "user-visible failure",
		Headline:             "Serve fails on empty body",
	}
}

func makePublisherLineageFinding(contract *types.FindingContract, id, lineageID string, line int, sev string, v *types.Verification) payload.Finding {
	return payload.Finding{
		ID:                    id,
		LineageID:             lineageID,
		File:                  "app.go",
		Line:                  line,
		Severity:              sev,
		Comment:               "defect at line",
		State:                 "confirmed",
		Active:                true,
		FindingContract:       contract,
		FindingContractStatus: "valid",
		Verification:          v,
	}
}

type failingCreateReviewGH struct {
	fakeGitHub
	err error
}

func (f *failingCreateReviewGH) CreateReview(_ context.Context, _, _ string, _ int, _, _ string, _ []ReviewCommentInput) (int64, []int64, error) {
	return 0, nil, f.err
}

type captureDuplicateAsker struct {
	states [][]byte
}

func (c *captureDuplicateAsker) Ask(_ context.Context, state any, _ map[string]jev.Question) (map[string]jev.Answer, error) {
	b, err := json.Marshal(state)
	if err != nil {
		return nil, err
	}
	c.states = append(c.states, b)
	return map[string]jev.Answer{}, nil
}

func TestPublisherSelectionDecisionsAndLedgerLineage(t *testing.T) {
	contract := validPublisherContract()
	commentable := map[string]map[int]bool{
		"app.go": {10: true, 20: true, 30: true, 40: true},
	}

	pol := DefaultPolicy()
	pol.InlineCap = 1
	selOff := Select([]payload.Finding{
		makePublisherLineageFinding(contract, "f1", "", 10, "critical", nil),
		makePublisherLineageFinding(contract, "f2", "", 20, "medium", nil),
	}, nil, commentable, pol)
	if len(selOff.Inline) != 1 || len(selOff.Inline[0].LineageEvents) != 0 {
		t.Fatalf("Select without LineageID must not append events: %+v", selOff.Inline)
	}
	selOn := Select([]payload.Finding{
		makePublisherLineageFinding(contract, "f1", "ensemble_merge:i1:a1.1", 10, "critical", nil),
		makePublisherLineageFinding(contract, "f2", "ensemble_merge:i1:a1.2", 20, "medium", nil),
		makePublisherLineageFinding(contract, "f3", "ensemble_merge:i1:a1.3", 99, "medium", nil),
	}, nil, commentable, pol)
	if len(selOn.Inline) != 1 || len(selOn.Inline[0].LineageEvents) != 0 {
		t.Fatalf("Select must not append posted events at selection time: %+v", selOn.Inline)
	}
	if len(selOn.Annotations) != 2 {
		t.Fatalf("len(Annotations)=%d, want 2", len(selOn.Annotations))
	}
	for _, ann := range selOn.Annotations {
		if len(ann.LineageEvents) != 0 {
			t.Fatalf("Select must not append publisher events to annotations: %+v", ann.LineageEvents)
		}
	}
	if selOn.AnnotationReason("f2") != "over_inline_cap" || selOn.AnnotationReason("f3") != "line_not_in_diff" {
		t.Fatalf("annotation reasons f2=%q f3=%q", selOn.AnnotationReason("f2"), selOn.AnnotationReason("f3"))
	}

	failDB, err := db.NewGormSQLite(":memory:")
	if err != nil {
		t.Fatalf("NewGormSQLite fail: %v", err)
	}
	defer failDB.Close()
	failPub := &Publisher{GH: &failingCreateReviewGH{err: errors.New("github 500")}, Ledger: failDB, Policy: pol}
	failRound := Round{
		Owner:       "acme",
		Repo:        "example",
		Number:      6,
		HeadSHA:     "aaa1234567890",
		RunID:       "run-acme-fail",
		Commentable: commentable,
		Findings:    []payload.Finding{makePublisherLineageFinding(contract, "fp-fail", "ensemble_merge:i1:a1.1", 10, "critical", nil)},
	}
	failRep, failErr := failPub.Publish(context.Background(), failRound)
	if failErr == nil {
		t.Fatalf("expected error from CreateReview failure")
	}
	if failRep.Decisions != nil {
		t.Fatalf("expected nil Decisions when postInline fails, got %+v", failRep.Decisions)
	}
	if len(failRound.Findings[0].LineageEvents) != 0 {
		t.Fatalf("failed post must not record posted event: %+v", failRound.Findings[0].LineageEvents)
	}

	database, err := db.NewGormSQLite(":memory:")
	if err != nil {
		t.Fatalf("NewGormSQLite: %v", err)
	}
	defer database.Close()

	gh := &fakeGitHub{nextCommentID: 100}
	pub := &Publisher{GH: gh, Ledger: database, Policy: pol}
	round := Round{
		Owner:       "acme",
		Repo:        "example",
		Number:      7,
		HeadSHA:     "abc1234567890",
		RunID:       "run-acme-1",
		Commentable: commentable,
		Findings: []payload.Finding{
			makePublisherLineageFinding(contract, "fp-posted", "ensemble_merge:i1:a1.1", 10, "critical", nil),
			makePublisherLineageFinding(contract, "fp-capped", "ensemble_merge:i1:a1.2", 20, "medium", nil),
			makePublisherLineageFinding(contract, "fp-gated", "ensemble_merge:i1:a1.3", 30, "medium", &types.Verification{
				Status: types.VerifyKeep, Applied: true, Gate: "BAD", GateCategory: "speculative", GateApplied: true,
			}),
			makePublisherLineageFinding(contract, "fp-dropped", "ensemble_merge:i1:a1.4", 40, "medium", &types.Verification{
				Status: types.VerifyDrop, Applied: true,
			}),
		},
	}

	rep, err := pub.Publish(context.Background(), round)
	if err != nil {
		t.Fatalf("Publish: %v", err)
	}
	if rep.Decisions == nil || len(rep.Decisions.ByLineage) != 4 {
		t.Fatalf("Decisions.ByLineage = %+v, want 4 entries", rep.Decisions)
	}
	if d := rep.Decisions.ByLineage["ensemble_merge:i1:a1.1"]; d.Action != types.LineageActionPosted || d.Reason != "inline" || d.CommentID == 0 {
		t.Errorf("posted decision = %+v", d)
	}
	if d := rep.Decisions.ByLineage["ensemble_merge:i1:a1.2"]; d.Action != types.LineageActionNotPosted || d.Reason != "over_inline_cap" {
		t.Errorf("capped decision = %+v", d)
	}
	if d := rep.Decisions.ByLineage["ensemble_merge:i1:a1.3"]; d.Action != types.LineageActionHeld || d.Reason != HoldQualityGate {
		t.Errorf("gated decision = %+v", d)
	}
	if d := rep.Decisions.ByLineage["ensemble_merge:i1:a1.4"]; d.Action != types.LineageActionDropped || d.Reason != HoldVerifierDrop {
		t.Errorf("dropped decision = %+v", d)
	}

	rows, err := database.GetPublishedFindingsForPR("acme", "example", 7)
	if err != nil {
		t.Fatalf("GetPublishedFindingsForPR: %v", err)
	}
	byFP := map[string]db.PublishedFinding{}
	for _, r := range rows {
		byFP[r.Fingerprint] = r
	}
	if r := byFP["fp-posted"]; r.RunID != "run-acme-1" || r.LineageID != "ensemble_merge:i1:a1.1" {
		t.Errorf("published_findings posted row run_id=%q lineage_id=%q", r.RunID, r.LineageID)
	}
	if r := byFP["fp-capped"]; r.RunID != "run-acme-1" || r.LineageID != "ensemble_merge:i1:a1.2" {
		t.Errorf("published_findings annotation row run_id=%q lineage_id=%q", r.RunID, r.LineageID)
	}

	databaseOff, err := db.NewGormSQLite(":memory:")
	if err != nil {
		t.Fatalf("NewGormSQLite off: %v", err)
	}
	defer databaseOff.Close()
	pubOff := &Publisher{GH: &fakeGitHub{nextCommentID: 200}, Ledger: databaseOff, Policy: pol}
	repOff, err := pubOff.Publish(context.Background(), Round{
		Owner:       "acme",
		Repo:        "example",
		Number:      8,
		HeadSHA:     "def1234567890",
		Commentable: commentable,
		Findings:    []payload.Finding{makePublisherLineageFinding(contract, "fp-off", "", 10, "critical", nil)},
	})
	if err != nil {
		t.Fatalf("Publish off: %v", err)
	}
	if repOff.Decisions == nil || repOff.Decisions.ByLineage != nil {
		t.Errorf("expected nil ByLineage when no lineage IDs are set, got %+v", repOff.Decisions)
	}
	offRows, err := databaseOff.GetPublishedFindingsForPR("acme", "example", 8)
	if err != nil {
		t.Fatalf("GetPublishedFindingsForPR off: %v", err)
	}
	for _, r := range offRows {
		if r.RunID != "" || r.LineageID != "" {
			t.Errorf("off row must have empty run_id/lineage_id, got %+v", r)
		}
	}
}

func TestPublisherLegacyLedgerLineage(t *testing.T) {
	contract := validPublisherContract()
	commentable := map[string]map[int]bool{
		"app.go": {10: true, 20: true},
	}

	pol := DefaultPolicy()
	pol.LegacyLedger = true
	pol.InlineCap = 1

	database, err := db.NewGormSQLite(":memory:")
	if err != nil {
		t.Fatalf("NewGormSQLite: %v", err)
	}
	defer database.Close()

	pub := &Publisher{GH: &fakeGitHub{nextCommentID: 300}, Ledger: database, Policy: pol}
	findings := []payload.Finding{
		makePublisherLineageFinding(contract, "fp-inline", "ensemble_merge:i1:a1.1", 10, "critical", nil),
		makePublisherLineageFinding(contract, "fp-ann", "ensemble_merge:i1:a1.2", 20, "medium", nil),
	}
	rep, err := pub.Publish(context.Background(), Round{
		Owner:       "acme",
		Repo:        "example",
		Number:      9,
		HeadSHA:     "1112223334445",
		RunID:       "run-acme-legacy",
		Commentable: commentable,
		Findings:    findings,
	})
	if err != nil {
		t.Fatalf("legacy Publish: %v", err)
	}
	if rep.Decisions != nil {
		t.Fatalf("legacy Publish must leave Decisions nil, got %+v", rep.Decisions)
	}
	if rep.InlinePosted != 1 || rep.Annotations != 1 {
		t.Fatalf("legacy Publish counts inline=%d ann=%d, want 1 and 1", rep.InlinePosted, rep.Annotations)
	}
	for _, f := range findings {
		if len(f.LineageEvents) != 0 {
			t.Errorf("legacy Publish must not emit publisher lineage events: %+v", f.LineageEvents)
		}
	}

	rows, err := database.GetPublishedFindingsForPR("acme", "example", 9)
	if err != nil {
		t.Fatalf("GetPublishedFindingsForPR: %v", err)
	}
	byFP := map[string]db.PublishedFinding{}
	for _, r := range rows {
		byFP[r.Fingerprint] = r
	}
	if r := byFP["fp-inline"]; r.Kind != db.PublishedKindFinding || r.RunID != "run-acme-legacy" || r.LineageID != "ensemble_merge:i1:a1.1" {
		t.Errorf("legacy inline row = %+v", r)
	}
	if r := byFP["fp-ann"]; r.Kind != db.PublishedKindAnnotation || r.RunID != "run-acme-legacy" || r.LineageID != "ensemble_merge:i1:a1.2" {
		t.Errorf("legacy annotation row = %+v", r)
	}
}

func TestDuplicateShadowPromptExcludesLineage(t *testing.T) {
	earlier := []EarlierComment{{Source: "PRism", CommentID: 42, File: "app.go", Text: "nil pointer in handler"}}
	plain := []payload.Finding{{ID: "f1", File: "app.go", Line: 10, Severity: "critical", Comment: "handler dereferences nil"}}
	withLineage := []payload.Finding{{
		ID:            "f1",
		File:          "app.go",
		Line:          10,
		Severity:      "critical",
		Comment:       "handler dereferences nil",
		LineageID:     "ensemble_merge:i1:a1.1",
		Parents:       []string{"agent:i1:a1.1"},
		LineageEvents: []types.LineageEvent{{Stage: "verify", Action: types.LineageActionKept}},
	}}

	askPlain := &captureDuplicateAsker{}
	DuplicateShadow(context.Background(), askPlain, plain, earlier)
	askLineage := &captureDuplicateAsker{}
	DuplicateShadow(context.Background(), askLineage, withLineage, earlier)

	if len(askPlain.states) != 1 || len(askLineage.states) != 1 {
		t.Fatalf("unexpected ask counts plain=%d lineage=%d", len(askPlain.states), len(askLineage.states))
	}
	if !bytes.Equal(askPlain.states[0], askLineage.states[0]) {
		t.Fatalf("DuplicateShadow state changed with lineage:\nplain:   %s\nlineage: %s", askPlain.states[0], askLineage.states[0])
	}
	for _, forbidden := range []string{"lineage_id", "parents", "lineage_events", "ensemble_merge:i1:a1.1", "agent:i1:a1.1"} {
		if strings.Contains(string(askLineage.states[0]), forbidden) {
			t.Errorf("DuplicateShadow state leaked %q", forbidden)
		}
	}
}
