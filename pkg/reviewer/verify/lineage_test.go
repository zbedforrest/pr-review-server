package verify

import (
	"context"
	"strings"
	"testing"

	"pr-review-server/pkg/reviewer/llm"
	"pr-review-server/pkg/reviewer/types"
)

type captureVerifyCompleter struct {
	reply   string
	lastReq llm.StructuredRequest
}

func (c *captureVerifyCompleter) CompleteStructured(_ context.Context, req llm.StructuredRequest) (string, llm.Call, error) {
	c.lastReq = req
	return c.reply, llm.Call{RequestedModel: req.Model, ServedModel: req.Model}, nil
}

func TestVerifyLineageAndPromptNonLeakage(t *testing.T) {
	contract := &types.FindingContract{
		SchemaVersion:     1,
		FindingKind:       "production_behavior",
		Materiality:       "current_impact",
		CurrentImpact:     "returns 500 on empty input",
		Falsifiability:    "falsifiable",
		Subjects:          []types.FindingSubject{{Kind: "symbol", Path: "app.go", Name: "Handle"}},
		Uncertainty:       "low",
		SeverityRationale: "breaks core handler",
		Headline:          "Handle panics on empty input",
	}
	cond := "call Handle with empty slice"
	obs := "panic index out of range"
	contract.FalsifiableCondition = &cond
	contract.ExpectedObservable = &obs

	plain := []Finding{
		{Key: "F1", Comment: types.LineComment{FilePath: "app.go", LineNumber: 10, Importance: "MEDIUM", CommentBody: "panics on empty input", FindingContract: contract}},
		{Key: "F2", Comment: types.LineComment{FilePath: "app.go", LineNumber: 20, Importance: "MEDIUM", CommentBody: "stale claim"}},
		{Key: "F3", Comment: types.LineComment{FilePath: "app.go", LineNumber: 30, Importance: "MEDIUM", CommentBody: "needs deeper check"}},
	}
	withLineage := []Finding{
		{Key: "F1", Comment: plain[0].Comment},
		{Key: "F2", Comment: plain[1].Comment},
		{Key: "F3", Comment: plain[2].Comment},
	}
	withLineage[0].Comment.LineageID = "ensemble_merge:i1:a1.1"
	withLineage[0].Comment.Parents = []string{"agent:i1:a1.1"}
	withLineage[1].Comment.LineageID = "ensemble_merge:i1:a1.2"
	withLineage[1].Comment.Parents = []string{"agent:i2:a1.1"}
	withLineage[2].Comment.LineageID = "ensemble_merge:i1:a1.3"
	withLineage[2].Comment.Parents = []string{"agent:i1:a1.2"}

	pkt := &Packet{
		Items: []Item{{ID: "P1", Kind: KindHead, Path: "app.go", Start: 10, End: 30, Text: "10| func Handle() {}\n20| return nil"}},
		ByFinding: map[string][]string{
			"F1": {"P1"},
			"F2": {"P1"},
			"F3": {"P1"},
		},
	}

	reply := `{"decisions":[
		{"key":"F1","decision":"revise","cites":["P1"],"reason":"line is 12","refuting_quote":null,"revised":{"line_number":12,"importance":"MEDIUM","headline":"Handle panics on empty input","comment_body":"Handle panics at line 12 on empty input","materiality":"current_impact","current_impact":"returns 500 on empty input","counterfactual_trigger":null,"falsifiability":"falsifiable","falsifiable_condition":"call Handle with empty slice","expected_observable":"panic index out of range","uncertainty":"low","severity_rationale":"breaks core handler"}},
		{"key":"F2","decision":"drop","cites":["P1"],"reason":"guard exists","refuting_quote":{"item":"P1","start_line":20,"end_line":20},"revised":null},
		{"key":"F3","decision":"evidence_unavailable","cites":[],"reason":"need caller","refuting_quote":null,"revised":null}
	]}`

	cp := &captureVerifyCompleter{reply: reply}
	resOff, err := (Verifier{Client: cp, Model: "verify-model"}).Verify(context.Background(), pkt, plain)
	if err != nil {
		t.Fatalf("Verify plain: %v", err)
	}
	cl := &captureVerifyCompleter{reply: reply}
	resOn, err := (Verifier{Client: cl, Model: "verify-model"}).Verify(context.Background(), pkt, withLineage)
	if err != nil {
		t.Fatalf("Verify lineage: %v", err)
	}

	if cp.lastReq.User != cl.lastReq.User || cp.lastReq.System != cl.lastReq.System {
		t.Fatalf("verify prompt changed when lineage was populated")
	}
	if AgentPrompt(pkt, plain, "/base") != AgentPrompt(pkt, withLineage, "/base") {
		t.Fatalf("verify agent prompt changed when lineage was populated")
	}
	for _, forbidden := range []string{"ensemble_merge:i1:a1.1", "agent:i1:a1.1", "lineage_id", "lineage_events"} {
		if strings.Contains(cl.lastReq.User, forbidden) || strings.Contains(AgentPrompt(pkt, withLineage, "/base"), forbidden) {
			t.Errorf("verify prompt leaked %q", forbidden)
		}
	}

	for _, c := range resOff.Comments {
		if c.LineageID != "" || len(c.LineageEvents) != 0 {
			t.Errorf("lineage-off Verify produced lineage: %+v", c)
		}
	}

	if resOn.Comments[0].LineageID != "ensemble_merge:i1:a1.1" || len(resOn.Comments[0].Parents) != 1 || resOn.Comments[0].Parents[0] != "agent:i1:a1.1" {
		t.Errorf("F1 lost lineage/parents after revise: %+v", resOn.Comments[0])
	}
	if len(resOn.Comments[0].LineageEvents) != 1 || resOn.Comments[0].LineageEvents[0].Stage != "verify" || resOn.Comments[0].LineageEvents[0].Action != types.LineageActionRevised {
		t.Errorf("F1 events = %+v", resOn.Comments[0].LineageEvents)
	}
	if len(resOn.Comments[1].LineageEvents) != 1 || resOn.Comments[1].LineageEvents[0].Action != types.LineageActionDropped || resOn.Comments[1].LineageEvents[0].Reason != "verifier_drop" {
		t.Errorf("F2 events = %+v", resOn.Comments[1].LineageEvents)
	}
	f3 := resOn.Comments[2]
	if len(f3.LineageEvents) != 1 || f3.LineageEvents[0].Reason != "evidence_unavailable" {
		t.Errorf("F3 phase 1 events = %+v", f3.LineageEvents)
	}
	worthFalse := false
	f3After, ok := ApplyAgent(f3, AgentDecision{
		Key:          "F3",
		Decision:     "keep",
		Reason:       "true but deliberate",
		WorthPosting: &worthFalse,
		ValueReason:  "PR description states this is intentional",
		ValueKind:    ValueStatedIntent,
		IntentQuote:  "this behavior is intentional for compatibility",
	})
	if !ok {
		t.Fatalf("ApplyAgent returned ok=false")
	}
	if f3After.LineageID != "ensemble_merge:i1:a1.3" || len(f3After.Parents) != 1 || f3After.Parents[0] != "agent:i1:a1.2" {
		t.Errorf("F3 lost lineage/parents after ApplyAgent: %+v", f3After)
	}
	if len(f3After.LineageEvents) != 2 || f3After.LineageEvents[1].Stage != "verify_agent" || f3After.LineageEvents[1].Action != types.LineageActionHeld || f3After.LineageEvents[1].Reason != ValueStatedIntent {
		t.Errorf("F3 phase 2 events = %+v", f3After.LineageEvents)
	}
}
