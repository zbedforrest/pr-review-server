package ensemble

import (
	"context"
	"strings"
	"testing"

	"pr-review-server/pkg/reviewer/llm"
	"pr-review-server/pkg/reviewer/types"
)

type captureCompleter struct {
	reply   string
	lastReq llm.StructuredRequest
}

func (c *captureCompleter) CompleteStructured(_ context.Context, req llm.StructuredRequest) (string, llm.Call, error) {
	c.lastReq = req
	return c.reply, llm.Call{RequestedModel: req.Model, ServedModel: req.Model}, nil
}

func TestEnsembleLineageAndAuthorPromptNonLeakage(t *testing.T) {
	run1Plain := []types.LineComment{
		{ID: "A-1", FilePath: "api.go", LineNumber: 15, Importance: "MEDIUM", CommentBody: "handler ignores error return"},
		{ID: "A-2", FilePath: "db.go", LineNumber: 40, Importance: "CRITICAL", CommentBody: "unclosed transaction leaks connection"},
	}
	run2Plain := []types.LineComment{
		{ID: "A-1", FilePath: "api.go", LineNumber: 16, Importance: "MEDIUM", CommentBody: "handler discards error from write"},
		{ID: "A-2", FilePath: "cache.go", LineNumber: 8, Importance: "LOW", CommentBody: "uncited orphan finding"},
	}
	run1Lin := append([]types.LineComment(nil), run1Plain...)
	run1Lin[0].LineageID = "agent:i1:a1.1"
	run1Lin[1].LineageID = "agent:i1:a1.2"
	run2Lin := append([]types.LineComment(nil), run2Plain...)
	run2Lin[0].LineageID = "agent:i2:a1.1"
	run2Lin[1].LineageID = "agent:i2:a1.2"

	reply := `{"findings":[{"key":"M1","sources":["S1","S2"],"file_path":"api.go","line_number":15,"importance":"CRITICAL","comment_body":"handler ignores error return from write"},{"key":"M2","sources":["S4"],"file_path":"db.go","line_number":40,"importance":"CRITICAL","comment_body":"unclosed transaction leaks connection"}],"summary":{"verdict":"request_changes","upshot":"two issues","priority":["M1","M2"]}}`

	cPlain := &captureCompleter{reply: reply}
	resOff := Merge(context.Background(), [][]types.LineComment{run1Plain, run2Plain}, &LLMAuthor{Client: cPlain, Model: "test-model"}, Options{MinSupportCritical: 2})

	cLin := &captureCompleter{reply: reply}
	resOn := Merge(context.Background(), [][]types.LineComment{run1Lin, run2Lin}, &LLMAuthor{Client: cLin, Model: "test-model"}, Options{
		MinSupportCritical: 2,
		RecordLineage:      true,
		MergeAttempt:       2,
	})

	if cPlain.lastReq.System != cLin.lastReq.System || cPlain.lastReq.User != cLin.lastReq.User {
		t.Fatalf("merge author prompt changed when lineage was populated")
	}
	for _, forbidden := range []string{"agent:i1:a1.1", "agent:i2:a1.1", "lineage_id", "parents"} {
		if strings.Contains(cLin.lastReq.User, forbidden) {
			t.Errorf("merge author prompt leaked %q", forbidden)
		}
	}

	for _, f := range resOff.Findings {
		if f.LineageID != "" || len(f.Parents) != 0 || len(f.LineageEvents) != 0 {
			t.Errorf("RecordLineage=false produced lineage on %+v", f)
		}
	}

	if len(resOn.Findings) != 3 {
		t.Fatalf("len(Findings)=%d, want 3 (2 authored + 1 reinserted)", len(resOn.Findings))
	}

	f0 := resOn.Findings[0]
	if f0.LineageID != "ensemble_merge:i1:a2.1" {
		t.Errorf("f0 LineageID = %q, want ensemble_merge:i1:a2.1", f0.LineageID)
	}
	if len(f0.Parents) != 2 || f0.Parents[0] != "agent:i1:a1.1" || f0.Parents[1] != "agent:i2:a1.1" {
		t.Errorf("f0 Parents = %v, want [agent:i1:a1.1 agent:i2:a1.1]", f0.Parents)
	}
	if len(f0.LineageEvents) != 2 || f0.LineageEvents[0].Action != types.LineageActionClustered || f0.LineageEvents[1].Action != types.LineageActionDemoted || f0.LineageEvents[1].Reason != "severity_capped" {
		t.Errorf("f0 LineageEvents = %+v", f0.LineageEvents)
	}

	f1 := resOn.Findings[1]
	if f1.LineageID != "ensemble_merge:i1:a2.2" || len(f1.Parents) != 1 || f1.Parents[0] != "agent:i1:a1.2" {
		t.Errorf("f1 lineage/parents = %q / %v", f1.LineageID, f1.Parents)
	}
	if len(f1.LineageEvents) != 2 || f1.LineageEvents[1].Action != types.LineageActionDemoted || f1.LineageEvents[1].Reason != "min_support_critical" {
		t.Errorf("f1 LineageEvents = %+v", f1.LineageEvents)
	}

	f2 := resOn.Findings[2]
	if f2.LineageID != "ensemble_merge:i1:a2.3" || len(f2.Parents) != 1 || f2.Parents[0] != "agent:i2:a1.2" {
		t.Errorf("f2 lineage/parents = %q / %v", f2.LineageID, f2.Parents)
	}
	if len(f2.LineageEvents) != 1 || f2.LineageEvents[0].Action != types.LineageActionKept || f2.LineageEvents[0].Reason != "reinserted" {
		t.Errorf("f2 LineageEvents = %+v", f2.LineageEvents)
	}
}
