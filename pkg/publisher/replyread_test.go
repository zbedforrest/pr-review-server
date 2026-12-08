package publisher

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"pr-review-server/db"
	"pr-review-server/pkg/jev"
)

type fakeReplyReader struct {
	stands  bool
	err     error
	calls   int
	finding string
	reply   string
}

func (f *fakeReplyReader) StandsByBehavior(_ context.Context, finding, reply string) (bool, error) {
	f.calls++
	f.finding, f.reply = finding, reply
	return f.stands, f.err
}

const proseStand = "We only ever call this from the startup path, so a nil map here cannot happen in practice and we are keeping it."

func readerFixture(t *testing.T, reader *fakeReplyReader) (*ReplyReactor, *fakeReplyGH, *fakeReplyLedger, *int) {
	t.Helper()
	r, gh, ledger, runs := verdictFixture(ReplyModeRespond, t)
	gh.threads["acme/example#7"][1].Body = proseStand
	if ClassifyReply(proseStand) != ReplyPushback {
		t.Fatalf("the fixture reply must be one the scan's rules leave as pushback")
	}
	r.Reader = reader
	return r, gh, ledger, runs
}

func TestReplyReactor_AReplyTheReaderSaysStandsByTheBehaviorIsSettledAsAVerdict(t *testing.T) {
	reader := &fakeReplyReader{stands: true}
	r, gh, ledger, runs := readerFixture(t, reader)
	rep, err := r.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if *runs != 0 || len(gh.posted) != 0 || fmt.Sprint(gh.reactions) != "[101]" || ledger.states["a.go:1:abc"] != db.PublishedStateDismissed {
		t.Fatalf("thumbs-up, dismissal and no text: runs=%d posted=%q reactions=%v states=%v", *runs, gh.posted, gh.reactions, ledger.states)
	}
	if row := ledger.rows[0]; row.Class != string(ReplyVerdict) || row.Outcome != OutcomeSettledVerdict || len(rep.Verdicts) != 1 {
		t.Fatalf("row=%+v rep=%+v", row, rep)
	}
	if reader.reply != proseStand || reader.finding == "" || strings.Contains(reader.finding, "<!--") {
		t.Fatalf("the reader sees the reply and the finding without markers: %+v", reader)
	}
	gh.reactions = nil
	if _, err := r.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if reader.calls != 1 || len(gh.reactions) != 0 || *runs != 0 {
		t.Fatalf("a settled reply is not read again: calls=%d reactions=%v runs=%d", reader.calls, gh.reactions, *runs)
	}
}

func TestReplyReactor_AReplyTheReaderDoesNotSettleGoesToTheModel(t *testing.T) {
	for name, reader := range map[string]*fakeReplyReader{
		"not a stand":   {},
		"reader failed": {stands: true, err: errors.New("unavailable")},
	} {
		r, gh, ledger, runs := readerFixture(t, reader)
		if _, err := r.Run(context.Background()); err != nil {
			t.Fatal(err)
		}
		if reader.calls != 1 || *runs != 1 || len(gh.posted) != 1 || ledger.rows[0].Class != string(ReplyPushback) || ledger.states["a.go:1:abc"] == db.PublishedStateDismissed {
			t.Fatalf("%s: calls=%d runs=%d posted=%d row=%+v", name, reader.calls, *runs, len(gh.posted), ledger.rows[0])
		}
	}
}

func TestReplyReactor_TheReaderIsNotAskedWhenVerdictsAreOffOrTheReplyDefers(t *testing.T) {
	reader := &fakeReplyReader{stands: true}
	r, _, _, _ := readerFixture(t, reader)
	r.NoVerdicts = true
	if _, err := r.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if reader.calls != 0 {
		t.Fatalf("verdict fast path off: calls=%d", reader.calls)
	}
	reader = &fakeReplyReader{stands: true}
	r, gh, _, _ := readerFixture(t, reader)
	gh.threads["acme/example#7"][1].Body = "This is a known limit of the startup path and I will handle it in a follow-up PR next sprint."
	if !Deferred(gh.threads["acme/example#7"][1].Body) {
		t.Fatal("the fixture reply must read as a deferral")
	}
	if _, err := r.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if reader.calls != 0 {
		t.Fatalf("a deferral is never settled as a verdict: calls=%d", reader.calls)
	}
}

func TestJevReplyReader_SettlesOnlyAConfidentStandWithNoFixReport(t *testing.T) {
	for _, tc := range []struct {
		name       string
		choice     string
		confidence float64
		fix        float64
		want       bool
	}{
		{"confident stand", "stands_by_behavior", 0.93, 0.03, true},
		{"unsure stand", "stands_by_behavior", 0.7, 0.03, false},
		{"stand that also reports a fix", "stands_by_behavior", 0.93, 0.4, false},
		{"dispute", "disputes_finding", 0.95, 0.02, false},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{"answers": map[string]any{
				"kind":        map[string]any{"type": "choice", "choice": tc.choice, "confidence": tc.confidence},
				"reports_fix": map[string]any{"type": "noul", "noul": tc.fix},
			}})
		}))
		got, err := JevReplyReader{Client: jev.New(jev.Config{APIKey: "fixture", Endpoint: srv.URL})}.StandsByBehavior(context.Background(), "finding", "reply")
		srv.Close()
		if err != nil || got != tc.want {
			t.Errorf("%s: got %v err %v", tc.name, got, err)
		}
	}
}
