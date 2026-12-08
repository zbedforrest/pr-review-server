package publisher

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"pr-review-server/db"
	"pr-review-server/pkg/jev"
	"pr-review-server/pkg/reviewer/payload"
	"pr-review-server/pkg/reviewer/reconcile"
)

type fakeDuplicateAsker struct {
	scores map[string]float64
	err    error
	states []string
	asked  [][]string
}

func (f *fakeDuplicateAsker) Ask(_ context.Context, state any, questions map[string]jev.Question) (map[string]jev.Answer, error) {
	b, _ := json.Marshal(state)
	f.states = append(f.states, string(b))
	names := make([]string, 0, len(questions))
	out := map[string]jev.Answer{}
	for name := range questions {
		names = append(names, name)
		out[name] = jev.Answer{Type: "noul", Noul: f.scores[name]}
	}
	f.asked = append(f.asked, names)
	return out, f.err
}

func shadowEarlier() []EarlierComment {
	rows := map[string]*db.PublishedFinding{
		"b.go:2:own":    {CommentID: 11, CommentText: "The retry loop never backs off."},
		"a.go:1:silent": {CommentText: "Never posted, so there is nothing to repeat."},
	}
	external := []reconcile.ExternalFinding{{Source: reconcile.SourceGreptile, CommentID: 22, File: "a.go", Title: "Nil map write", Body: "The handler writes to a nil map on the first request."}}
	return earlierComments(rows, external)
}

func TestDuplicateShadow_ReportsTheBestEarlierCommentAtOrAboveTheBar(t *testing.T) {
	asker := &fakeDuplicateAsker{scores: map[string]float64{"c00": 0.93, "c01": 0.4}}
	inline := []payload.Finding{{ID: "a.go:1:new", File: "a.go", Comment: "First request panics: the map is nil."}}
	got, _ := DuplicateShadow(context.Background(), asker, inline, shadowEarlier())
	if len(got) != 1 || got[0] != (ShadowDuplicate{FindingID: "a.go:1:new", Source: "Greptile", CommentID: 22, Score: 0.93}) {
		t.Fatalf("got %+v", got)
	}
	state := asker.states[0]
	newAt, sameFile, otherFile := strings.Index(state, `"new_comment"`), strings.Index(state, "nil map on the first request"), strings.Index(state, "never backs off")
	if newAt != 1 || sameFile < 0 || otherFile < sameFile || strings.Contains(state, "Never posted") {
		t.Fatalf("the new comment leads, same-file comments come first, unposted rows are left out: %s", state)
	}
}

func TestDuplicateShadow_ReportsNothingBelowTheBarOrOnAFailedRead(t *testing.T) {
	inline := []payload.Finding{{ID: "a.go:1:new", File: "a.go", Comment: "First request panics: the map is nil."}}
	for name, asker := range map[string]*fakeDuplicateAsker{
		"below the bar": {scores: map[string]float64{"c00": 0.84, "c01": 0.1}},
		"failed read":   {scores: map[string]float64{"c00": 0.99}, err: errors.New("unavailable")},
	} {
		if got, _ := DuplicateShadow(context.Background(), asker, inline, shadowEarlier()); len(got) != 0 {
			t.Errorf("%s: got %+v", name, got)
		}
	}
	asker := &fakeDuplicateAsker{}
	if got, _ := DuplicateShadow(context.Background(), asker, inline, nil); len(got) != 0 || len(asker.states) != 0 {
		t.Fatalf("nothing earlier means no call: got %+v calls %d", got, len(asker.states))
	}
}
