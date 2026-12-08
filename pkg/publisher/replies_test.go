package publisher

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"pr-review-server/db"
	"pr-review-server/pkg/publisher/replytext"
)

func TestClassifyReply(t *testing.T) {
	cases := map[string]ReplyClass{
		"Fixed":  ReplyResolution,
		"fixed.": ReplyResolution,
		"Done":   ReplyResolution,
		"Addressed in 9de3bed. The 15 s fast-abort stays for obvious misconfig.": ReplyResolution,
		"Accepted for now: XO-291 hasn't landed yet.":                            ReplyResolution,
		"Good catch, removed the extra call.":                                    ReplyResolution,
		"Added":                                                                  ReplyResolution,
		"Added a test for the live success path.":                                ReplyResolution,
		"Implemented the retry in the latest push.":                              ReplyResolution,
		"Thanks!":                                ReplyOther,
		"ok":                                     ReplyOther,
		"Will fix":                               ReplyOther,
		"Not fixed, the guard still runs twice.": ReplyPushback,
		"Fixed?":                                 ReplyQuestion,
		"Fixed this, but why is the guard insufficient?":                                         ReplyQuestion,
		"`DmVideos` perform toggle is not active on prod.":                                       ReplyPushback,
		"Disabling standard shows does not pass a price of 0, it passes the last enabled price.": ReplyPushback,
	}
	for body, want := range cases {
		if got := ClassifyReply(body); got != want {
			t.Errorf("ClassifyReply(%q) = %s, want %s", body, got, want)
		}
	}
}

func TestFindAuthorRepliesKeepsOnlyTheAuthorsRepliesToOurRoots(t *testing.T) {
	t0 := time.Date(2026, 9, 8, 12, 0, 0, 0, time.UTC)
	roots := map[int64]string{100: "a.go:1:abc", 200: "b.go:4:def"}
	comments := []ThreadComment{
		{ID: 100, AuthorID: 1, Body: "<!-- prism:finding:a.go:1:abc -->\nours"},
		{ID: 101, InReplyToID: 100, AuthorID: 42, Body: "Fixed", CreatedAt: t0.Add(time.Minute)},
		{ID: 102, InReplyToID: 100, AuthorID: 7, Body: "third party pushback", CreatedAt: t0.Add(time.Minute)},
		{ID: 103, InReplyToID: 100, AuthorID: 1, Body: "our own reply", CreatedAt: t0.Add(time.Minute)},
		{ID: 104, InReplyToID: 999, AuthorID: 42, Body: "reply to someone else's thread", CreatedAt: t0.Add(time.Minute)},
		{ID: 105, InReplyToID: 200, AuthorID: 42, Body: "Why does this matter?", CreatedAt: t0.Add(-time.Hour)},
		{ID: 106, InReplyToID: 200, AuthorID: 42, Body: "Is this reachable?", CreatedAt: t0.Add(2 * time.Minute)},
	}
	got := FindAuthorReplies(comments, roots, 42, t0)
	if len(got) != 2 {
		t.Fatalf("got %d replies, want 2: %+v", len(got), got)
	}
	if got[0].CommentID != 101 || got[0].RootCommentID != 100 || got[0].Fingerprint != "a.go:1:abc" || got[0].Class != ReplyResolution {
		t.Errorf("first reply = %+v", got[0])
	}
	if got[1].CommentID != 106 || got[1].Fingerprint != "b.go:4:def" || got[1].Class != ReplyQuestion {
		t.Errorf("second reply = %+v", got[1])
	}
}

type fakeReplyGH struct {
	threads   map[string][]ThreadComment
	given     map[int64][]Reaction
	reactions []int64
	listed    []string
	failList  map[string]bool
	posted    []string
	postGate  chan struct{}
	mu        sync.Mutex

	failReactOnce bool
	failPostOnce  bool

	// resolved lists the thread node ids ResolveThread was called with;
	// every root comment opens thread "T<id>".
	resolved      []string
	resolveErr    error
	failReactions bool
	reactionLists []int64
	// resolvedRoots are the root comment ids whose thread the listing
	// shows resolved.
	resolvedRoots map[int64]bool
}

func (f *fakeReplyGH) ListReviewThreads(_ context.Context, owner, repo string, number int) ([]ReviewThread, error) {
	key := fmt.Sprintf("%s/%s#%d", owner, repo, number)
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []ReviewThread
	for _, c := range f.threads[key] {
		if c.InReplyToID == 0 {
			out = append(out, ReviewThread{NodeID: fmt.Sprintf("T%d", c.ID), RootCommentID: c.ID, Resolved: f.resolvedRoots[c.ID]})
		}
	}
	return out, nil
}

func (f *fakeReplyGH) ResolveThread(_ context.Context, _, _, nodeID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.resolveErr != nil {
		return f.resolveErr
	}
	f.resolved = append(f.resolved, nodeID)
	return nil
}

func (f *fakeReplyGH) UnresolveThread(context.Context, string, string, string) error { return nil }

func (f *fakeReplyGH) ListThread(_ context.Context, owner, repo string, number int) ([]ThreadComment, error) {
	key := fmt.Sprintf("%s/%s#%d", owner, repo, number)
	f.listed = append(f.listed, key)
	if f.failList[key] {
		return nil, fmt.Errorf("boom")
	}
	return f.threads[key], nil
}

func (f *fakeReplyGH) ListReactions(_ context.Context, _, _ string, commentID int64) ([]Reaction, error) {
	f.reactionLists = append(f.reactionLists, commentID)
	if f.failReactions {
		return nil, fmt.Errorf("502")
	}
	return f.given[commentID], nil
}

func (f *fakeReplyGH) React(_ context.Context, _, _ string, commentID int64) error {
	if f.failReactOnce {
		f.failReactOnce = false
		return fmt.Errorf("502")
	}
	f.reactions = append(f.reactions, commentID)
	return nil
}

func (f *fakeReplyGH) PostReply(_ context.Context, owner, repo string, number int, rootCommentID int64, body string) (int64, error) {
	key := fmt.Sprintf("%s/%s#%d", owner, repo, number)
	if f.postGate != nil {
		f.postGate <- struct{}{}
		<-f.postGate
	}
	if f.failPostOnce {
		f.failPostOnce = false
		return 0, fmt.Errorf("502")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.posted = append(f.posted, body)
	id := int64(5000 + len(f.posted))
	f.threads[key] = append(f.threads[key], ThreadComment{ID: id, InReplyToID: rootCommentID, AuthorID: 1, Body: body, CreatedAt: time.Now()})
	return id, nil
}

type fakeReplyLedger struct {
	targets  []db.PublishedReplyTarget
	findings []db.PublishedFinding
	settled  []db.SettledPoint
	rows     []db.PublishedReply
	unlinked []db.UnlinkedPublishedFinding
	linked   map[uint]int64
	states   map[string]string
	mu       sync.Mutex

	failOutcomeOnce bool
	recordExists    bool // another leader inserted the row between the scan's read and this write
}

func (f *fakeReplyLedger) ListUnlinkedPublishedFindings() ([]db.UnlinkedPublishedFinding, error) {
	return f.unlinked, nil
}
func (f *fakeReplyLedger) LinkPublishedFindingComment(id uint, commentID int64) error {
	if f.linked == nil {
		f.linked = map[uint]int64{}
	}
	f.linked[id] = commentID
	return nil
}

func (f *fakeReplyLedger) ListPublishedReplyTargets() ([]db.PublishedReplyTarget, error) {
	return f.targets, nil
}
func (f *fakeReplyLedger) ListPublishedRepliesForPR(_, _ string, number int) ([]db.PublishedReply, error) {
	var out []db.PublishedReply
	for _, r := range f.rows {
		if r.PRNumber == number {
			out = append(out, r)
		}
	}
	return out, nil
}
func (f *fakeReplyLedger) SetPublishedReplyAction(_, _ string, _ int, authorCommentID int64, action string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := range f.rows {
		if f.rows[i].AuthorCommentID == authorCommentID {
			f.rows[i].Action = action
		}
	}
	return nil
}
func (f *fakeReplyLedger) SetPublishedReplyOutcome(_, _ string, _ int, authorCommentID int64, outcome string) error {
	if f.failOutcomeOnce {
		f.failOutcomeOnce = false
		return fmt.Errorf("db blip")
	}
	for i := range f.rows {
		if f.rows[i].AuthorCommentID == authorCommentID {
			f.rows[i].Outcome = outcome
		}
	}
	return nil
}
func (f *fakeReplyLedger) ClaimPublishedReply(_, _ string, _ int, authorCommentID int64, holder string, now time.Time, lease time.Duration) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := range f.rows {
		if f.rows[i].AuthorCommentID != authorCommentID {
			continue
		}
		r := &f.rows[i]
		if r.Outcome != "" || (r.ClaimedAt != nil && !r.ClaimedAt.Before(now.Add(-lease))) {
			return false, nil
		}
		at := now
		r.ClaimedBy, r.ClaimedAt = holder, &at
		return true, nil
	}
	return false, fmt.Errorf("no row")
}
func (f *fakeReplyLedger) ReleasePublishedReplyClaim(_, _ string, _ int, authorCommentID int64, holder string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := range f.rows {
		if f.rows[i].AuthorCommentID == authorCommentID && f.rows[i].ClaimedBy == holder {
			f.rows[i].ClaimedBy, f.rows[i].ClaimedAt = "", nil
		}
	}
	return nil
}
func (f *fakeReplyLedger) IncrementPublishedReplyAttempts(_, _ string, _ int, authorCommentID int64) (int, error) {
	for i := range f.rows {
		if f.rows[i].AuthorCommentID == authorCommentID {
			f.rows[i].Attempts++
			return f.rows[i].Attempts, nil
		}
	}
	return 0, fmt.Errorf("no row")
}
func (f *fakeReplyLedger) SetPublishedReplyDecision(_, _ string, _ int, authorCommentID int64, d db.ReplyDecisionRecord) error {
	for i := range f.rows {
		if f.rows[i].AuthorCommentID == authorCommentID {
			f.rows[i].Decision, f.rows[i].ReplyBody, f.rows[i].Cited, f.rows[i].Model = d.Decision, d.ReplyBody, d.Cited, d.Model
			f.rows[i].DecisionHead, f.rows[i].DecisionThread, f.rows[i].DecisionReact = d.Head, d.Thread, d.React
			f.rows[i].Note, f.rows[i].DeferredTo = d.Note, d.DeferredTo
			if d.Class != "" {
				f.rows[i].Class = d.Class
			}
		}
	}
	return nil
}
func (f *fakeReplyLedger) MarkPublishedReplyPosted(_, _ string, _ int, authorCommentID, replyCommentID int64, at time.Time) error {
	for i := range f.rows {
		if f.rows[i].AuthorCommentID == authorCommentID {
			f.rows[i].ReplyCommentID = replyCommentID
			f.rows[i].RepliedAt = &at
		}
	}
	return nil
}
func (f *fakeReplyLedger) ListPublishedRepliesForRoot(_, _ string, _ int, rootCommentID int64) ([]db.PublishedReply, error) {
	var out []db.PublishedReply
	for _, r := range f.rows {
		if r.RootCommentID == rootCommentID {
			out = append(out, r)
		}
	}
	return out, nil
}
func (f *fakeReplyLedger) CountPublishedTextRepliesSince(_, _ string, number int, since time.Time) (int, error) {
	n := 0
	for _, r := range f.rows {
		if r.PRNumber == number && r.ReplyCommentID != 0 && r.RepliedAt != nil && !r.RepliedAt.Before(since) {
			n++
		}
	}
	return n, nil
}
func (f *fakeReplyLedger) SetPublishedFindingState(_, _ string, _ int, fingerprint, state string) error {
	if f.states == nil {
		f.states = map[string]string{}
	}
	f.states[fingerprint] = state
	return nil
}
func (f *fakeReplyLedger) MarkPublishedFindingFixed(_, _ string, _ int, fingerprint string) error {
	if f.states == nil {
		f.states = map[string]string{}
	}
	f.states[fingerprint] = db.PublishedStateFixed
	return nil
}
func (f *fakeReplyLedger) GetPublishedFindingsForPR(_, _ string, _ int) ([]db.PublishedFinding, error) {
	return f.findings, nil
}
func (f *fakeReplyLedger) RecordSettledPoint(p *db.SettledPoint) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, have := range f.settled {
		if have.PRNumber == p.PRNumber && have.CommentID == p.CommentID {
			return nil
		}
	}
	f.settled = append(f.settled, *p)
	return nil
}
func (f *fakeReplyLedger) ListSettledPoints(_, _, _ string, _, _ time.Time) ([]db.SettledPoint, error) {
	return f.settled, nil
}
func (f *fakeReplyLedger) ContestPublishedFinding(_, _ string, _ int, fingerprint string) (bool, error) {
	if f.states == nil {
		f.states = map[string]string{}
	}
	if st := f.states[fingerprint]; st != "" && st != db.PublishedStateOpen && st != db.PublishedStateResolved {
		return false, nil
	}
	f.states[fingerprint] = db.PublishedStateContested
	return true, nil
}

// holdCite is the file:line every posted hold must carry.
var holdCite = []EvidenceRef{{File: "a.go", Line: 12}}

func (f *fakeReplyLedger) RecordPublishedReply(r *db.PublishedReply) (bool, error) {
	if f.recordExists {
		return false, nil
	}
	for _, x := range f.rows {
		if x.AuthorCommentID == r.AuthorCommentID {
			return false, nil
		}
	}
	f.rows = append(f.rows, *r)
	return true, nil
}

func reactorFixture(mode string) (*ReplyReactor, *fakeReplyGH, *fakeReplyLedger) {
	t0 := time.Date(2026, 9, 8, 12, 0, 0, 0, time.UTC)
	gh := &fakeReplyGH{threads: map[string][]ThreadComment{
		"acme/example#7": {
			{ID: 100, AuthorID: 1, Body: "ours"},
			{ID: 101, InReplyToID: 100, AuthorID: 42, Body: "Fixed", CreatedAt: t0.Add(time.Minute)},
			{ID: 102, InReplyToID: 100, AuthorID: 42, Body: "Is this reachable at all?", CreatedAt: t0.Add(2 * time.Minute)},
			{ID: 103, InReplyToID: 100, AuthorID: 42, Body: "old", CreatedAt: t0.Add(-time.Hour)},
		},
		"acme/example#8": {
			{ID: 200, AuthorID: 1, Body: "ours"},
			{ID: 201, InReplyToID: 200, AuthorID: 43, Body: "Fixed", CreatedAt: t0.Add(time.Minute)},
		},
		"acme/example#9": {
			{ID: 300, AuthorID: 1, Body: "ours"},
			{ID: 301, InReplyToID: 300, AuthorID: 44, Body: "Fixed", CreatedAt: t0.Add(time.Minute)},
		},
	}}
	ledger := &fakeReplyLedger{targets: []db.PublishedReplyTarget{
		{RepoOwner: "acme", RepoName: "example", PRNumber: 7, Roots: map[int64]string{100: "a.go:1:abc"}},
		{RepoOwner: "acme", RepoName: "example", PRNumber: 8, Roots: map[int64]string{200: "b.go:1:abc"}},
		{RepoOwner: "acme", RepoName: "example", PRNumber: 9, Roots: map[int64]string{300: "c.go:1:abc"}},
	}}
	states := map[int]PRState{
		7: {Open: true, AuthorID: 42, AuthorLogin: "pilot"},
		8: {Open: true, Draft: true, AuthorID: 43, AuthorLogin: "pilot"},
		9: {Open: true, AuthorID: 44, AuthorLogin: "stranger"},
	}
	r := &ReplyReactor{
		GH: gh, Ledger: ledger, Mode: mode, Since: t0,
		PR:      func(_ context.Context, _, _ string, number int) (PRState, error) { return states[number], nil },
		Allowed: func(login string) bool { return login == "pilot" },
	}
	return r, gh, ledger
}

func TestReplyReactor_ReactsOnceToEachNewAuthorReplyOnEligiblePRs(t *testing.T) {
	r, gh, ledger := reactorFixture("react")
	rep, err := r.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(gh.reactions) != "[101 102]" {
		t.Fatalf("reactions = %v, want only PR 7's new replies (8 is draft, 9 not allowlisted)", gh.reactions)
	}
	if rep.Reacted != 2 || len(ledger.rows) != 2 || ledger.rows[0].Class != "resolution" || ledger.rows[1].Class != "question" || ledger.rows[0].Action != "reacted" {
		t.Errorf("report=%+v rows=%+v", rep, ledger.rows)
	}

	gh.reactions = nil
	rep, err = r.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(gh.reactions) != 0 || rep.Reacted != 0 {
		t.Errorf("second cycle must be a no-op, got reactions=%v report=%+v", gh.reactions, rep)
	}
}

func TestReplyReactor_ObserveRecordsWithoutReacting(t *testing.T) {
	r, gh, ledger := reactorFixture("observe")
	if _, err := r.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(gh.reactions) != 0 || len(ledger.rows) != 2 || ledger.rows[0].Action != "observed" {
		t.Errorf("observe mode: reactions=%v rows=%+v", gh.reactions, ledger.rows)
	}
}

func TestMatchUnlinkedRootsUsesReviewIDAndMarkerTogether(t *testing.T) {
	rows := []db.UnlinkedPublishedFinding{
		{ID: 1, ReviewID: 500, Fingerprint: "a.go:1:abc"},
		{ID: 2, ReviewID: 500, Fingerprint: "b.go:2:def"},
		{ID: 3, ReviewID: 501, Fingerprint: "c.go:3:ghi"},
	}
	comments := []ThreadComment{
		{ID: 100, ReviewID: 500, Body: FindingMarker("a.go:1:abc") + "\nours"},
		{ID: 101, ReviewID: 500, InReplyToID: 100, Body: FindingMarker("a.go:1:abc") + " quoted back by the author"},
		{ID: 102, ReviewID: 999, Body: FindingMarker("b.go:2:def") + "\nsame marker, someone else's review"},
		{ID: 103, ReviewID: 501, Body: "no marker"},
	}
	got := MatchUnlinkedRoots(rows, comments)
	if len(got) != 1 || got[1] != 100 {
		t.Fatalf("MatchUnlinkedRoots = %v, want only row 1 -> comment 100", got)
	}
}

func TestReplyReactor_LinkRootsRecordsCommentIDsForReviewPostedFindings(t *testing.T) {
	gh := &fakeReplyGH{threads: map[string][]ThreadComment{
		"acme/example#7": {
			{ID: 100, ReviewID: 500, AuthorID: 1, Body: FindingMarker("a.go:1:abc") + "\nours"},
			{ID: 110, ReviewID: 500, AuthorID: 1, Body: FindingMarker("z.go:9:zzz") + "\nours, not in the ledger"},
		},
		"acme/example#8": {
			{ID: 200, ReviewID: 600, AuthorID: 1, Body: "marker gone"},
		},
	}}
	ledger := &fakeReplyLedger{unlinked: []db.UnlinkedPublishedFinding{
		{ID: 1, RepoOwner: "acme", RepoName: "example", PRNumber: 7, ReviewID: 500, Fingerprint: "a.go:1:abc"},
		{ID: 2, RepoOwner: "acme", RepoName: "example", PRNumber: 8, ReviewID: 600, Fingerprint: "b.go:2:def"},
	}}
	r := &ReplyReactor{GH: gh, Ledger: ledger}
	rep := r.LinkRoots(context.Background(), ledger.unlinked)
	if rep.Linked != 1 || rep.Unmatched != 1 || rep.PRsListed != 2 || len(rep.Errors) != 0 {
		t.Fatalf("report = %+v", rep)
	}
	if ledger.linked[1] != 100 || len(ledger.linked) != 1 {
		t.Errorf("linked = %v, want {1:100}", ledger.linked)
	}
}

func TestReplyReactor_ReportCountsWhatWasSkippedAndWhy(t *testing.T) {
	r, _, ledger := reactorFixture("react")
	rep, err := r.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if rep.PRsSkipped["draft"] != 1 || rep.PRsSkipped["not_allowlisted"] != 1 || rep.PRsScanned != 1 {
		t.Errorf("skip breakdown = %v scanned=%d", rep.PRsSkipped, rep.PRsScanned)
	}
	if rep.RepliesSeen != 2 || rep.AlreadyHandled != 0 || len(rep.Handled) != 2 || rep.Handled[1].Class != "question" {
		t.Errorf("replies: seen=%d already=%d handled=%+v", rep.RepliesSeen, rep.AlreadyHandled, rep.Handled)
	}
	rep, err = r.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if rep.RepliesSeen != 2 || rep.AlreadyHandled != 2 || len(rep.Handled) != 0 || len(ledger.rows) != 2 {
		t.Errorf("second cycle: seen=%d already=%d handled=%d", rep.RepliesSeen, rep.AlreadyHandled, len(rep.Handled))
	}
}

func TestReplyReactor_SkipsUnchangedPRsByLiveUpdatedAtUntilFullScan(t *testing.T) {
	t0 := time.Date(2026, 9, 9, 17, 0, 0, 0, time.UTC)
	r, gh, _ := reactorFixture("react")
	updated := t0
	r.PR = func(_ context.Context, _, _ string, number int) (PRState, error) {
		return PRState{Open: true, AuthorID: 42, AuthorLogin: "pilot", UpdatedAt: updated}, nil
	}
	r.Ledger.(*fakeReplyLedger).targets = r.Ledger.(*fakeReplyLedger).targets[:1]
	r.LastScanned = map[string]time.Time{}

	rep, _ := r.Run(context.Background())
	if len(gh.listed) != 1 || rep.PRsScanned != 1 {
		t.Fatalf("first cycle must list the thread: listed=%v report=%+v", gh.listed, rep)
	}
	rep, _ = r.Run(context.Background())
	if len(gh.listed) != 1 || rep.PRsSkipped["unchanged"] != 1 {
		t.Fatalf("unchanged updated_at must skip the listing: listed=%v report=%+v", gh.listed, rep)
	}
	updated = t0.Add(time.Minute)
	rep, _ = r.Run(context.Background())
	if len(gh.listed) != 2 || rep.PRsScanned != 1 {
		t.Fatalf("a moved updated_at must rescan: listed=%v report=%+v", gh.listed, rep)
	}
	r.Full = true
	rep, _ = r.Run(context.Background())
	if len(gh.listed) != 3 {
		t.Fatalf("a full scan ignores the watermark: listed=%v", gh.listed)
	}
}

func TestReplyReactor_FailedScanDoesNotAdvanceTheWatermark(t *testing.T) {
	t0 := time.Date(2026, 9, 9, 17, 0, 0, 0, time.UTC)
	r, gh, ledger := reactorFixture("react")
	ledger.targets = ledger.targets[:1]
	r.PR = func(_ context.Context, _, _ string, _ int) (PRState, error) {
		return PRState{Open: true, AuthorID: 42, AuthorLogin: "pilot", UpdatedAt: t0}, nil
	}
	r.LastScanned = map[string]time.Time{}
	gh.failList = map[string]bool{"acme/example#7": true}

	rep, _ := r.Run(context.Background())
	if len(rep.Errors) != 1 || !r.LastScanned["acme/example#7"].IsZero() {
		t.Fatalf("errored target must stay unscanned: report=%+v watermarks=%v", rep, r.LastScanned)
	}
	gh.failList = nil
	rep, _ = r.Run(context.Background())
	if rep.PRsScanned != 1 || !r.LastScanned["acme/example#7"].Equal(t0) {
		t.Fatalf("retry next cycle and then advance: report=%+v watermarks=%v", rep, r.LastScanned)
	}
}

func TestTextEligibilityRules(t *testing.T) {
	now := time.Date(2026, 9, 9, 18, 0, 0, 0, time.UTC)
	posted := now.Add(-time.Hour)
	fresh := AuthorReply{RootCommentID: 100, Class: ReplyPushback, CreatedAt: now.Add(-time.Minute)}
	cases := []struct {
		name   string
		reply  AuthorReply
		prior  []db.PublishedReply
		prDay  int
		reason string
	}{
		{"pushback gets text", fresh, nil, 0, ""},
		{"question gets text", AuthorReply{Class: ReplyQuestion, CreatedAt: now}, nil, 0, ""},
		{"fix claim gets text", AuthorReply{Class: ReplyResolution, Body: "Fixed in 9de3bed, the guard now runs first.", CreatedAt: now}, nil, 0, ""},
		{"bare acknowledgment never", AuthorReply{Class: ReplyResolution, Body: "Fixed", CreatedAt: now}, nil, 0, "acknowledgment"},
		{"deferral never", AuthorReply{Class: ReplyResolution, Body: "Accepted for now, tracked in XO-291.", CreatedAt: now}, nil, 0, "deferred"},
		{"other never", AuthorReply{Class: ReplyOther, Body: "Yep, known gap for this PR. Scoped in MSG-3282", CreatedAt: now}, nil, 0, "class"},
		{"stale", AuthorReply{Class: ReplyPushback, CreatedAt: now.Add(-25 * time.Hour)}, nil, 0, "stale"},
		{"thread cap", fresh, []db.PublishedReply{{ReplyCommentID: 1, RepliedAt: &posted}, {ReplyCommentID: 2, RepliedAt: &posted}}, 0, "thread_cap"},
		{"one prior text is fine", fresh, []db.PublishedReply{{ReplyCommentID: 1, RepliedAt: &posted}, {Decision: "abstain"}}, 0, ""},
		{"conceded ends it", fresh, []db.PublishedReply{{ReplyCommentID: 1, RepliedAt: &posted, Decision: DecisionConcede}}, 0, "conceded"},
		{"withdrawn ends it", fresh, []db.PublishedReply{{ReplyCommentID: 1, RepliedAt: &posted, Decision: DecisionWithdraw}}, 0, "conceded"},
		{"pr daily cap", fresh, nil, 10, "pr_cap"},
	}
	for _, c := range cases {
		if got := TextEligibility(c.reply, c.prior, c.prDay, now, DefaultTextPolicy()); got != c.reason {
			t.Errorf("%s: reason=%q want %q", c.name, got, c.reason)
		}
	}
}

func respondFixture(mode string, decide Responder) (*ReplyReactor, *fakeReplyGH, *fakeReplyLedger) {
	t0 := time.Date(2026, 9, 9, 18, 0, 0, 0, time.UTC)
	gh := &fakeReplyGH{threads: map[string][]ThreadComment{
		"acme/example#7": {
			{ID: 100, AuthorID: 1, Body: FindingMarker("a.go:1:abc") + "\n**[MEDIUM] Nil deref.**", CreatedAt: t0.Add(-time.Hour)},
			{ID: 101, InReplyToID: 100, AuthorID: 42, Body: "This can't be nil here, the caller guards it.", CreatedAt: t0.Add(-time.Minute)},
		},
	}}
	ledger := &fakeReplyLedger{targets: []db.PublishedReplyTarget{
		{RepoOwner: "acme", RepoName: "example", PRNumber: 7, Roots: map[int64]string{100: "a.go:1:abc"}},
	}}
	r := &ReplyReactor{
		GH: gh, Ledger: ledger, Mode: mode, Since: t0.Add(-2 * time.Hour), Responder: decide, CrossPRSettled: true, ExternalReconcile: true,
		Now: func() time.Time { return t0 },
		PR: func(_ context.Context, _, _ string, _ int) (PRState, error) {
			return PRState{Open: true, AuthorID: 42, AuthorLogin: "pilot", HeadSHA: "head1"}, nil
		},
		Allowed: func(login string) bool { return login == "pilot" },
	}
	return r, gh, ledger
}

func TestReplyReactor_RespondPostsAHoldWithMarkerAndRecordsIt(t *testing.T) {
	var got ReplyRequest
	r, gh, ledger := respondFixture(ReplyModeRespond, func(_ context.Context, req ReplyRequest) (ReplyDecision, error) {
		got = req
		return ReplyDecision{Decision: DecisionHold, Reply: "The guard is on the other branch; line 12 reaches here with nil.", Cited: []EvidenceRef{{File: "a.go", Line: 12}}, Model: "m", React: true}, nil
	})
	rep, err := r.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got.Fingerprint != "a.go:1:abc" || got.HeadSHA != "head1" || got.Reply.CommentID != 101 || len(got.Thread) != 2 || got.Thread[0].ID != 100 {
		t.Fatalf("request = %+v", got)
	}
	if len(gh.reactions) != 1 || len(gh.posted) != 1 || !strings.HasSuffix(gh.posted[0], ReplyMarker(101)) || !strings.HasPrefix(gh.posted[0], "The guard") {
		t.Fatalf("reactions=%v posted=%q", gh.reactions, gh.posted)
	}
	if rep.Responded != 1 || ledger.rows[0].Decision != DecisionHold || ledger.rows[0].ReplyCommentID != 5001 || ledger.rows[0].RepliedAt == nil {
		t.Errorf("report=%+v row=%+v", rep, ledger.rows[0])
	}
	if ledger.states["a.go:1:abc"] != db.PublishedStateContested {
		t.Errorf("a posted hold leaves the finding contested so no later wording re-posts it: states=%v", ledger.states)
	}

	gh.posted = nil
	rep, _ = r.Run(context.Background())
	if len(gh.posted) != 0 || rep.Responded != 0 {
		t.Errorf("second cycle must not answer again: posted=%v rep=%+v", gh.posted, rep)
	}
}

func TestReplyReactor_ConcedeDismissesTheFinding(t *testing.T) {
	r, gh, ledger := respondFixture(ReplyModeRespond, func(_ context.Context, _ ReplyRequest) (ReplyDecision, error) {
		return ReplyDecision{Decision: DecisionConcede, Reply: "You're right, the caller guards it. Withdrawn."}, nil
	})
	if _, err := r.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(gh.posted) != 1 || ledger.states["a.go:1:abc"] != db.PublishedStateDismissed {
		t.Fatalf("posted=%v states=%v", gh.posted, ledger.states)
	}
	if len(gh.resolved) != 0 {
		t.Fatalf("thread resolution is off unless the reactor says so: %v", gh.resolved)
	}
}

func TestReplyReactor_ConcedeResolvesTheThreadWhenEnabled(t *testing.T) {
	r, gh, ledger := respondFixture(ReplyModeRespond, func(_ context.Context, _ ReplyRequest) (ReplyDecision, error) {
		return ReplyDecision{Decision: DecisionConcede, Reply: "You're right, the caller guards it. Withdrawn."}, nil
	})
	r.ResolveThreads = true
	rep, err := r.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if ledger.states["a.go:1:abc"] != db.PublishedStateDismissed || fmt.Sprint(gh.resolved) != "[T100]" || rep.ThreadsResolved != 1 {
		t.Fatalf("states=%v resolved=%v rep=%+v", ledger.states, gh.resolved, rep)
	}
}

func TestReplyReactor_ConcedeCountsALostResolve(t *testing.T) {
	r, gh, ledger := respondFixture(ReplyModeRespond, func(_ context.Context, _ ReplyRequest) (ReplyDecision, error) {
		return ReplyDecision{Decision: DecisionConcede, Reply: "You're right, the caller guards it. Withdrawn."}, nil
	})
	r.ResolveThreads = true
	gh.resolveErr = fmt.Errorf("403")
	var outcomes []ReplyOutcome
	r.OnOutcome = func(o ReplyOutcome, _ error) { outcomes = append(outcomes, o) }
	rep, err := r.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if ledger.states["a.go:1:abc"] != db.PublishedStateDismissed || len(gh.resolved) != 0 || rep.ThreadsResolved != 0 || rep.ThreadResolveFailures != 1 {
		t.Fatalf("states=%v resolved=%v rep=%+v", ledger.states, gh.resolved, rep)
	}
	if len(outcomes) != 1 || outcomes[0].Thread != ThreadLost {
		t.Fatalf("outcomes = %+v, want the lost resolve on the outcome the background path records", outcomes)
	}
}

func TestReplyReactor_HoldLeavesTheThreadOpen(t *testing.T) {
	r, gh, ledger := respondFixture(ReplyModeRespond, func(_ context.Context, _ ReplyRequest) (ReplyDecision, error) {
		return ReplyDecision{Decision: DecisionHold, Reply: "The guard is on the other branch; line 12 reaches here with nil.", Cited: []EvidenceRef{{File: "a.go", Line: 12}}}, nil
	})
	r.ResolveThreads = true
	if _, err := r.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(gh.posted) != 1 || len(gh.resolved) != 0 || ledger.states["a.go:1:abc"] != db.PublishedStateContested {
		t.Fatalf("a posted hold contests the finding but leaves its thread open: posted=%v resolved=%v states=%v", gh.posted, gh.resolved, ledger.states)
	}
}

func TestReplyReactor_ShadowRecordsTheDecisionWithoutPosting(t *testing.T) {
	r, gh, ledger := respondFixture(ReplyModeShadow, func(_ context.Context, _ ReplyRequest) (ReplyDecision, error) {
		return ReplyDecision{Decision: DecisionConcede, Reply: "Withdrawn.", React: true}, nil
	})
	rep, _ := r.Run(context.Background())
	if len(gh.posted) != 0 || len(gh.reactions) != 1 || rep.Shadowed != 1 || ledger.rows[0].Decision != DecisionConcede || ledger.rows[0].ReplyBody != "Withdrawn." {
		t.Fatalf("posted=%v reactions=%v rep=%+v row=%+v", gh.posted, gh.reactions, rep, ledger.rows[0])
	}
	if ledger.states["a.go:1:abc"] != "" {
		t.Errorf("shadow mode must not change finding state")
	}
}

func TestReplyReactor_AbstainAndOverlongRepliesAreNotPosted(t *testing.T) {
	r, gh, ledger := respondFixture(ReplyModeRespond, func(_ context.Context, _ ReplyRequest) (ReplyDecision, error) {
		return ReplyDecision{Decision: DecisionHold, Reply: strings.Repeat("x", 601), Cited: holdCite}, nil
	})
	rep, _ := r.Run(context.Background())
	if len(gh.posted) != 0 || rep.TextSkipped["too_long"] != 1 || ledger.rows[0].Decision != DecisionHold {
		t.Fatalf("posted=%v rep=%+v row=%+v", gh.posted, rep, ledger.rows[0])
	}

	r, gh, _ = respondFixture(ReplyModeRespond, func(_ context.Context, _ ReplyRequest) (ReplyDecision, error) {
		return ReplyDecision{Decision: DecisionAbstain}, nil
	})
	rep, _ = r.Run(context.Background())
	if len(gh.posted) != 0 || rep.Abstained != 1 {
		t.Fatalf("posted=%v rep=%+v", gh.posted, rep)
	}
}

func TestReplyReactor_DiscardsTheReplyWhenTheThreadOrHeadMovedMeanwhile(t *testing.T) {
	var gh *fakeReplyGH
	r, gh, _ := respondFixture(ReplyModeRespond, func(_ context.Context, _ ReplyRequest) (ReplyDecision, error) {
		gh.threads["acme/example#7"] = append(gh.threads["acme/example#7"], ThreadComment{ID: 102, InReplyToID: 100, AuthorID: 42, Body: "Actually never mind, fixed.", CreatedAt: time.Now()})
		return ReplyDecision{Decision: DecisionHold, Reply: "Still applies.", Cited: holdCite}, nil
	})
	rep, _ := r.Run(context.Background())
	if len(gh.posted) != 0 || rep.TextSkipped["thread_moved"] != 1 {
		t.Fatalf("posted=%v rep=%+v", gh.posted, rep)
	}

	calls := 0
	var ledger *fakeReplyLedger
	r, gh, ledger = respondFixture(ReplyModeRespond, func(_ context.Context, _ ReplyRequest) (ReplyDecision, error) {
		return ReplyDecision{Decision: DecisionHold, Reply: "Still applies.", Cited: holdCite}, nil
	})
	r.PR = func(_ context.Context, _, _ string, _ int) (PRState, error) {
		calls++
		sha := "head1"
		if calls > 1 {
			sha = "head2"
		}
		return PRState{Open: true, AuthorID: 42, AuthorLogin: "pilot", HeadSHA: sha}, nil
	}
	var outcomes []ReplyOutcome
	r.OnOutcome = func(o ReplyOutcome, err error) {
		if err != nil {
			t.Errorf("requeue is not an error: %v", err)
		}
		outcomes = append(outcomes, o)
	}
	rep, _ = r.Run(context.Background())
	if len(gh.posted) != 0 || rep.Requeued != 1 || ledger.rows[0].Decision != "" || ledger.rows[0].Outcome != "" || ledger.rows[0].ClaimedBy != "" {
		t.Fatalf("a head that moved during the run clears the decision for the next scan: posted=%v rep=%+v row=%+v", gh.posted, rep, ledger.rows[0])
	}
	if len(outcomes) != 1 || !outcomes[0].Requeued || outcomes[0].Outcome != "" {
		t.Fatalf("the requeue reaches OnOutcome for telemetry: %+v", outcomes)
	}
	if r.LastScanned != nil && !r.LastScanned["acme/example#7"].IsZero() {
		t.Fatalf("a requeued reply keeps the PR unsettled")
	}
	rep, _ = r.Run(context.Background())
	if len(gh.posted) != 1 || rep.Responded != 1 || ledger.rows[0].DecisionHead != "head2" || ledger.rows[0].Attempts != 2 {
		t.Fatalf("the next scan decides on the new head: posted=%v rep=%+v row=%+v", gh.posted, rep, ledger.rows[0])
	}

	calls = 0
	r, gh, _ = respondFixture(ReplyModeRespond, func(_ context.Context, _ ReplyRequest) (ReplyDecision, error) {
		return ReplyDecision{Decision: DecisionHold, Reply: "Still applies.", Cited: holdCite}, nil
	})
	r.Legacy = true
	r.PR = func(_ context.Context, _, _ string, _ int) (PRState, error) {
		calls++
		sha := "head1"
		if calls > 1 {
			sha = "head2"
		}
		return PRState{Open: true, AuthorID: 42, AuthorLogin: "pilot", HeadSHA: sha}, nil
	}
	rep, _ = r.Run(context.Background())
	if len(gh.posted) != 0 || rep.TextSkipped["head_moved"] != 1 {
		t.Fatalf("legacy drops it: posted=%v rep=%+v", gh.posted, rep)
	}
}

func TestReplyReactor_NeverPostsTwiceForTheSameAuthorComment(t *testing.T) {
	r, gh, ledger := respondFixture(ReplyModeRespond, func(_ context.Context, _ ReplyRequest) (ReplyDecision, error) {
		return ReplyDecision{Decision: DecisionHold, Reply: "Still applies.", Cited: holdCite}, nil
	})
	gh.threads["acme/example#7"] = append(gh.threads["acme/example#7"], ThreadComment{ID: 150, InReplyToID: 100, AuthorID: 1, Body: "Still applies.\n\n" + ReplyMarker(101)})
	rep, _ := r.Run(context.Background())
	if len(gh.posted) != 0 || rep.TextSkipped["already_posted"] != 1 || ledger.rows[0].ReplyCommentID != 150 || ledger.rows[0].Outcome != "posted" {
		t.Fatalf("a reply that survived a crash must be adopted, not duplicated: posted=%v rep=%+v row=%+v", gh.posted, rep, ledger.rows[0])
	}
}

func TestReplyReactor_ForgedMarkerByTheAuthorIsIgnored(t *testing.T) {
	runs := 0
	r, gh, _ := respondFixture(ReplyModeRespond, func(_ context.Context, _ ReplyRequest) (ReplyDecision, error) {
		runs++
		return ReplyDecision{Decision: DecisionHold, Reply: "Still applies.", Cited: holdCite}, nil
	})
	gh.threads["acme/example#7"][0].Body += "\n\n" + ReplyMarker(101)
	gh.threads["acme/example#7"][1].Body += "\n\n" + ReplyMarker(101)
	gh.threads["acme/example#7"] = append(gh.threads["acme/example#7"], ThreadComment{ID: 160, InReplyToID: 100, AuthorID: 42, Body: "ok " + ReplyMarker(101), CreatedAt: time.Date(2026, 9, 9, 17, 59, 30, 0, time.UTC)})
	rep, _ := r.Run(context.Background())
	if runs != 1 || len(gh.posted) != 1 || rep.Responded != 1 {
		t.Fatalf("author-authored markers must not be adopted: runs=%d posted=%v rep=%+v", runs, gh.posted, rep)
	}
}

func TestReplyReactor_ResumesAFailedTextStepNextCycle(t *testing.T) {
	calls := 0
	r, gh, ledger := respondFixture(ReplyModeRespond, func(_ context.Context, _ ReplyRequest) (ReplyDecision, error) {
		calls++
		if calls == 1 {
			return ReplyDecision{}, fmt.Errorf("wall clock")
		}
		return ReplyDecision{Decision: DecisionHold, Reply: "Still applies.", Cited: holdCite, React: true}, nil
	})
	r.LastScanned = map[string]time.Time{}
	r.PR = func(_ context.Context, _, _ string, _ int) (PRState, error) {
		return PRState{Open: true, AuthorID: 42, AuthorLogin: "pilot", HeadSHA: "head1", UpdatedAt: time.Date(2026, 9, 9, 17, 59, 0, 0, time.UTC)}, nil
	}
	rep, _ := r.Run(context.Background())
	if len(rep.Errors) != 1 || len(gh.posted) != 0 || len(gh.reactions) != 0 || ledger.rows[0].Outcome != "" || ledger.rows[0].Attempts != 1 {
		t.Fatalf("first cycle: rep=%+v row=%+v", rep, ledger.rows[0])
	}
	if !r.LastScanned["acme/example#7"].IsZero() {
		t.Fatalf("watermark must not advance while a text step is unfinished")
	}
	rep, _ = r.Run(context.Background())
	if calls != 2 || len(gh.posted) != 1 || rep.Responded != 1 || rep.AlreadyHandled != 1 || len(gh.reactions) != 1 || ledger.rows[0].Outcome != "posted" || ledger.rows[0].Action != "reacted" {
		t.Fatalf("second cycle resumes, posts, and reacts once as the model asked: calls=%d posted=%v rep=%+v row=%+v", calls, gh.posted, rep, ledger.rows[0])
	}
	if r.LastScanned["acme/example#7"].IsZero() {
		t.Fatalf("watermark advances once the PR is settled")
	}
}

func TestReplyReactor_GivesUpAfterMaxAttempts(t *testing.T) {
	r, _, ledger := respondFixture(ReplyModeRespond, func(_ context.Context, _ ReplyRequest) (ReplyDecision, error) {
		return ReplyDecision{}, fmt.Errorf("boom")
	})
	for i := 0; i < 4; i++ {
		r.Run(context.Background())
	}
	if ledger.rows[0].Outcome != "failed" || ledger.rows[0].Attempts != 3 {
		t.Fatalf("row=%+v", ledger.rows[0])
	}
}

func TestReplyReactor_CrashAfterPostIsRecoveredFromThePersistedDecision(t *testing.T) {
	runs := 0
	r, gh, ledger := respondFixture(ReplyModeRespond, func(_ context.Context, _ ReplyRequest) (ReplyDecision, error) {
		runs++
		return ReplyDecision{Decision: DecisionConcede, Reply: "Withdrawn."}, nil
	})
	t0 := time.Date(2026, 9, 9, 17, 59, 0, 0, time.UTC)
	ledger.rows = []db.PublishedReply{{RepoOwner: "acme", RepoName: "example", PRNumber: 7, RootCommentID: 100, AuthorCommentID: 101,
		Fingerprint: "a.go:1:abc", Class: "pushback", Action: "reacted", Decision: DecisionConcede, ReplyBody: "Withdrawn.", CreatedAt: t0}}
	gh.threads["acme/example#7"] = append(gh.threads["acme/example#7"], ThreadComment{ID: 170, InReplyToID: 100, AuthorID: 1, Body: "Withdrawn.\n\n" + ReplyMarker(101), CreatedAt: t0.Add(time.Minute)})
	rep, _ := r.Run(context.Background())
	if runs != 0 || len(gh.posted) != 0 || ledger.rows[0].ReplyCommentID != 170 || ledger.rows[0].Outcome != "posted" || ledger.states["a.go:1:abc"] != db.PublishedStateDismissed {
		t.Fatalf("runs=%d posted=%v rep=%+v row=%+v states=%v", runs, gh.posted, rep, ledger.rows[0], ledger.states)
	}
}

func TestReplyReactor_AnswersTwoSiblingsInOneScan(t *testing.T) {
	r, gh, ledger := respondFixture(ReplyModeRespond, func(_ context.Context, req ReplyRequest) (ReplyDecision, error) {
		return ReplyDecision{Decision: DecisionAnswer, Reply: fmt.Sprintf("Answer to %d.", req.Reply.CommentID)}, nil
	})
	t0 := time.Date(2026, 9, 9, 17, 59, 30, 0, time.UTC)
	gh.threads["acme/example#7"] = append(gh.threads["acme/example#7"], ThreadComment{ID: 102, InReplyToID: 100, AuthorID: 42, Body: "And is the retry path covered as well?", CreatedAt: t0})
	rep, _ := r.Run(context.Background())
	if rep.Responded != 2 || len(gh.posted) != 2 || ledger.rows[1].Outcome != "posted" {
		t.Fatalf("both siblings must be answered: rep=%+v posted=%v rows=%+v", rep, gh.posted, ledger.rows)
	}
}

func TestReplyReactor_AuthorEditDuringTheModelRunDropsTheReply(t *testing.T) {
	var gh *fakeReplyGH
	r, gh, ledger := respondFixture(ReplyModeRespond, func(_ context.Context, _ ReplyRequest) (ReplyDecision, error) {
		gh.threads["acme/example#7"][1].Body = "Never mind, I see it now."
		return ReplyDecision{Decision: DecisionHold, Reply: "Still applies.", Cited: holdCite}, nil
	})
	rep, _ := r.Run(context.Background())
	if len(gh.posted) != 0 || rep.TextSkipped["thread_moved"] != 1 || ledger.rows[0].Outcome != "skipped:thread_moved" {
		t.Fatalf("posted=%v rep=%+v row=%+v", gh.posted, rep, ledger.rows[0])
	}
}

func TestReplyReactor_BackgroundDispatchRunsOncePerReplyAndReportsOutcomes(t *testing.T) {
	var tasks []func()
	var outcomes []ReplyOutcome
	r, gh, ledger := respondFixture(ReplyModeRespond, func(_ context.Context, _ ReplyRequest) (ReplyDecision, error) {
		return ReplyDecision{Decision: DecisionHold, Reply: "Still applies.", Cited: holdCite, React: true}, nil
	})
	r.Background = func(task func()) { tasks = append(tasks, task) }
	r.InFlight = &ReplyInFlight{}
	r.OnOutcome = func(o ReplyOutcome, err error) { outcomes = append(outcomes, o) }
	r.LastScanned = map[string]time.Time{}
	r.PR = func(_ context.Context, _, _ string, _ int) (PRState, error) {
		return PRState{Open: true, AuthorID: 42, AuthorLogin: "pilot", HeadSHA: "head1", UpdatedAt: time.Date(2026, 9, 9, 17, 59, 0, 0, time.UTC)}, nil
	}

	rep, _ := r.Run(context.Background())
	if rep.Dispatched != 1 || len(tasks) != 1 || len(gh.posted) != 0 || len(gh.reactions) != 0 {
		t.Fatalf("first scan dispatches and leaves the reaction to the model: rep=%+v tasks=%d", rep, len(tasks))
	}
	rep, _ = r.Run(context.Background())
	if rep.Dispatched != 0 || len(tasks) != 1 || !r.LastScanned["acme/example#7"].IsZero() {
		t.Fatalf("an in-flight reply is not dispatched again and holds the watermark: rep=%+v tasks=%d", rep, len(tasks))
	}
	tasks[0]()
	if len(gh.posted) != 1 || len(gh.reactions) != 1 || len(outcomes) != 1 || !outcomes[0].Posted || ledger.rows[0].Outcome != "posted" {
		t.Fatalf("posted=%v outcomes=%+v row=%+v", gh.posted, outcomes, ledger.rows[0])
	}
	rep, _ = r.Run(context.Background())
	if rep.Dispatched != 0 || r.LastScanned["acme/example#7"].IsZero() {
		t.Fatalf("settled PR advances the watermark: rep=%+v", rep)
	}
}

func TestReplyReactor_ResumedDecisionIsDroppedWhenTheThreadMovedAndRetakenWhenOnlyTheHeadDid(t *testing.T) {
	runs := 0
	r, gh, ledger := respondFixture(ReplyModeRespond, func(_ context.Context, _ ReplyRequest) (ReplyDecision, error) {
		runs++
		return ReplyDecision{Decision: DecisionHold, Reply: "Still applies.", Cited: holdCite}, nil
	})
	t0 := time.Date(2026, 9, 9, 17, 59, 0, 0, time.UTC)
	ledger.rows = []db.PublishedReply{{RepoOwner: "acme", RepoName: "example", PRNumber: 7, RootCommentID: 100, AuthorCommentID: 101,
		Fingerprint: "a.go:1:abc", Class: "pushback", Action: "reacted", Decision: DecisionHold, ReplyBody: "Still applies.",
		DecisionHead: "head0", DecisionThread: "stale", CreatedAt: t0}}
	rep, _ := r.Run(context.Background())
	if runs != 0 || len(gh.posted) != 0 || rep.TextSkipped["thread_moved"] != 1 || ledger.rows[0].Outcome != "skipped:thread_moved" {
		t.Fatalf("runs=%d posted=%v rep=%+v row=%+v", runs, gh.posted, rep, ledger.rows[0])
	}

	thread := threadFingerprint(threadUnder(gh.threads["acme/example#7"], 100), 1)
	stale := db.PublishedReply{RepoOwner: "acme", RepoName: "example", PRNumber: 7, RootCommentID: 100, AuthorCommentID: 101,
		Fingerprint: "a.go:1:abc", Class: "pushback", Action: "reacted", Decision: DecisionConcede, ReplyBody: "Conceded on head0.",
		DecisionHead: "head0", DecisionThread: thread, DeferredTo: "AUTH-1", CreatedAt: t0}
	ledger.rows = []db.PublishedReply{stale}
	rep, _ = r.Run(context.Background())
	row := ledger.rows[0]
	if runs != 1 || len(gh.posted) != 1 || rep.Requeued != 1 || row.Decision != DecisionHold || row.DecisionHead != "head1" || row.Outcome != "posted" || row.DeferredTo != "AUTH-1" {
		t.Fatalf("a decision taken on an older head is retaken on the current one: runs=%d posted=%v rep=%+v row=%+v", runs, gh.posted, rep, row)
	}

	runs, gh.posted = 0, nil
	gh.threads["acme/example#7"] = gh.threads["acme/example#7"][:2]
	stale.Attempts = DefaultTextPolicy().MaxAttempts
	ledger.rows = []db.PublishedReply{stale}
	rep, _ = r.Run(context.Background())
	if runs != 0 || len(gh.posted) != 0 || rep.TextSkipped["head_moved"] != 1 {
		t.Fatalf("out of attempts it is dropped: runs=%d rep=%+v", runs, rep)
	}

	runs, gh.posted = 0, nil
	stale.Attempts = 0
	ledger.rows = []db.PublishedReply{stale}
	r.Legacy = true
	rep, _ = r.Run(context.Background())
	if runs != 0 || len(gh.posted) != 0 || rep.TextSkipped["head_moved"] != 1 || ledger.rows[0].Outcome != "skipped:head_moved" {
		t.Fatalf("legacy drops it: runs=%d rep=%+v row=%+v", runs, rep, ledger.rows[0])
	}
}

func TestReplyReactor_LiveModeIsReReadBeforePosting(t *testing.T) {
	live := ReplyModeRespond
	r, gh, ledger := respondFixture(ReplyModeRespond, func(_ context.Context, _ ReplyRequest) (ReplyDecision, error) {
		live = ReplyModeShadow
		return ReplyDecision{Decision: DecisionHold, Reply: "Still applies.", Cited: holdCite}, nil
	})
	r.Live = func() (string, func(string) bool, error) { return live, nil, nil }
	rep, _ := r.Run(context.Background())
	if len(gh.posted) != 0 || rep.Shadowed != 1 || ledger.rows[0].Outcome != "shadowed" {
		t.Fatalf("a mode turned down mid-run must not post: posted=%v rep=%+v row=%+v", gh.posted, rep, ledger.rows[0])
	}
}

func TestReplyReactor_AnotherInstancesPostIsAdoptedAtTheFinalReRead(t *testing.T) {
	var gh *fakeReplyGH
	r, gh, ledger := respondFixture(ReplyModeRespond, func(_ context.Context, _ ReplyRequest) (ReplyDecision, error) {
		gh.threads["acme/example#7"] = append(gh.threads["acme/example#7"], ThreadComment{ID: 180, InReplyToID: 100, AuthorID: 1, Body: "Still applies.\n\n" + ReplyMarker(101), CreatedAt: time.Now()})
		return ReplyDecision{Decision: DecisionHold, Reply: "Still applies.", Cited: holdCite}, nil
	})
	rep, _ := r.Run(context.Background())
	if len(gh.posted) != 0 || rep.Responded != 0 || ledger.rows[0].ReplyCommentID != 180 || ledger.rows[0].Outcome != "posted" {
		t.Fatalf("posted=%v rep=%+v row=%+v", gh.posted, rep, ledger.rows[0])
	}
}

func TestReplyReactor_ConcurrentSiblingsRespectTheThreadCap(t *testing.T) {
	var tasks []func()
	r, gh, ledger := respondFixture(ReplyModeRespond, func(_ context.Context, req ReplyRequest) (ReplyDecision, error) {
		return ReplyDecision{Decision: DecisionAnswer, Reply: fmt.Sprintf("Answer to %d.", req.Reply.CommentID)}, nil
	})
	gh.threads["acme/example#7"] = append(gh.threads["acme/example#7"], ThreadComment{ID: 102, InReplyToID: 100, AuthorID: 42, Body: "And is the retry path covered as well?", CreatedAt: time.Date(2026, 9, 9, 17, 59, 30, 0, time.UTC)})
	r.Text = TextPolicy{MaxPerThread: 1, MaxPerPRPerDay: 10, MaxAge: 24 * time.Hour, MaxChars: 600, MaxAttempts: 3}
	r.Background = func(task func()) { tasks = append(tasks, task) }
	r.InFlight = &ReplyInFlight{}
	var outcomes []ReplyOutcome
	var mu sync.Mutex
	r.OnOutcome = func(o ReplyOutcome, _ error) { mu.Lock(); outcomes = append(outcomes, o); mu.Unlock() }
	gh.postGate = make(chan struct{})

	rep, _ := r.Run(context.Background())
	if rep.Dispatched != 2 || len(tasks) != 2 {
		t.Fatalf("rep=%+v tasks=%d", rep, len(tasks))
	}
	var wg sync.WaitGroup
	for _, task := range tasks {
		wg.Add(1)
		go func(task func()) { defer wg.Done(); task() }(task)
	}
	<-gh.postGate // the first task is about to post; the second must be waiting on the PR lock, not racing
	gh.postGate <- struct{}{}
	wg.Wait()
	if len(gh.posted) != 1 {
		t.Fatalf("thread cap of 1 must hold across concurrent siblings, posted=%v", gh.posted)
	}
	got := map[string]int{}
	for _, o := range outcomes {
		got[o.Outcome]++
	}
	if got["posted"] != 1 || got["ineligible:thread_cap"] != 1 {
		t.Fatalf("outcomes=%v rows=%+v", got, ledger.rows)
	}
}

func TestReplyReactor_LiveReadErrorLeavesTheStepUnfinished(t *testing.T) {
	r, gh, ledger := respondFixture(ReplyModeRespond, func(_ context.Context, _ ReplyRequest) (ReplyDecision, error) {
		return ReplyDecision{Decision: DecisionHold, Reply: "Still applies.", Cited: holdCite}, nil
	})
	r.Live = func() (string, func(string) bool, error) { return "", nil, fmt.Errorf("db down") }
	rep, _ := r.Run(context.Background())
	if len(gh.posted) != 0 || len(gh.reactions) != 0 || len(rep.Errors) != 1 || ledger.rows[0].Outcome != "" || ledger.rows[0].ClaimedBy != "" {
		t.Fatalf("a settings blip must not become a permanent skip: posted=%v rep=%+v row=%+v", gh.posted, rep, ledger.rows[0])
	}
}

func TestReplyReactor_ARowClaimedByAnotherInstanceIsLeftAlone(t *testing.T) {
	runs := 0
	r, gh, ledger := respondFixture(ReplyModeRespond, func(_ context.Context, _ ReplyRequest) (ReplyDecision, error) {
		runs++
		return ReplyDecision{Decision: DecisionHold, Reply: "Still applies.", Cited: holdCite}, nil
	})
	t0 := time.Date(2026, 9, 9, 17, 59, 0, 0, time.UTC)
	claimed := t0.Add(-time.Minute)
	ledger.rows = []db.PublishedReply{{RepoOwner: "acme", RepoName: "example", PRNumber: 7, RootCommentID: 100, AuthorCommentID: 101,
		Fingerprint: "a.go:1:abc", Class: "pushback", Action: "reacted", CreatedAt: t0, ClaimedBy: "other", ClaimedAt: &claimed}}
	r.Holder = "me"
	r.LastScanned = map[string]time.Time{}
	r.PR = func(_ context.Context, _, _ string, _ int) (PRState, error) {
		return PRState{Open: true, AuthorID: 42, AuthorLogin: "pilot", HeadSHA: "head1", UpdatedAt: t0}, nil
	}
	outcomes := 0
	r.OnOutcome = func(ReplyOutcome, error) { outcomes++ }
	rep, _ := r.Run(context.Background())
	if runs != 0 || len(gh.posted) != 0 || rep.TextSkipped["claimed_elsewhere"] != 1 || ledger.rows[0].ClaimedBy != "other" || len(rep.Errors) != 0 {
		t.Fatalf("runs=%d posted=%v rep=%+v row=%+v", runs, gh.posted, rep, ledger.rows[0])
	}
	if outcomes != 0 || !r.LastScanned["acme/example#7"].IsZero() {
		t.Fatalf("a row held elsewhere reports no outcome and holds the watermark: outcomes=%d watermark=%v", outcomes, r.LastScanned)
	}
	r.Now = func() time.Time { return t0.Add(20 * time.Minute) }
	rep, _ = r.Run(context.Background())
	if runs != 1 || len(gh.posted) != 1 || ledger.rows[0].Outcome != "posted" {
		t.Fatalf("a stale claim is taken over: runs=%d posted=%v rep=%+v row=%+v", runs, gh.posted, rep, ledger.rows[0])
	}
}

func TestReplyReactor_AdoptionRunsEvenWhenTheReplyIsNoLongerEligible(t *testing.T) {
	runs := 0
	r, gh, ledger := respondFixture(ReplyModeRespond, func(_ context.Context, _ ReplyRequest) (ReplyDecision, error) {
		runs++
		return ReplyDecision{Decision: DecisionConcede, Reply: "Withdrawn."}, nil
	})
	old := time.Date(2026, 9, 7, 12, 0, 0, 0, time.UTC)
	gh.threads["acme/example#7"][1].CreatedAt = old
	gh.threads["acme/example#7"] = append(gh.threads["acme/example#7"], ThreadComment{ID: 190, InReplyToID: 100, AuthorID: 1, Body: "Withdrawn.\n\n" + ReplyMarker(101), CreatedAt: old.Add(time.Minute)})
	ledger.rows = []db.PublishedReply{{RepoOwner: "acme", RepoName: "example", PRNumber: 7, RootCommentID: 100, AuthorCommentID: 101,
		Fingerprint: "a.go:1:abc", Class: "pushback", Action: "reacted", Decision: DecisionConcede, ReplyBody: "Withdrawn.", CreatedAt: old}}
	r.Since = old.Add(-time.Hour)
	r.Run(context.Background())
	if runs != 0 || ledger.rows[0].ReplyCommentID != 190 || ledger.rows[0].Outcome != "posted" || ledger.states["a.go:1:abc"] != db.PublishedStateDismissed {
		t.Fatalf("a posted concession must be adopted and applied even after the reply aged out: row=%+v states=%v", ledger.rows[0], ledger.states)
	}
}

func TestReplyReactor_FailedOutcomeWriteReleasesTheClaim(t *testing.T) {
	r, _, ledger := respondFixture(ReplyModeShadow, func(_ context.Context, _ ReplyRequest) (ReplyDecision, error) {
		return ReplyDecision{Decision: DecisionHold, Reply: "Still applies.", Cited: holdCite}, nil
	})
	ledger.failOutcomeOnce = true
	rep, _ := r.Run(context.Background())
	if len(rep.Errors) != 1 || ledger.rows[0].Outcome != "" || ledger.rows[0].ClaimedBy != "" {
		t.Fatalf("rep=%+v row=%+v", rep, ledger.rows[0])
	}
	rep, _ = r.Run(context.Background())
	if rep.Shadowed != 1 || ledger.rows[0].Outcome != "shadowed" {
		t.Fatalf("resume must finish without a second model run: rep=%+v row=%+v", rep, ledger.rows[0])
	}
}

func TestReplyReactor_CancelledRunIsNotCountedAsAnAttempt(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	r, _, ledger := respondFixture(ReplyModeRespond, func(_ context.Context, _ ReplyRequest) (ReplyDecision, error) {
		cancel()
		return ReplyDecision{}, context.Canceled
	})
	r.Run(ctx)
	if ledger.rows[0].Attempts != 0 || ledger.rows[0].Outcome != "" {
		t.Fatalf("row=%+v", ledger.rows[0])
	}
}

func TestReplyReactor_ModelDecidesTheReactionForPushbackAndQuestions(t *testing.T) {
	var gh *fakeReplyGH
	r, gh, ledger := respondFixture(ReplyModeRespond, func(_ context.Context, _ ReplyRequest) (ReplyDecision, error) {
		if len(gh.reactions) != 0 {
			t.Fatalf("a pushback must not be acknowledged before the model has decided")
		}
		return ReplyDecision{Decision: DecisionHold, Reply: "The guard runs after the branch; a.go:12 still reaches here with nil.", Cited: []EvidenceRef{{File: "a.go", Line: 12}}, React: false}, nil
	})
	rep, _ := r.Run(context.Background())
	if len(gh.reactions) != 0 || len(gh.posted) != 1 || rep.Reacted != 0 || ledger.rows[0].Action != "observed" {
		t.Fatalf("a hold the model chose not to thumbs-up: reactions=%v posted=%d rep=%+v row=%+v", gh.reactions, len(gh.posted), rep, ledger.rows[0])
	}

	r, gh, ledger = respondFixture(ReplyModeRespond, func(_ context.Context, _ ReplyRequest) (ReplyDecision, error) {
		return ReplyDecision{Decision: DecisionConcede, Reply: "You're right, the caller guards it (a.go:8). Withdrawn.", Cited: []EvidenceRef{{File: "a.go", Line: 8}}, React: true}, nil
	})
	rep, _ = r.Run(context.Background())
	if len(gh.reactions) != 1 || len(gh.posted) != 1 || rep.Reacted != 1 || ledger.rows[0].Action != "reacted" {
		t.Fatalf("a concession the model wants acknowledged: reactions=%v posted=%d rep=%+v row=%+v", gh.reactions, len(gh.posted), rep, ledger.rows[0])
	}
}

func TestReplyReactor_ObserveModeHoldsTheWatermarkForPendingRows(t *testing.T) {
	r, _, ledger := respondFixture(ReplyModeRespond, func(_ context.Context, _ ReplyRequest) (ReplyDecision, error) {
		return ReplyDecision{}, fmt.Errorf("boom")
	})
	r.LastScanned = map[string]time.Time{}
	r.PR = func(_ context.Context, _, _ string, _ int) (PRState, error) {
		return PRState{Open: true, AuthorID: 42, AuthorLogin: "pilot", HeadSHA: "head1", UpdatedAt: time.Date(2026, 9, 9, 17, 59, 0, 0, time.UTC)}, nil
	}
	r.Run(context.Background())
	if ledger.rows[0].Action != "pending" {
		t.Fatalf("row=%+v", ledger.rows[0])
	}
	r.Mode = ReplyModeObserve
	r.Run(context.Background())
	if !r.LastScanned["acme/example#7"].IsZero() {
		t.Fatalf("a pending row under observe keeps the PR unsettled so text mode resumes it at once")
	}
}

func TestReplyReactor_OutcomeReportsTheActionOnlyWhenTheStepSettledIt(t *testing.T) {
	var outcomes []ReplyOutcome
	r, _, _ := respondFixture(ReplyModeRespond, func(_ context.Context, _ ReplyRequest) (ReplyDecision, error) {
		return ReplyDecision{Decision: DecisionAnswer, Reply: "Yes, a.go:8 covers it.", Cited: []EvidenceRef{{File: "a.go", Line: 8}}, React: true}, nil
	})
	r.OnOutcome = func(o ReplyOutcome, _ error) { outcomes = append(outcomes, o) }
	r.Run(context.Background())
	if len(outcomes) != 1 || outcomes[0].Action != "reacted" {
		t.Fatalf("a reaction settled by the step is reported: %+v", outcomes)
	}

	outcomes = nil
	r, gh, _ := respondFixture(ReplyModeRespond, func(_ context.Context, _ ReplyRequest) (ReplyDecision, error) {
		t.Fatal("a bare acknowledgment never reaches the model")
		return ReplyDecision{}, nil
	})
	gh.threads["acme/example#7"][1].Body = "Fixed."
	r.OnOutcome = func(o ReplyOutcome, _ error) { outcomes = append(outcomes, o) }
	r.Run(context.Background())
	for _, o := range outcomes {
		if o.Action != "" {
			t.Fatalf("a reply acknowledged at scan time must not report its action again: %+v", outcomes)
		}
	}
}

func TestReplyReactor_BareAcknowledgmentsStillGetTheInstantThumbsUp(t *testing.T) {
	for _, body := range []string{"Fixed", "Done.", "done, thanks", "ok", "ack", "👍", "Will fix", "Thanks!"} {
		runs := 0
		r, gh, ledger := respondFixture(ReplyModeRespond, func(_ context.Context, _ ReplyRequest) (ReplyDecision, error) {
			runs++
			return ReplyDecision{}, nil
		})
		gh.threads["acme/example#7"][1].Body = body
		rep, _ := r.Run(context.Background())
		if runs != 0 || len(gh.reactions) != 1 || len(gh.posted) != 0 || rep.Reacted != 1 || ledger.rows[0].Action != "reacted" {
			t.Fatalf("%q: runs=%d reactions=%v posted=%v rep=%+v", body, runs, gh.reactions, gh.posted, rep)
		}
	}
}

func TestShortAcknowledgment(t *testing.T) {
	cases := map[string]bool{
		"done": true, "Done.": true, "fixed": true, "ok": true, "ack": true, "👍": true, "fixed, thanks!": true, "Good catch, removed.": true, "Fixed this, thanks": true, ":+1: done": true,
		"fixed 123":                            false,
		"Fixed in 9de3bed.":                    false,
		"Fixed the race":                       false,
		"Removed unsafe fallback":              false,
		"Updated retry handling":               false,
		"fixed handleSetupClose":               false,
		"done, see a.go":                       false,
		"Fixed: `retry()` now guards":          false,
		"Fixed, tracked in MSG-1":              false,
		"done done done done done done":        false,
		"Fixed this in the latest push, works": false,
		"Good catch, thank you!":               true,
		"Fixed👍":                               true,
		"Fixed in the latest push":             true,
		"fixed a.go":                           false,
		"👎":                                    false,
		"Fixed ❌":                              false,
		"done :-1:":                            false,
		"Fixed ✅":                              true,
		"Done :white_check_mark:":              true,
		"done ...":                             true,
	}
	for body, want := range cases {
		if got := shortAcknowledgment(body); got != want {
			t.Errorf("shortAcknowledgment(%q) = %t, want %t", body, got, want)
		}
	}
}

func TestAcceptsWithoutFix(t *testing.T) {
	cases := map[string]bool{
		"Accepted for now: XO-291 hasn't landed yet.":                      true,
		"Good catch, will handle in a follow-up.":                          true,
		"Fixed in 519f006, the rename is tracked in MSG-1.":                false,
		"Fixed, handleSetupClose bails while the modal is open.":           false,
		"Addressed; the retry path stays as is and is tracked in ABC-1.":   true,
		"Done, the `tracked` flag is set before the guard now.":            false,
		"Removed the fallback (see 9de3bed), rest is out of scope, ABC-2.": false,
		"Fixed the race by moving the lock; cleanup is tracked in ABC-1":   false,
		"Fixed in `519f006`; follow-up in ABC-1":                           false,
		"Fixed for now, the handler validates the ticket id":               false,
		"Done. Tracked in ABC-1 for later.":                                true,
		"Accepted for now, tracked under build 1234567 in ABC-1.":          true,
		"Good catch, will fix in ABC-1.":                                   true,
		"Good catch, will fix in another PR.":                              true,
		"Good catch, filed ABC-1.":                                         true,
		"Addressed. The lock is now released later in the callback.":       false,
		"Done. The lock is scoped to the request now.":                     false,
		"Done, the tracked flag is set before the guard now.":              false,
		"Good catch, moved it into the defer block.":                       false,
		"Good catch, fixed in the follow-up commit.":                       false,
		"Good catch, the later nil check on line 40 handles this.":         false,
		"Done. The ticket parser now handles this case.":                   false,
		"Handled. This is tracked by the flag set on line 12 now.":         false,
		"Fixed `validateToken`; cleanup is tracked in ABC-1.":              false,
		"Good catch, fixed the race, and cleanup is tracked in ABC-1.":     false,
		"Addressed; this is not deferred to ABC-1.":                        false,
		"Done. No longer tracked in ABC-1, it is fixed here.":              false,
	}
	for body, want := range cases {
		if got := acceptsWithoutFix(body); got != want {
			t.Errorf("acceptsWithoutFix(%q) = %t, want %t", body, got, want)
		}
	}
}

func TestReplyReactor_AcceptedAndDeferredResolutionsAreNotRebutted(t *testing.T) {
	r, gh, ledger := respondFixture(ReplyModeRespond, func(_ context.Context, _ ReplyRequest) (ReplyDecision, error) {
		t.Fatal("an acceptance that defers the fix never reaches the model")
		return ReplyDecision{}, nil
	})
	gh.threads["acme/example#7"][1].Body = "Accepted for now: XO-291 hasn't landed yet."
	rep, _ := r.Run(context.Background())
	if len(gh.posted) != 0 || len(gh.reactions) != 1 || rep.Reacted != 1 || ledger.rows[0].Class != "resolution" || ledger.rows[0].DeferredTo != "XO-291" {
		t.Fatalf("posted=%v reactions=%v rep=%+v row=%+v", gh.posted, gh.reactions, rep, ledger.rows[0])
	}
}

func TestClassAsReadFollowsTheModelOnlyBetweenPushbackAndFixClaims(t *testing.T) {
	yes, no := true, false
	cases := []struct {
		scanned    ReplyClass
		reportsFix *bool
		want       ReplyClass
	}{
		{ReplyPushback, &yes, ReplyResolution},
		{ReplyPushback, &no, ReplyPushback},
		{ReplyPushback, nil, ReplyPushback},
		{ReplyResolution, &no, ReplyPushback},
		{ReplyResolution, &yes, ReplyResolution},
		{ReplyResolution, nil, ReplyResolution},
		{ReplyQuestion, &yes, ReplyQuestion},
		{ReplyVerdict, &yes, ReplyVerdict},
		{ReplyOther, &no, ReplyOther},
	}
	for _, c := range cases {
		if got := classAsRead(c.scanned, c.reportsFix); got != c.want {
			t.Errorf("classAsRead(%s, %v) = %s, want %s", c.scanned, c.reportsFix, got, c.want)
		}
	}
}

func TestReplyReactor_AFixReportedInProseIsRecordedAndSettledAsAFix(t *testing.T) {
	yes := true
	var got ReplyRequest
	r, gh, ledger := respondFixture(ReplyModeRespond, func(_ context.Context, req ReplyRequest) (ReplyDecision, error) {
		got = req
		return ReplyDecision{Decision: DecisionConcede, Reply: "Fixed at a.go:12, covered by TestCloseWhileModalOpen.", Cited: []EvidenceRef{{File: "a.go", Line: 12}}, React: true, ReportsFix: &yes}, nil
	})
	gh.threads["acme/example#7"][1].Body = "The close handler returns early while the modal is open now, and the new test covers it."
	rep, err := r.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got.Reply.Class != ReplyPushback || rep.Responded != 1 || len(gh.posted) != 1 || len(gh.reactions) != 1 {
		t.Fatalf("the scan reads prose as pushback and hands it to the model: req=%+v rep=%+v", got.Reply, rep)
	}
	if ledger.rows[0].Class != "resolution" {
		t.Fatalf("the ledger carries the class the model read: %+v", ledger.rows[0])
	}
	if !strings.HasPrefix(gh.posted[0], "Fixed at a.go:12, covered by TestCloseWhileModalOpen.\n") {
		t.Fatalf("the short confirmation is posted as written: %q", gh.posted[0])
	}
	if ledger.states["a.go:1:abc"] != db.PublishedStateFixed || len(ledger.settled) != 0 {
		t.Fatalf("a confirmed fix is fixed, not a stand the author took: states=%v settled=%+v", ledger.states, ledger.settled)
	}
}

func TestReplyReactor_AStandThatOpensLikeAFixClaimIsRecordedAsPushback(t *testing.T) {
	no := false
	r, gh, ledger := respondFixture(ReplyModeRespond, func(_ context.Context, req ReplyRequest) (ReplyDecision, error) {
		if req.Reply.Class != ReplyResolution {
			t.Errorf("the scan reads the opener as a fix claim: %+v", req.Reply)
		}
		return ReplyDecision{Decision: DecisionConcede, Reply: "Keeping the early return is your call; a.go:12 skips the audit line for a nil caller.", Cited: []EvidenceRef{{File: "a.go", Line: 12}}, React: true, ReportsFix: &no}, nil
	})
	gh.threads["acme/example#7"][1].Body = "Good catch on the nil caller, but the early return is what we want here and it stays."
	if _, err := r.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(gh.posted) != 1 || ledger.rows[0].Class != "pushback" || ledger.states["a.go:1:abc"] != db.PublishedStateDismissed || len(ledger.settled) != 1 {
		t.Fatalf("a conceded stand dismisses the finding and is remembered: row=%+v states=%v settled=%+v", ledger.rows[0], ledger.states, ledger.settled)
	}
}

func TestReplyReactor_AResumedStepSettlesByTheRecordedClass(t *testing.T) {
	r, gh, ledger := respondFixture(ReplyModeRespond, func(_ context.Context, _ ReplyRequest) (ReplyDecision, error) {
		t.Fatal("a posted reply is adopted without another model run")
		return ReplyDecision{}, nil
	})
	gh.threads["acme/example#7"][1].Body = "The close handler returns early while the modal is open now, and the new test covers it."
	gh.threads["acme/example#7"] = append(gh.threads["acme/example#7"], ThreadComment{
		ID: 170, InReplyToID: 100, AuthorID: 1, Body: "Fixed at a.go:12.\n\n" + ReplyMarker(101), CreatedAt: time.Date(2026, 9, 9, 18, 0, 0, 0, time.UTC),
	})
	ledger.rows = []db.PublishedReply{{
		RepoOwner: "acme", RepoName: "example", PRNumber: 7, RootCommentID: 100, AuthorCommentID: 101, Fingerprint: "a.go:1:abc", AuthorID: 42,
		Class: "resolution", Action: ReplyActionPending, Decision: DecisionConcede, ReplyBody: "Fixed at a.go:12.", DecisionReact: true,
	}}
	if _, err := r.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if ledger.rows[0].ReplyCommentID != 170 || ledger.states["a.go:1:abc"] != db.PublishedStateFixed || len(ledger.settled) != 0 {
		t.Fatalf("the crash between posting and recording still ends in a fix: row=%+v states=%v settled=%+v", ledger.rows[0], ledger.states, ledger.settled)
	}
}

func TestReplyReactor_FixClaimsAreVerifiedByTheModel(t *testing.T) {
	var got ReplyRequest
	r, gh, ledger := respondFixture(ReplyModeRespond, func(_ context.Context, req ReplyRequest) (ReplyDecision, error) {
		got = req
		return ReplyDecision{Decision: DecisionConcede, Reply: "You're right, handleSetupClose returns early on a.go:12 while the modal is open.", Cited: []EvidenceRef{{File: "a.go", Line: 12}}, React: true}, nil
	})
	gh.threads["acme/example#7"][1].Body = "fixed in 519f006, handleSetupClose bails while isCameraAccessModalOpen"
	rep, _ := r.Run(context.Background())
	if got.Reply.Class != ReplyResolution || rep.Responded != 1 || len(gh.posted) != 1 || len(gh.reactions) != 1 {
		t.Fatalf("a fix claim runs the model and posts its verdict: req=%+v rep=%+v posted=%v reactions=%v", got.Reply, rep, gh.posted, gh.reactions)
	}
	if ledger.states["a.go:1:abc"] != db.PublishedStateFixed {
		t.Fatalf("a conceded fix claim is fixed, so the next summary counts it and a return reopens the thread: states=%v", ledger.states)
	}

	r, gh, ledger = respondFixture(ReplyModeRespond, func(_ context.Context, _ ReplyRequest) (ReplyDecision, error) {
		return ReplyDecision{Decision: DecisionHold, Reply: "a.go:12 still reaches the close path with the modal open; 519f006 only guards the other branch.", Cited: []EvidenceRef{{File: "a.go", Line: 12}}, React: false}, nil
	})
	gh.threads["acme/example#7"][1].Body = "Fixed in 519f006."
	rep, _ = r.Run(context.Background())
	if rep.Responded != 1 || len(gh.posted) != 1 || len(gh.reactions) != 0 || ledger.rows[0].Decision != DecisionHold || ledger.states["a.go:1:abc"] != db.PublishedStateContested {
		t.Fatalf("a refuted fix claim is held without a thumbs-up: rep=%+v posted=%v reactions=%v row=%+v states=%v", rep, gh.posted, gh.reactions, ledger.rows[0], ledger.states)
	}
}

func TestReplyReactor_BudgetExhaustedAbstainsWithAReactionAndContestsTheFinding(t *testing.T) {
	runs := 0
	var outcomes []ReplyOutcome
	r, gh, ledger := respondFixture(ReplyModeRespond, func(_ context.Context, _ ReplyRequest) (ReplyDecision, error) {
		runs++
		return ReplyDecision{Model: "m", DurationMS: 900}, fmt.Errorf("%w: reply: exceeded max-turns (20)", ErrBudgetExhausted)
	})
	r.OnOutcome = func(o ReplyOutcome, err error) {
		if err != nil {
			t.Fatalf("budget exhaustion is not a failed step: %v", err)
		}
		outcomes = append(outcomes, o)
	}
	rep, _ := r.Run(context.Background())
	if runs != 1 || len(gh.posted) != 0 || rep.Abstained != 1 || fmt.Sprint(gh.reactions) != "[101]" {
		t.Fatalf("nothing unverified is posted and the author is acknowledged: runs=%d posted=%q reactions=%v rep=%+v", runs, gh.posted, gh.reactions, rep)
	}
	row := ledger.rows[0]
	if row.Outcome != "abstained" || row.Decision != DecisionAbstain || row.Note != NoteBudgetExhausted || row.Attempts != 1 || row.Action != "reacted" || row.ReplyCommentID != 0 || row.Model != "m" {
		t.Fatalf("row=%+v", row)
	}
	if len(outcomes) != 1 || outcomes[0].Note != NoteBudgetExhausted || outcomes[0].Decision != DecisionAbstain || outcomes[0].Posted || outcomes[0].Model != "m" || outcomes[0].DurationMS != 900 {
		t.Fatalf("outcomes=%+v", outcomes)
	}
	if ledger.states["a.go:1:abc"] != db.PublishedStateContested {
		t.Fatalf("an unverified pushback leaves the finding contested so it is not raised again: states=%v", ledger.states)
	}
	r.Run(context.Background())
	if runs != 1 || len(gh.reactions) != 1 {
		t.Fatalf("the model is not run again: runs=%d reactions=%v", runs, gh.reactions)
	}
}

func TestReplyReactor_LegacyBudgetExhaustedPostsOneFixedNotice(t *testing.T) {
	runs := 0
	var outcomes []ReplyOutcome
	r, gh, ledger := respondFixture(ReplyModeRespond, func(_ context.Context, _ ReplyRequest) (ReplyDecision, error) {
		runs++
		return ReplyDecision{Model: "m", DurationMS: 900}, fmt.Errorf("%w: reply: exceeded max-turns (20)", ErrBudgetExhausted)
	})
	r.Legacy = true
	r.OnOutcome = func(o ReplyOutcome, err error) {
		if err != nil {
			t.Fatalf("budget exhaustion is not a failed step: %v", err)
		}
		outcomes = append(outcomes, o)
	}
	rep, _ := r.Run(context.Background())
	if runs != 1 || len(gh.posted) != 1 || !strings.HasPrefix(gh.posted[0], "PRism could not complete verification") || !strings.HasSuffix(gh.posted[0], ReplyMarker(101)) {
		t.Fatalf("runs=%d posted=%q rep=%+v", runs, gh.posted, rep)
	}
	row := ledger.rows[0]
	if row.Outcome != "posted" || row.Decision != DecisionHold || row.Note != NoteBudgetExhausted || row.Attempts != 1 || row.Action != "observed" || len(gh.reactions) != 0 || row.ReplyCommentID == 0 {
		t.Fatalf("row=%+v reactions=%v", row, gh.reactions)
	}
	if len(outcomes) != 1 || outcomes[0].Note != NoteBudgetExhausted || outcomes[0].Decision != DecisionHold || !outcomes[0].Posted || outcomes[0].Model != "m" || outcomes[0].DurationMS != 900 {
		t.Fatalf("outcomes=%+v", outcomes)
	}
	if row.Model != "m" {
		t.Fatalf("the notice row keeps the model that ran out of budget: row=%+v", row)
	}
	if ledger.states["a.go:1:abc"] != "" {
		t.Fatalf("the notice must not change the finding state")
	}

	r.Run(context.Background())
	if runs != 1 || len(gh.posted) != 1 {
		t.Fatalf("the notice is posted once and the model is not run again: runs=%d posted=%d", runs, len(gh.posted))
	}
}

func TestReplyReactor_BudgetExhaustionOnAQuestionIsRetriedNotNoticed(t *testing.T) {
	runs := 0
	r, gh, ledger := respondFixture(ReplyModeRespond, func(_ context.Context, _ ReplyRequest) (ReplyDecision, error) {
		runs++
		return ReplyDecision{}, fmt.Errorf("%w: exceeded max-turns (20)", ErrBudgetExhausted)
	})
	gh.threads["acme/example#7"][1].Body = "Why does the guard need to run first here?"
	rep, _ := r.Run(context.Background())
	if runs != 1 || len(rep.Errors) != 1 || len(gh.posted) != 0 || ledger.rows[0].Decision != "" || ledger.rows[0].Attempts != 1 {
		t.Fatalf("a question has no claim to hold against: rep=%+v posted=%v row=%+v", rep, gh.posted, ledger.rows[0])
	}
	r.Run(context.Background())
	if runs != 2 || len(gh.posted) != 0 {
		t.Fatalf("the question is retried next cycle: runs=%d posted=%v", runs, gh.posted)
	}
}

func TestReplyReactor_BudgetExhaustedOnAFixClaimIsRetriedNotContested(t *testing.T) {
	runs := 0
	r, gh, ledger := respondFixture(ReplyModeRespond, func(_ context.Context, _ ReplyRequest) (ReplyDecision, error) {
		runs++
		return ReplyDecision{Model: "m"}, fmt.Errorf("%w: wall-clock timeout", ErrBudgetExhausted)
	})
	gh.threads["acme/example#7"][1].Body = "Fixed the race in abc1234 by taking the lock first."
	rep, _ := r.Run(context.Background())
	if runs != 1 || len(rep.Errors) != 1 || len(gh.posted) != 0 || ledger.rows[0].Decision != "" || ledger.states["a.go:1:abc"] != "" {
		t.Fatalf("a fix claim the model could not check keeps the retry path: rep=%+v posted=%v row=%+v states=%v", rep, gh.posted, ledger.rows[0], ledger.states)
	}
	r.Run(context.Background())
	if runs != 2 {
		t.Fatalf("retried next cycle: runs=%d", runs)
	}
}

func TestReplyReactor_LegacyBudgetNoticeIsRenderedAndKeepsNoteAndDeferral(t *testing.T) {
	runs := 0
	var outcomes []ReplyOutcome
	r, gh, ledger := respondFixture(ReplyModeRespond, func(_ context.Context, _ ReplyRequest) (ReplyDecision, error) {
		runs++
		return ReplyDecision{Model: "m"}, fmt.Errorf("%w: exceeded max-turns (20)", ErrBudgetExhausted)
	})
	r.Legacy = true
	r.OnOutcome = func(o ReplyOutcome, _ error) { outcomes = append(outcomes, o) }
	gh.threads["acme/example#7"][1].Body = "Fixed the race in abc1234 by taking the lock first; the cleanup is a follow-up in AUTH-42."
	if _, err := r.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	want := budgetExhaustedReply + " Tracking this against AUTH-42."
	if runs != 1 || len(gh.posted) != 1 || !strings.HasPrefix(gh.posted[0], want+"\n\n") {
		t.Fatalf("runs=%d posted=%q", runs, gh.posted)
	}
	row := ledger.rows[0]
	if row.ReplyBody != want || row.Note != NoteBudgetExhausted || row.DeferredTo != "AUTH-42" || row.Decision != DecisionHold || row.Outcome != "posted" {
		t.Fatalf("row=%+v", row)
	}
	if len(outcomes) != 1 || outcomes[0].Note != NoteBudgetExhausted {
		t.Fatalf("the budget note is not replaced by the renderer's: %+v", outcomes)
	}

	gh.posted, outcomes = nil, nil
	gh.threads["acme/example#7"] = gh.threads["acme/example#7"][:2]
	thread := threadUnder(gh.threads["acme/example#7"], 100)
	ledger.rows = []db.PublishedReply{{RepoOwner: "acme", RepoName: "example", PRNumber: 7, RootCommentID: 100, AuthorCommentID: 101,
		Fingerprint: "a.go:1:abc", Class: "resolution", Action: ReplyActionPending, Decision: DecisionHold, ReplyBody: budgetExhaustedReply,
		Note: NoteBudgetExhausted, DeferredTo: "AUTH-42", DecisionHead: "head1", DecisionThread: threadFingerprint(thread, 1),
		CreatedAt: time.Date(2026, 9, 9, 17, 59, 0, 0, time.UTC)}}
	if _, err := r.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	row = ledger.rows[0]
	if runs != 1 || len(gh.posted) != 1 || !strings.HasPrefix(gh.posted[0], want+"\n\n") || row.ReplyBody != want {
		t.Fatalf("a persisted notice is rendered on resume without rerunning the model: runs=%d posted=%q row=%+v", runs, gh.posted, row)
	}
	if row.Note != NoteBudgetExhausted || row.DeferredTo != "AUTH-42" || outcomes[0].Note != NoteBudgetExhausted {
		t.Fatalf("the write-back must keep the note and the deferral: row=%+v outcomes=%+v", row, outcomes)
	}
}

func TestReplyReactor_StoredLegacyBudgetNoticeBecomesAnAbstainUnderTheCurrentPolicy(t *testing.T) {
	runs := 0
	r, gh, ledger := respondFixture(ReplyModeRespond, func(_ context.Context, _ ReplyRequest) (ReplyDecision, error) {
		runs++
		return ReplyDecision{Decision: DecisionHold, Reply: "Still applies.", Cited: holdCite}, nil
	})
	thread := threadUnder(gh.threads["acme/example#7"], 100)
	ledger.rows = []db.PublishedReply{{RepoOwner: "acme", RepoName: "example", PRNumber: 7, RootCommentID: 100, AuthorCommentID: 101,
		Fingerprint: "a.go:1:abc", Class: "pushback", Action: ReplyActionPending, Decision: DecisionHold, ReplyBody: budgetExhaustedReply,
		Note: NoteBudgetExhausted, DecisionHead: "head1", DecisionThread: threadFingerprint(thread, 1),
		CreatedAt: time.Date(2026, 9, 9, 17, 59, 0, 0, time.UTC)}}
	rep, _ := r.Run(context.Background())
	row := ledger.rows[0]
	if runs != 0 || len(gh.posted) != 0 || rep.Abstained != 1 || row.Decision != DecisionAbstain || row.ReplyBody != "" || row.Outcome != "abstained" || row.Action != "reacted" {
		t.Fatalf("runs=%d posted=%v rep=%+v row=%+v", runs, gh.posted, rep, row)
	}
	if ledger.states["a.go:1:abc"] != db.PublishedStateContested {
		t.Fatalf("states=%v", ledger.states)
	}
}

func TestReplyReactor_LegacyBudgetNoticeResumesAfterAGitHubErrorWithoutRerunningTheModel(t *testing.T) {
	runs := 0
	r, gh, ledger := respondFixture(ReplyModeRespond, func(_ context.Context, _ ReplyRequest) (ReplyDecision, error) {
		runs++
		return ReplyDecision{}, fmt.Errorf("%w: wall-clock timeout", ErrBudgetExhausted)
	})
	r.Legacy = true
	gh.failPostOnce = true
	rep, _ := r.Run(context.Background())
	if len(rep.Errors) != 1 || len(gh.posted) != 0 || ledger.rows[0].Outcome != "" || ledger.rows[0].Note != NoteBudgetExhausted {
		t.Fatalf("first cycle: rep=%+v row=%+v", rep, ledger.rows[0])
	}
	rep, _ = r.Run(context.Background())
	if runs != 1 || len(gh.posted) != 1 || rep.Responded != 1 || ledger.rows[0].Outcome != "posted" {
		t.Fatalf("second cycle: runs=%d posted=%d rep=%+v row=%+v", runs, len(gh.posted), rep, ledger.rows[0])
	}
}

func TestReplyReactor_BudgetExhaustionInShadowModeDoesNotContest(t *testing.T) {
	r, gh, ledger := respondFixture(ReplyModeShadow, func(_ context.Context, _ ReplyRequest) (ReplyDecision, error) {
		return ReplyDecision{}, fmt.Errorf("%w: exceeded max-turns (20)", ErrBudgetExhausted)
	})
	rep, _ := r.Run(context.Background())
	if len(gh.posted) != 0 || rep.Abstained != 1 || ledger.rows[0].Outcome != "abstained" || ledger.rows[0].Note != NoteBudgetExhausted || len(gh.reactions) != 1 || ledger.states["a.go:1:abc"] != "" {
		t.Fatalf("posted=%v rep=%+v row=%+v reactions=%v states=%v", gh.posted, rep, ledger.rows[0], gh.reactions, ledger.states)
	}

	r, gh, ledger = respondFixture(ReplyModeShadow, func(_ context.Context, _ ReplyRequest) (ReplyDecision, error) {
		return ReplyDecision{}, fmt.Errorf("%w: exceeded max-turns (20)", ErrBudgetExhausted)
	})
	r.Legacy = true
	rep, _ = r.Run(context.Background())
	if len(gh.posted) != 0 || rep.Shadowed != 1 || ledger.rows[0].Outcome != "shadowed" || ledger.rows[0].Note != NoteBudgetExhausted || len(gh.reactions) != 1 {
		t.Fatalf("legacy: posted=%v rep=%+v row=%+v reactions=%v", gh.posted, rep, ledger.rows[0], gh.reactions)
	}
}

func TestReplyReactor_BudgetExhaustionDuringShutdownIsNotANotice(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	r, gh, ledger := respondFixture(ReplyModeRespond, func(_ context.Context, _ ReplyRequest) (ReplyDecision, error) {
		cancel()
		return ReplyDecision{}, fmt.Errorf("%w: wall-clock timeout", ErrBudgetExhausted)
	})
	rep, _ := r.Run(ctx)
	if len(rep.Errors) != 1 || len(gh.posted) != 0 || ledger.rows[0].Decision != "" || ledger.rows[0].Attempts != 0 {
		t.Fatalf("rep=%+v posted=%v row=%+v", rep, gh.posted, ledger.rows[0])
	}
}

func TestReplyReactor_OtherFailuresStillResumeWithoutANotice(t *testing.T) {
	r, gh, ledger := respondFixture(ReplyModeRespond, func(_ context.Context, _ ReplyRequest) (ReplyDecision, error) {
		return ReplyDecision{}, fmt.Errorf("reply: clone: 502")
	})
	rep, _ := r.Run(context.Background())
	if len(rep.Errors) != 1 || len(gh.posted) != 0 || ledger.rows[0].Outcome != "" || ledger.rows[0].Decision != "" {
		t.Fatalf("rep=%+v posted=%v row=%+v", rep, gh.posted, ledger.rows[0])
	}
}

func TestTicketKeysAndDeferredTickets(t *testing.T) {
	cases := []struct {
		body     string
		keys     []string
		deferred []string
	}{
		{"Yep, known gap for this PR. Scoped in MSG-3282", []string{"MSG-3282"}, []string{"MSG-3282"}},
		{"Follow-up in AUTH-42 and AUTH-43; the rest lands here.", []string{"AUTH-42", "AUTH-43"}, []string{"AUTH-42", "AUTH-43"}},
		{"Accepted for now: XO-291 hasn't landed yet.", []string{"XO-291"}, []string{"XO-291"}},
		{"Fixed in 9de3bed, see XO-291 for the background.", []string{"XO-291"}, nil},
		{"Renamed `PR-123` to `PR-124` in the fixture; tracked later.", nil, nil},
		{"PR-123 is a follow-up, the UTF-8 and SHA-256 paths are fine.", nil, nil},
		{"tracked in ABC-1, ABC-1 again, and abc-2.", []string{"ABC-1"}, []string{"ABC-1"}},
		{"out of scope, done", nil, nil},
		{"AUTH-42 caused this; unrelated cleanup is tracked later in MSG-1", []string{"AUTH-42", "MSG-1"}, []string{"MSG-1"}},
		{"Fixed, see XO-1 for the background. The rename is a follow-up.", []string{"XO-1"}, nil},
		{"Known gap for this PR.\nMSG-3282 covers it.", []string{"MSG-3282"}, nil},
		{"AUTH-1 caused this. Tracked later in MSG-1 and MSG-2.", []string{"AUTH-1", "MSG-1", "MSG-2"}, []string{"MSG-1", "MSG-2"}},
		{"Addressed; this is not deferred to ABC-1.", []string{"ABC-1"}, nil},
		{"Fixed the issue tracked in AUTH-42.", []string{"AUTH-42"}, nil},
		{"Fixed in 519f006, the rename is tracked in MSG-1.", []string{"MSG-1"}, []string{"MSG-1"}},
		{"Good catch, filed ABC-1.", []string{"ABC-1"}, []string{"ABC-1"}},
		{"Good catch, will fix in ABC-1.", []string{"ABC-1"}, []string{"ABC-1"}},
		{"We'll move to AES-256 and GPT-4 in a follow-up, see X-1 and EC2-1.", nil, nil},
		{"Done. The lock is scoped to the request now, ABC-1 is unrelated.", []string{"ABC-1"}, nil},
		{"AUTH-42 introduced this, cleanup will happen in a follow-up", []string{"AUTH-42"}, nil},
		{"Follow-up in AUTH-42 and AUTH-43, the rest lands here.", []string{"AUTH-42", "AUTH-43"}, []string{"AUTH-42", "AUTH-43"}},
		{"AUTH-42 introduced this and cleanup is tracked in MSG-1", []string{"AUTH-42", "MSG-1"}, []string{"MSG-1"}},
		{"AUTH-42 regression, deferred to MSG-1 and MSG-2 for now", []string{"AUTH-42", "MSG-1", "MSG-2"}, []string{"MSG-1", "MSG-2"}},
	}
	for _, c := range cases {
		if got := ticketKeys(c.body); fmt.Sprint(got) != fmt.Sprint(c.keys) {
			t.Errorf("ticketKeys(%q) = %v, want %v", c.body, got, c.keys)
		}
		if got := DeferredTickets(c.body); fmt.Sprint(got) != fmt.Sprint(c.deferred) {
			t.Errorf("DeferredTickets(%q) = %v, want %v", c.body, got, c.deferred)
		}
	}
}

func TestReplyReactor_DeferralIsRecordedOnTheLedgerRow(t *testing.T) {
	r, gh, ledger := respondFixture(ReplyModeRespond, func(_ context.Context, _ ReplyRequest) (ReplyDecision, error) {
		t.Fatal("an other-class deferral never reaches the model")
		return ReplyDecision{}, nil
	})
	gh.threads["acme/example#7"][1].Body = "Yep, known gap for this PR. Scoped in MSG-3282"
	rep, _ := r.Run(context.Background())
	if len(gh.posted) != 0 || len(gh.reactions) != 1 || rep.Reacted != 1 || ledger.rows[0].Class != "other" || ledger.rows[0].DeferredTo != "MSG-3282" {
		t.Fatalf("posted=%v reactions=%v rep=%+v row=%+v", gh.posted, gh.reactions, rep, ledger.rows[0])
	}

	r, gh, ledger = respondFixture(ReplyModeRespond, func(_ context.Context, _ ReplyRequest) (ReplyDecision, error) {
		return ReplyDecision{Decision: DecisionHold, Reply: "a.go:12 still dereferences it; the auth refactor is out of scope here but the nil check is not.", Cited: []EvidenceRef{{File: "a.go", Line: 12}}}, nil
	})
	gh.threads["acme/example#7"][1].Body = "This belongs to the auth refactor, AUTH-42 and AUTH-43 cover that path."
	r.Run(context.Background())
	if ledger.rows[0].DeferredTo != "" || ledger.rows[0].Outcome != "posted" {
		t.Fatalf("keys the author only mentioned are not a deferral, even under an out-of-scope hold: row=%+v", ledger.rows[0])
	}

	r, gh, ledger = respondFixture(ReplyModeRespond, func(_ context.Context, _ ReplyRequest) (ReplyDecision, error) {
		return ReplyDecision{Decision: DecisionHold, Reply: "The AUTH-42 refactor is out of scope here. a.go:12 still dereferences it.", Cited: []EvidenceRef{{File: "a.go", Line: 12}}}, nil
	})
	gh.threads["acme/example#7"][1].Body = "This belongs to the auth refactor, AUTH-42 and AUTH-43 cover that path."
	r.Run(context.Background())
	if ledger.rows[0].DeferredTo != "AUTH-42" {
		t.Fatalf("a key in our own out-of-scope sentence is recorded: row=%+v", ledger.rows[0])
	}

	r, gh, ledger = respondFixture(ReplyModeRespond, func(_ context.Context, _ ReplyRequest) (ReplyDecision, error) {
		return ReplyDecision{Decision: DecisionHold, Reply: "The AUTH-99 refactor is out of scope here. a.go:12 still dereferences it.", Cited: []EvidenceRef{{File: "a.go", Line: 12}}}, nil
	})
	gh.threads["acme/example#7"][1].Body = "This belongs to the auth refactor, AUTH-42 and AUTH-43 cover that path."
	r.Run(context.Background())
	if ledger.rows[0].DeferredTo != "" || ledger.rows[0].Outcome != "posted" {
		t.Fatalf("a key only the model wrote is not recorded: row=%+v", ledger.rows[0])
	}

	r, gh, ledger = respondFixture(ReplyModeRespond, func(_ context.Context, _ ReplyRequest) (ReplyDecision, error) {
		return ReplyDecision{Decision: DecisionHold, Reply: "This is not out of scope: a.go:12 still dereferences nil.", Cited: []EvidenceRef{{File: "a.go", Line: 12}}}, nil
	})
	gh.threads["acme/example#7"][1].Body = "AUTH-42 introduced this regression, please re-check."
	r.Run(context.Background())
	if ledger.rows[0].DeferredTo != "" {
		t.Fatalf("a negated out-of-scope sentence is not a deferral: row=%+v", ledger.rows[0])
	}

	r, gh, ledger = respondFixture(ReplyModeRespond, func(_ context.Context, _ ReplyRequest) (ReplyDecision, error) {
		return ReplyDecision{Decision: DecisionHold, Reply: "a.go:12 still dereferences it. The cleanup is out of scope here.", Cited: []EvidenceRef{{File: "a.go", Line: 12}}}, nil
	})
	gh.threads["acme/example#7"][1].Body = "AUTH-42 caused this; the cleanup is tracked later in MSG-1 and the nil path is fine."
	r.Run(context.Background())
	if ledger.rows[0].DeferredTo != "MSG-1" {
		t.Fatalf("an out-of-scope hold keeps only the keys the author deferred when there are any: row=%+v", ledger.rows[0])
	}

	r, gh, ledger = respondFixture(ReplyModeRespond, func(_ context.Context, _ ReplyRequest) (ReplyDecision, error) {
		return ReplyDecision{Decision: DecisionHold, Reply: "a.go:12 still reaches here with nil.", Cited: []EvidenceRef{{File: "a.go", Line: 12}}}, nil
	})
	gh.threads["acme/example#7"][1].Body = "The caller in AUTH-42 was supposed to guard this, it does not."
	r.Run(context.Background())
	if ledger.rows[0].DeferredTo != "" {
		t.Fatalf("a key without deferral language or an out-of-scope reply is not a deferral: row=%+v", ledger.rows[0])
	}
}

func TestReplyReactor_RepliesTheModelNeverReachesAreStillAcknowledged(t *testing.T) {
	r, gh, ledger := respondFixture(ReplyModeRespond, func(_ context.Context, _ ReplyRequest) (ReplyDecision, error) {
		return ReplyDecision{}, fmt.Errorf("boom")
	})
	for i := 0; i < 4; i++ {
		r.Run(context.Background())
	}
	if ledger.rows[0].Outcome != "failed" || len(gh.reactions) != 1 || ledger.rows[0].Action != "reacted" {
		t.Fatalf("a failed text step falls back to a thumbs-up: reactions=%v row=%+v", gh.reactions, ledger.rows[0])
	}

	r, gh, ledger = respondFixture(ReplyModeRespond, func(_ context.Context, _ ReplyRequest) (ReplyDecision, error) {
		return ReplyDecision{Decision: DecisionAbstain, React: true}, nil
	})
	r.Run(context.Background())
	if len(gh.reactions) != 1 || ledger.rows[0].Outcome != "abstained" || ledger.rows[0].Action != "reacted" {
		t.Fatalf("an abstain still acknowledges the author: reactions=%v row=%+v", gh.reactions, ledger.rows[0])
	}
}

func TestReplyReactor_ShadowRecordsTheReactionChoiceButStillAcknowledges(t *testing.T) {
	r, gh, ledger := respondFixture(ReplyModeShadow, func(_ context.Context, _ ReplyRequest) (ReplyDecision, error) {
		return ReplyDecision{Decision: DecisionHold, Reply: "Still applies.", Cited: holdCite, React: false}, nil
	})
	rep, _ := r.Run(context.Background())
	if len(gh.reactions) != 1 || len(gh.posted) != 0 || rep.Shadowed != 1 || ledger.rows[0].Action != "reacted" || ledger.rows[0].DecisionReact {
		t.Fatalf("no rebuttal was posted, so the author is acknowledged and the model's choice is kept for review: reactions=%v posted=%d rep=%+v row=%+v", gh.reactions, len(gh.posted), rep, ledger.rows[0])
	}
}

func TestReplyReactor_ResumedHoldKeepsTheModelsNoThumbsUp(t *testing.T) {
	runs := 0
	r, gh, ledger := respondFixture(ReplyModeRespond, func(_ context.Context, _ ReplyRequest) (ReplyDecision, error) {
		runs++
		return ReplyDecision{}, nil
	})
	t0 := time.Date(2026, 9, 9, 17, 59, 0, 0, time.UTC)
	thread := threadUnder(gh.threads["acme/example#7"], 100)
	ledger.rows = []db.PublishedReply{{RepoOwner: "acme", RepoName: "example", PRNumber: 7, RootCommentID: 100, AuthorCommentID: 101,
		Fingerprint: "a.go:1:abc", Class: "pushback", Action: "pending", Decision: DecisionHold, ReplyBody: "Still applies.",
		DecisionReact: false, DecisionHead: "head1", DecisionThread: threadFingerprint(thread, 1), CreatedAt: t0}}
	r.Run(context.Background())
	if runs != 0 || len(gh.posted) != 1 || len(gh.reactions) != 0 || ledger.rows[0].Action != "observed" || ledger.rows[0].Outcome != "posted" {
		t.Fatalf("runs=%d posted=%d reactions=%v row=%+v", runs, len(gh.posted), gh.reactions, ledger.rows[0])
	}
}

func TestReplyReactor_PendingRowIsAcknowledgedWhenTextModeIsTurnedOff(t *testing.T) {
	r, gh, ledger := respondFixture(ReplyModeRespond, func(_ context.Context, _ ReplyRequest) (ReplyDecision, error) {
		return ReplyDecision{}, fmt.Errorf("boom")
	})
	r.Run(context.Background())
	if ledger.rows[0].Action != "pending" {
		t.Fatalf("row=%+v", ledger.rows[0])
	}
	r.Mode = ReplyModeReact
	rep, _ := r.Run(context.Background())
	if len(gh.reactions) != 1 || rep.Reacted != 1 || ledger.rows[0].Action != "reacted" || ledger.rows[0].Outcome != "skipped:mode_changed" {
		t.Fatalf("reactions=%v rep=%+v row=%+v", gh.reactions, rep, ledger.rows[0])
	}
	r.Mode = ReplyModeRespond
	r.Run(context.Background())
	if len(gh.posted) != 0 {
		t.Fatalf("an acknowledged reply must not be rebutted after the mode comes back: posted=%v", gh.posted)
	}
}

func TestReplyReactor_AbstainReadsTheLiveModeBeforeReacting(t *testing.T) {
	live := ReplyModeRespond
	r, gh, ledger := respondFixture(ReplyModeRespond, func(_ context.Context, _ ReplyRequest) (ReplyDecision, error) {
		live = ReplyModeOff
		return ReplyDecision{Decision: DecisionAbstain, React: true}, nil
	})
	r.Live = func() (string, func(string) bool, error) { return live, nil, nil }
	r.Run(context.Background())
	if len(gh.reactions) != 0 || ledger.rows[0].Action != "observed" || ledger.rows[0].Outcome != "abstained" {
		t.Fatalf("a mode turned off during the model run stops the thumbs-up on abstain too: reactions=%v row=%+v", gh.reactions, ledger.rows[0])
	}
}

func TestReplyReactor_ReactionHonoursTheLiveModeReadBeforePosting(t *testing.T) {
	r, gh, ledger := respondFixture(ReplyModeRespond, func(_ context.Context, _ ReplyRequest) (ReplyDecision, error) {
		return ReplyDecision{Decision: DecisionHold, Reply: "Still applies.", Cited: holdCite, React: true}, nil
	})
	r.Live = func() (string, func(string) bool, error) { return ReplyModeOff, nil, nil }
	rep, _ := r.Run(context.Background())
	if len(gh.posted) != 0 || len(gh.reactions) != 0 || rep.TextSkipped["mode_changed"] != 1 || ledger.rows[0].Action != "observed" {
		t.Fatalf("a mode turned off mid-run stops the thumbs-up too: posted=%d reactions=%v rep=%+v row=%+v", len(gh.posted), gh.reactions, rep, ledger.rows[0])
	}
}

func TestReplyReactor_SettledPendingRowIsReportedForTelemetry(t *testing.T) {
	r, _, _ := respondFixture(ReplyModeRespond, func(_ context.Context, _ ReplyRequest) (ReplyDecision, error) {
		return ReplyDecision{}, fmt.Errorf("boom")
	})
	r.Run(context.Background())
	r.Mode = ReplyModeReact
	rep, _ := r.Run(context.Background())
	if len(rep.Handled) != 1 || rep.Handled[0].Action != "reacted" {
		t.Fatalf("handled=%+v", rep.Handled)
	}
}

func TestReplyReactor_ReactionFailureAfterPostResumesWithoutASecondPost(t *testing.T) {
	runs := 0
	r, gh, ledger := respondFixture(ReplyModeRespond, func(_ context.Context, _ ReplyRequest) (ReplyDecision, error) {
		runs++
		return ReplyDecision{Decision: DecisionConcede, Reply: "You're right, a.go:8 guards it. Withdrawn.", Cited: []EvidenceRef{{File: "a.go", Line: 8}}, React: true}, nil
	})
	gh.failReactOnce = true
	rep, _ := r.Run(context.Background())
	if len(gh.posted) != 1 || len(rep.Errors) != 1 || ledger.rows[0].Outcome != "" || ledger.rows[0].ReplyCommentID == 0 {
		t.Fatalf("the post is recorded and the step stays open: posted=%d rep=%+v row=%+v", len(gh.posted), rep, ledger.rows[0])
	}
	rep, _ = r.Run(context.Background())
	if runs != 1 || len(gh.posted) != 1 || len(gh.reactions) != 1 || ledger.rows[0].Outcome != "posted" || ledger.rows[0].Action != "reacted" || ledger.states["a.go:1:abc"] != db.PublishedStateDismissed {
		t.Fatalf("the resume adopts the post, reacts once and applies the concession: runs=%d posted=%d reactions=%v rep=%+v row=%+v", runs, len(gh.posted), gh.reactions, rep, ledger.rows[0])
	}
}

func TestReplyReactor_AdoptionAndIneligibilityRunUnderTheClaim(t *testing.T) {
	r, gh, ledger := respondFixture(ReplyModeRespond, func(_ context.Context, _ ReplyRequest) (ReplyDecision, error) {
		return ReplyDecision{Decision: DecisionHold, Reply: "Still applies.", Cited: holdCite, React: false}, nil
	})
	t0 := time.Date(2026, 9, 9, 17, 59, 0, 0, time.UTC)
	claimed := t0.Add(-time.Minute)
	ledger.rows = []db.PublishedReply{{RepoOwner: "acme", RepoName: "example", PRNumber: 7, RootCommentID: 100, AuthorCommentID: 101,
		Fingerprint: "a.go:1:abc", Class: "pushback", Action: "pending", CreatedAt: t0.Add(-30 * time.Hour), ClaimedBy: "other", ClaimedAt: &claimed}}
	r.Holder = "me"
	rep, _ := r.Run(context.Background())
	if len(gh.reactions) != 0 || ledger.rows[0].Outcome != "" || ledger.rows[0].Action != "pending" || rep.TextSkipped["claimed_elsewhere"] != 1 {
		t.Fatalf("a stale reply held by another instance is not settled here: reactions=%v rep=%+v row=%+v", gh.reactions, rep, ledger.rows[0])
	}
}

func TestReplyReactor_TerminalPendingPostedRebuttalIsNotThumbedUp(t *testing.T) {
	r, gh, ledger := respondFixture(ReplyModeRespond, func(_ context.Context, _ ReplyRequest) (ReplyDecision, error) {
		t.Fatal("a finished row never reaches the model")
		return ReplyDecision{}, nil
	})
	t0 := time.Date(2026, 9, 9, 17, 59, 0, 0, time.UTC)
	ledger.rows = []db.PublishedReply{{RepoOwner: "acme", RepoName: "example", PRNumber: 7, RootCommentID: 100, AuthorCommentID: 101,
		Fingerprint: "a.go:1:abc", Class: "pushback", Action: "pending", Decision: DecisionHold, DecisionReact: false, Outcome: "posted", ReplyCommentID: 900, CreatedAt: t0}}
	r.Run(context.Background())
	if len(gh.reactions) != 0 || ledger.rows[0].Action != "observed" {
		t.Fatalf("reactions=%v row=%+v", gh.reactions, ledger.rows[0])
	}
}

func TestReplyReactor_PostedReplyDropsTheAgreementOpener(t *testing.T) {
	var outcomes []ReplyOutcome
	r, gh, ledger := respondFixture(ReplyModeRespond, func(_ context.Context, _ ReplyRequest) (ReplyDecision, error) {
		return ReplyDecision{Decision: DecisionConcede, Reply: "You're right, the caller on b.go:7 checks for nil before this call. Withdrawn.", Cited: []EvidenceRef{{File: "b.go", Line: 7}}}, nil
	})
	r.OnOutcome = func(o ReplyOutcome, _ error) { outcomes = append(outcomes, o) }
	if _, err := r.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	want := "The caller on b.go:7 checks for nil before this call. Withdrawn."
	if len(gh.posted) != 1 || !strings.HasPrefix(gh.posted[0], want+"\n\n") {
		t.Fatalf("posted=%q", gh.posted)
	}
	if ledger.rows[0].ReplyBody != want || ledger.states["a.go:1:abc"] != db.PublishedStateDismissed {
		t.Errorf("row=%+v states=%v", ledger.rows[0], ledger.states)
	}
	if len(outcomes) != 1 || outcomes[0].Note != "" {
		t.Errorf("a plain dispute carries no note: %+v", outcomes)
	}
}

func TestReplyReactor_ReplyThatIsOnlyAnAgreementFormulaIsNotPosted(t *testing.T) {
	r, gh, ledger := respondFixture(ReplyModeRespond, func(_ context.Context, _ ReplyRequest) (ReplyDecision, error) {
		return ReplyDecision{Decision: DecisionConcede, Reply: "You're right. Agreed.", Cited: []EvidenceRef{{File: "b.go", Line: 7}}}, nil
	})
	rep, err := r.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(gh.posted) != 0 || rep.Abstained != 1 || ledger.rows[0].Decision != DecisionAbstain || ledger.rows[0].ReplyBody != "" {
		t.Fatalf("posted=%v rep=%+v row=%+v", gh.posted, rep, ledger.rows[0])
	}
	if ledger.states["a.go:1:abc"] != "" || len(gh.reactions) != 1 {
		t.Errorf("an unposted concession must not dismiss the finding: states=%v reactions=%v", ledger.states, gh.reactions)
	}
}

func TestReplyReactor_IntentPushbackIsAcknowledgedAndRecordedNotWithdrawn(t *testing.T) {
	var outcomes []ReplyOutcome
	r, gh, ledger := respondFixture(ReplyModeRespond, func(_ context.Context, _ ReplyRequest) (ReplyDecision, error) {
		return ReplyDecision{Decision: DecisionConcede, Cited: []EvidenceRef{{File: "a.go", Line: 12}},
			Reply: "You're right. That is your call. Keeping it means a request with a nil body reaches parse on a.go:12 and the handler returns 500 instead of 400. Withdrawing this."}, nil
	})
	gh.threads["acme/example#7"][1].Body = "I believe this is intentional, callers are trusted here and the value is checked upstream."
	r.OnOutcome = func(o ReplyOutcome, _ error) { outcomes = append(outcomes, o) }
	if _, err := r.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	want := "That is your call. Keeping it means a request with a nil body reaches parse on a.go:12 and the handler returns 500 instead of 400. Should this be noted in the PR description as accepted risk?"
	if len(gh.posted) != 1 || !strings.HasPrefix(gh.posted[0], want+"\n\n") {
		t.Fatalf("posted=%q", gh.posted)
	}
	if ledger.rows[0].Decision != DecisionConcede || ledger.rows[0].ReplyBody != want || ledger.states["a.go:1:abc"] != db.PublishedStateDismissed {
		t.Errorf("row=%+v states=%v", ledger.rows[0], ledger.states)
	}
	if len(outcomes) != 1 || outcomes[0].Note != replytext.NoteIntentAcknowledged {
		t.Errorf("outcomes=%+v", outcomes)
	}
}

func TestReplyReactor_DeferralAsksForTheTicketKey(t *testing.T) {
	r, gh, _ := respondFixture(ReplyModeRespond, func(_ context.Context, _ ReplyRequest) (ReplyDecision, error) {
		return ReplyDecision{Decision: DecisionHold, Reply: "The nil path is introduced here: a.go:12 dereferences req before the guard that b.go:7 used to provide.", Cited: []EvidenceRef{{File: "a.go", Line: 12}}}, nil
	})
	gh.threads["acme/example#7"][1].Body = "Out of scope for this PR, will handle it in a follow-up."
	if _, err := r.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(gh.posted) != 1 || !strings.Contains(gh.posted[0], " "+replytext.TicketAsk+"\n\n") {
		t.Fatalf("posted=%q", gh.posted)
	}
}

func TestReplyReactor_PersistedPreConventionDecisionIsRenderedOnResume(t *testing.T) {
	runs := 0
	var outcomes []ReplyOutcome
	r, gh, ledger := respondFixture(ReplyModeRespond, func(_ context.Context, _ ReplyRequest) (ReplyDecision, error) {
		runs++
		return ReplyDecision{}, fmt.Errorf("must not run: the decision is persisted")
	})
	r.OnOutcome = func(o ReplyOutcome, _ error) { outcomes = append(outcomes, o) }
	gh.threads["acme/example#7"][1].Body = "I believe this is intentional, callers are trusted here and the value is checked upstream."
	seed := func(body string) {
		thread := threadUnder(gh.threads["acme/example#7"], 100)
		ledger.rows = []db.PublishedReply{{RepoOwner: "acme", RepoName: "example", PRNumber: 7, RootCommentID: 100, AuthorCommentID: 101,
			Fingerprint: "a.go:1:abc", Class: "pushback", Action: ReplyActionPending, Decision: DecisionConcede, ReplyBody: body,
			DecisionHead: "head1", DecisionThread: threadFingerprint(thread, 1), CreatedAt: time.Date(2026, 9, 9, 17, 59, 0, 0, time.UTC)}}
	}
	seed("You're right. Trusted callers are your call. A nil body reaches parse on a.go:12 and the handler returns 500. Withdrawing this.")
	if _, err := r.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	want := "Trusted callers are your call. A nil body reaches parse on a.go:12 and the handler returns 500. Should this be noted in the PR description as accepted risk?"
	if runs != 0 || len(gh.posted) != 1 || !strings.HasPrefix(gh.posted[0], want+"\n\n") {
		t.Fatalf("runs=%d posted=%q", runs, gh.posted)
	}
	if len(outcomes) != 1 || outcomes[0].Note != replytext.NoteIntentAcknowledged || outcomes[0].Outcome != "posted" {
		t.Errorf("outcomes=%+v", outcomes)
	}
	if ledger.rows[0].ReplyBody != want || ledger.rows[0].DecisionHead != "head1" {
		t.Errorf("the ledger must hold what was posted: %+v", ledger.rows[0])
	}

	gh.posted, outcomes, ledger.states = nil, nil, nil
	gh.threads["acme/example#7"] = gh.threads["acme/example#7"][:2]
	seed("You're right. Withdrawing this.")
	rep, err := r.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(gh.posted) != 0 || rep.Abstained != 1 || ledger.rows[0].Outcome != "abstained" || ledger.rows[0].Decision != DecisionAbstain || ledger.rows[0].ReplyBody != "" || ledger.states["a.go:1:abc"] != "" {
		t.Errorf("posted=%v rep=%+v row=%+v states=%v", gh.posted, rep, ledger.rows[0], ledger.states)
	}
	if len(outcomes) != 1 || outcomes[0].Decision != DecisionAbstain || outcomes[0].Note != "" {
		t.Errorf("an abstain carries no intent note: %+v", outcomes)
	}

	gh.posted, outcomes, ledger.states = nil, nil, nil
	seed("")
	rep, err = r.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(gh.posted) != 0 || rep.Abstained != 1 || ledger.rows[0].Decision != DecisionAbstain || ledger.rows[0].Outcome != "abstained" || outcomes[0].Decision != DecisionAbstain {
		t.Errorf("an empty persisted body must be written back as an abstain: rep=%+v row=%+v outcomes=%+v", rep, ledger.rows[0], outcomes)
	}
}

func TestReplyReactor_RendererAppendixDoesNotTripTheLengthCap(t *testing.T) {
	paragraph := strings.TrimSpace(strings.Repeat("The over-count is introduced on purrBridge.ts:353 before the drop on PurrMediaExperiences.tsx:68. ", 6))
	if n := len([]rune(paragraph)); n < 560 || n > 600 {
		t.Fatalf("fixture paragraph is %d chars", n)
	}
	r, gh, _ := respondFixture(ReplyModeRespond, func(_ context.Context, _ ReplyRequest) (ReplyDecision, error) {
		return ReplyDecision{Decision: DecisionHold, Reply: paragraph, Cited: []EvidenceRef{{File: "a.go", Line: 12}}}, nil
	})
	gh.threads["acme/example#7"][1].Body = "Out of scope for this PR, will handle it in a follow-up."
	rep, err := r.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(gh.posted) != 1 || !strings.Contains(gh.posted[0], replytext.TicketAsk) || rep.TextSkipped["too_long"] != 0 {
		t.Fatalf("posted=%d rep=%+v", len(gh.posted), rep)
	}
}

func TestReplyReactor_AnswerKeepsItsLeadingYes(t *testing.T) {
	r, gh, _ := respondFixture(ReplyModeRespond, func(_ context.Context, _ ReplyRequest) (ReplyDecision, error) {
		return ReplyDecision{Decision: DecisionAnswer, Reply: "Yes, the guard on a.go:12 runs before the branch.", Cited: []EvidenceRef{{File: "a.go", Line: 12}}, React: true}, nil
	})
	gh.threads["acme/example#7"][1].Body = "Does the guard run first, or should this be a follow-up?"
	if _, err := r.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(gh.posted) != 1 || !strings.HasPrefix(gh.posted[0], "Yes, the guard on a.go:12 runs before the branch.\n\n") {
		t.Fatalf("posted=%q", gh.posted)
	}
}

func TestReplyReactor_FreshDecisionKeepsItsHeadAndCitationsInTheLedger(t *testing.T) {
	r, gh, ledger := respondFixture(ReplyModeRespond, func(_ context.Context, _ ReplyRequest) (ReplyDecision, error) {
		return ReplyDecision{Decision: DecisionConcede, Cited: []EvidenceRef{{File: "a.go", Line: 12}}, Model: "m", DurationMS: 7,
			Reply: "Withdrawing this. You're right, keeping it means a nil body reaches parse on a.go:12 and returns 500."}, nil
	})
	gh.threads["acme/example#7"][1].Body = "I believe this is intentional, callers are trusted here and the value is checked upstream."
	if _, err := r.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	row := ledger.rows[0]
	if len(gh.posted) != 1 || row.ReplyCommentID == 0 || row.DecisionHead != "head1" || row.DecisionThread == "" || !strings.Contains(row.Cited, "a.go") || row.Model != "m" {
		t.Fatalf("the ledger must keep what the decision recorded: posted=%d row=%+v", len(gh.posted), row)
	}
	if !strings.HasPrefix(gh.posted[0], "Keeping it means a nil body reaches parse on a.go:12 and returns 500. Should this") || row.ReplyBody+"\n\n"+ReplyMarker(101) != gh.posted[0] {
		t.Errorf("posted=%q row=%q", gh.posted[0], row.ReplyBody)
	}
}

func TestReplyReactor_TicketAskWrittenByTheModelCountsTowardTheCap(t *testing.T) {
	paragraph := strings.TrimSpace(strings.Repeat("The over-count is introduced on purrBridge.ts:353 before the drop on PurrMediaExperiences.tsx:68. ", 6))
	r, gh, _ := respondFixture(ReplyModeRespond, func(_ context.Context, _ ReplyRequest) (ReplyDecision, error) {
		return ReplyDecision{Decision: DecisionHold, Reply: paragraph + " " + replytext.TicketAsk, Cited: []EvidenceRef{{File: "a.go", Line: 12}}}, nil
	})
	gh.threads["acme/example#7"][1].Body = "Out of scope for this PR, will handle it in a follow-up."
	rep, err := r.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(gh.posted) != 0 || rep.TextSkipped["too_long"] != 1 {
		t.Fatalf("posted=%d rep=%+v", len(gh.posted), rep)
	}
}

func TestReplyReactor_ResumedRenderedDecisionIsCappedWhole(t *testing.T) {
	paragraph := strings.TrimSpace(strings.Repeat("The over-count is introduced on purrBridge.ts:353 before the drop on PurrMediaExperiences.tsx:68. ", 6))
	r, gh, ledger := respondFixture(ReplyModeRespond, func(_ context.Context, _ ReplyRequest) (ReplyDecision, error) {
		return ReplyDecision{}, fmt.Errorf("must not run: the decision is persisted")
	})
	gh.threads["acme/example#7"][1].Body = "Out of scope for this PR, will handle it in a follow-up."
	thread := threadUnder(gh.threads["acme/example#7"], 100)
	ledger.rows = []db.PublishedReply{{RepoOwner: "acme", RepoName: "example", PRNumber: 7, RootCommentID: 100, AuthorCommentID: 101,
		Fingerprint: "a.go:1:abc", Class: "pushback", Action: ReplyActionPending, Decision: DecisionHold, ReplyBody: paragraph + " " + replytext.TicketAsk,
		DecisionHead: "head1", DecisionThread: threadFingerprint(thread, 1), CreatedAt: time.Date(2026, 9, 9, 17, 59, 0, 0, time.UTC)}}
	rep, err := r.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(gh.posted) != 0 || rep.TextSkipped["too_long"] != 1 || ledger.rows[0].ReplyBody != paragraph+" "+replytext.TicketAsk {
		t.Fatalf("posted=%d rep=%+v row=%q", len(gh.posted), rep, ledger.rows[0].ReplyBody)
	}
}

func TestReplyReactor_HoldWithoutACitationAbstainsWithAReaction(t *testing.T) {
	r, gh, ledger := respondFixture(ReplyModeRespond, func(_ context.Context, _ ReplyRequest) (ReplyDecision, error) {
		return ReplyDecision{Decision: DecisionHold, Reply: "The gate is not present at this commit.", React: false}, nil
	})
	rep, _ := r.Run(context.Background())
	row := ledger.rows[0]
	if len(gh.posted) != 0 || rep.Abstained != 1 || row.Decision != DecisionAbstain || row.Outcome != "abstained" || fmt.Sprint(gh.reactions) != "[101]" || ledger.states["a.go:1:abc"] != "" {
		t.Fatalf("posted=%v rep=%+v row=%+v reactions=%v states=%v", gh.posted, rep, row, gh.reactions, ledger.states)
	}

	r, gh, ledger = respondFixture(ReplyModeRespond, func(_ context.Context, _ ReplyRequest) (ReplyDecision, error) {
		return ReplyDecision{Decision: DecisionHold, Reply: "The gate is not present at this commit.", React: false}, nil
	})
	r.Legacy = true
	rep, _ = r.Run(context.Background())
	if len(gh.posted) != 1 || rep.Responded != 1 || ledger.rows[0].Decision != DecisionHold {
		t.Fatalf("legacy posts it: posted=%v rep=%+v", gh.posted, rep)
	}
}

func TestReplyReactor_WithdrawDismissesTheFindingResolvesTheThreadAndSaysSo(t *testing.T) {
	r, gh, ledger := respondFixture(ReplyModeRespond, func(_ context.Context, _ ReplyRequest) (ReplyDecision, error) {
		return ReplyDecision{Decision: DecisionWithdraw, Reply: "Withdrawing this finding: the guard on a.go:8 runs before this call, so the dereference cannot be reached with nil.", Cited: []EvidenceRef{{File: "a.go", Line: 8}}, React: true}, nil
	})
	r.ResolveThreads = true
	gh.threads["acme/example#7"][1].Body = "I believe this is intentional, the caller guards it and the value is never nil here."
	rep, _ := r.Run(context.Background())
	row := ledger.rows[0]
	if rep.Responded != 1 || len(gh.posted) != 1 || !strings.HasPrefix(gh.posted[0], "Withdrawing this finding: the guard on a.go:8") || strings.Contains(gh.posted[0], "accepted risk") {
		t.Fatalf("a withdrawal keeps its withdrawing sentence and asks nothing: rep=%+v posted=%q", rep, gh.posted)
	}
	if row.Decision != DecisionWithdraw || row.Outcome != "posted" || ledger.states["a.go:1:abc"] != db.PublishedStateDismissed || fmt.Sprint(gh.resolved) != "[T100]" || fmt.Sprint(gh.reactions) != "[101]" {
		t.Fatalf("row=%+v states=%v resolved=%v reactions=%v", row, ledger.states, gh.resolved, gh.reactions)
	}

	r, gh, ledger = respondFixture(ReplyModeRespond, func(_ context.Context, _ ReplyRequest) (ReplyDecision, error) {
		return ReplyDecision{Decision: DecisionConcede, Reply: "The guard on a.go:8 runs before this call, so the finding does not apply.", Cited: []EvidenceRef{{File: "a.go", Line: 8}}, React: true}, nil
	})
	r.ResolveThreads = true
	r.Run(context.Background())
	if ledger.states["a.go:1:abc"] != db.PublishedStateDismissed || fmt.Sprint(gh.resolved) != "[T100]" {
		t.Fatalf("a concession resolves the thread too: states=%v resolved=%v", ledger.states, gh.resolved)
	}

	r, gh, ledger = respondFixture(ReplyModeRespond, func(_ context.Context, _ ReplyRequest) (ReplyDecision, error) {
		return ReplyDecision{Decision: DecisionWithdraw, Reply: "Withdrawing this finding: the guard on a.go:8 runs first.", Cited: []EvidenceRef{{File: "a.go", Line: 8}}, React: true}, nil
	})
	r.Run(context.Background())
	if ledger.states["a.go:1:abc"] != db.PublishedStateDismissed || len(gh.posted) != 1 || len(gh.resolved) != 0 {
		t.Fatalf("thread resolution off is a no-op, not an error: states=%v posted=%v resolved=%v", ledger.states, gh.posted, gh.resolved)
	}
}

func TestReplyReactor_AuthorThumbsDownOnTheRootContestsTheFinding(t *testing.T) {
	r, gh, ledger := reactorFixture(ReplyModeReact)
	gh.threads["acme/example#7"][0].ThumbsDown = 2
	gh.given = map[int64][]Reaction{100: {{UserID: 7, Content: "-1"}, {UserID: 42, Content: "-1"}}}
	gh.threads["acme/example#9"][0].ThumbsDown = 1
	gh.given[300] = []Reaction{{UserID: 44, Content: "-1"}}
	rep, err := r.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if rep.Contested != 1 || ledger.states["a.go:1:abc"] != db.PublishedStateContested || ledger.states["c.go:1:abc"] != "" {
		t.Fatalf("only the allowlisted author's thumbs-down counts: rep=%+v states=%v", rep, ledger.states)
	}
	ledger.findings = []db.PublishedFinding{{Fingerprint: "a.go:1:abc", State: db.PublishedStateContested}, {Fingerprint: "c.go:1:abc", State: db.PublishedStateOpen}}
	listed := len(gh.reactionLists)
	rep, _ = r.Run(context.Background())
	if rep.Contested != 0 || len(gh.reactionLists) != listed {
		t.Fatalf("a second scan changes nothing and does not re-list a contested root: rep=%+v listed=%v", rep, gh.reactionLists[listed:])
	}

	r, gh, _ = reactorFixture(ReplyModeReact)
	gh.threads["acme/example#7"][0].ThumbsDown = 1
	gh.failReactions = true
	gh.threads["acme/example#7"] = append(gh.threads["acme/example#7"], ThreadComment{ID: 102, InReplyToID: 100, AuthorID: 42, Body: "Is this still needed?", CreatedAt: time.Date(2026, 9, 9, 17, 2, 0, 0, time.UTC)})
	r.LastScanned = map[string]time.Time{}
	rep, err = r.Run(context.Background())
	if err != nil || len(rep.Errors) != 1 || !strings.Contains(rep.Errors[0], "reactions on 100") || rep.Reacted == 0 {
		t.Fatalf("a reactions error is reported and the scan goes on: err=%v rep=%+v", err, rep)
	}
	if !r.LastScanned["acme/example#7"].IsZero() {
		t.Fatalf("a reactions error keeps the PR unsettled so the thumbs-down is read next scan")
	}

	r, gh, ledger = reactorFixture(ReplyModeReact)
	gh.threads["acme/example#7"][0].ThumbsDown = 1
	gh.given = map[int64][]Reaction{100: {{UserID: 7, Content: "-1"}, {UserID: 42, Content: "+1"}}}
	r.Run(context.Background())
	if ledger.states["a.go:1:abc"] != "" {
		t.Fatalf("someone else's thumbs-down or the author's thumbs-up is not a verdict: states=%v", ledger.states)
	}

	r, gh, ledger = reactorFixture(ReplyModeReact)
	gh.threads["acme/example#7"][0].ThumbsDown = 1
	gh.given = map[int64][]Reaction{100: {{UserID: 42, Content: "-1"}}}
	r.Legacy = true
	r.Run(context.Background())
	if ledger.states["a.go:1:abc"] != "" {
		t.Fatalf("legacy ignores reactions: states=%v", ledger.states)
	}

	for _, mode := range []string{ReplyModeObserve, ReplyModeShadow} {
		r, gh, ledger = reactorFixture(mode)
		gh.threads["acme/example#7"][0].ThumbsDown = 1
		gh.given = map[int64][]Reaction{100: {{UserID: 42, Content: "-1"}}}
		r.Run(context.Background())
		if ledger.states["a.go:1:abc"] != "" {
			t.Fatalf("%s mode changes no finding state: states=%v", mode, ledger.states)
		}
	}
}

func TestReplyReactor_HandsTheModelThePROtherThreadsAndBody(t *testing.T) {
	var got ReplyRequest
	r, gh, ledger := respondFixture(ReplyModeRespond, func(_ context.Context, req ReplyRequest) (ReplyDecision, error) {
		got = req
		return ReplyDecision{Decision: DecisionAbstain}, nil
	})
	t0 := time.Date(2026, 9, 9, 17, 0, 0, 0, time.UTC)
	gh.threads["acme/example#7"] = append(gh.threads["acme/example#7"],
		ThreadComment{ID: 90, AuthorID: 1, Body: FindingMarker("b.go:7:def") + "\n**[MEDIUM] Gate missing in b.go.**", CreatedAt: t0},
		ThreadComment{ID: 91, InReplyToID: 90, AuthorID: 42, Body: "The gate lives in pkg/auth, see policy.go:40.", CreatedAt: t0.Add(time.Minute)},
		ThreadComment{ID: 80, AuthorID: 1, Body: FindingMarker("c.go:2:ghi") + "\n**[LOW] Conceded one.**", CreatedAt: t0},
	)
	ledger.targets[0].Roots = map[int64]string{100: "a.go:1:abc", 90: "b.go:7:def", 80: "c.go:2:ghi"}
	ledger.findings = []db.PublishedFinding{
		{Fingerprint: "b.go:7:def", State: db.PublishedStateContested, Kind: db.PublishedKindFinding, CommentID: 90},
		{Fingerprint: "c.go:2:ghi", State: db.PublishedStateDismissed, Kind: db.PublishedKindFinding, CommentID: 80},
		{Fingerprint: "pkg/auth/policy.go:4:aaa", State: db.PublishedStateOpen, Kind: db.PublishedKindAnnotation, Severity: "medium"},
		{Fingerprint: "pkg/auth/policy.go:9:ccc", State: db.PublishedStateOpen, Kind: db.PublishedKindFinding, Severity: "low"},
		{Fingerprint: "d.go:0:bbb", State: db.PublishedStateDismissed, Kind: db.PublishedKindAnnotation},
		{Fingerprint: "summary", State: db.PublishedStateOpen, Kind: db.PublishedKindSummary},
	}
	r.PR = func(_ context.Context, _, _ string, _ int) (PRState, error) {
		return PRState{Open: true, AuthorID: 42, AuthorLogin: "pilot", HeadSHA: "head1", Body: "The toggle gates every tier by design."}, nil
	}
	r.Run(context.Background())
	if got.PRBody != "The toggle gates every tier by design." {
		t.Fatalf("pr body = %q", got.PRBody)
	}
	if len(got.Siblings) != 1 || got.Siblings[0].Fingerprint != "b.go:7:def" || got.Siblings[0].State != db.PublishedStateContested || got.Siblings[0].Root.ID != 90 || len(got.Siblings[0].Replies) != 1 || got.Siblings[0].Replies[0].ID != 91 {
		t.Fatalf("siblings = %+v", got.Siblings)
	}
	if len(got.Other) != 2 || got.Other[0] != (OtherFinding{Fingerprint: "pkg/auth/policy.go:4:aaa", File: "pkg/auth/policy.go", Line: 40, Severity: "medium", State: db.PublishedStateOpen}) || got.Other[1].Fingerprint != "pkg/auth/policy.go:9:ccc" {
		t.Fatalf("summary-only open findings = %+v", got.Other)
	}

	got = ReplyRequest{}
	r.Legacy = true
	ledger.rows = nil
	r.Run(context.Background())
	if got.Reply.CommentID == 0 || got.PRBody != "" || got.Siblings != nil || got.Other != nil {
		t.Fatalf("legacy hands the model the thread alone: %+v", got)
	}
}

func TestReplyReactor_LegacyPostsAWithdrawAsAConcessionAndResolvesNothing(t *testing.T) {
	r, gh, ledger := respondFixture(ReplyModeRespond, func(_ context.Context, _ ReplyRequest) (ReplyDecision, error) {
		return ReplyDecision{Decision: DecisionWithdraw, Reply: "Withdrawing this finding: the guard on a.go:8 runs before this call, so the dereference cannot be reached with nil.", Cited: []EvidenceRef{{File: "a.go", Line: 8}}, React: true}, nil
	})
	r.Legacy = true
	gh.threads["acme/example#7"][1].Body = "I believe this is intentional, the caller guards it and the value is never nil here."
	r.PR = func(_ context.Context, _, _ string, _ int) (PRState, error) {
		return PRState{Open: true, AuthorID: 42, AuthorLogin: "pilot", HeadSHA: "head1", Body: "**[MEDIUM]** The guard order is by design."}, nil
	}
	rep, _ := r.Run(context.Background())
	if rep.Responded != 1 || len(gh.posted) != 1 || strings.Contains(gh.posted[0], "Withdrawing") {
		t.Fatalf("legacy renders the intent path as before: rep=%+v posted=%q", rep, gh.posted)
	}
	if ledger.rows[0].Decision != DecisionConcede || ledger.states["a.go:1:abc"] != db.PublishedStateDismissed || len(gh.resolved) != 0 {
		t.Fatalf("row=%+v states=%v resolved=%v", ledger.rows[0], ledger.states, gh.resolved)
	}
}

func TestFingerprintAnchor(t *testing.T) {
	for fp, want := range map[string]string{
		"pkg/auth/policy.go:4:aaa": "pkg/auth/policy.go 40",
		"a.go:0:abc":               "a.go 0",
		"C:/x/y.go:12:abc":         "C:/x/y.go 120",
		"summary":                  "summary 0",
	} {
		file, line := fingerprintAnchor(fp)
		if got := fmt.Sprintf("%s %d", file, line); got != want {
			t.Errorf("fingerprintAnchor(%q) = %q, want %q", fp, got, want)
		}
	}
}

// The four wrong_hold cases from the audit, anonymised: three canned
// budget-exhausted holds on correct pushbacks and one uncited rebuttal of an
// intent claim. Under the current policy every one abstains with a reaction;
// a hold is posted only when the model cites a file:line.
func TestReplyReactor_AuditedWrongHoldsAbstainOrCite(t *testing.T) {
	budget := func(_ context.Context, _ ReplyRequest) (ReplyDecision, error) {
		return ReplyDecision{Model: "m"}, fmt.Errorf("%w: wall-clock timeout", ErrBudgetExhausted)
	}
	cases := []struct {
		name     string
		pushback string
		decide   Responder
		posted   int
		state    string
	}{
		{"desync defended, model out of budget",
			"A de-sync is not possible in the existing flow, so the property stays reliant on those two fields as is with that in mind.",
			budget, 0, db.PublishedStateContested},
		{"reconnect scenario denied, model out of budget",
			"That path cannot be hit: a reconnect is only attempted during the initial page load, and at that point no setup dialog has been opened yet.",
			budget, 0, db.PublishedStateContested},
		{"validation scope explained, model out of budget",
			"This validates user submitted data passed from the frontend, which should be in the correct shape, and if it is not the validation should fail. What you describe is existing data in the store being malformed, which does not reach this path.",
			budget, 0, db.PublishedStateContested},
		{"intent claim rebutted without evidence",
			"This toggle should apply to the first tier too, that is the intended rollout.",
			func(_ context.Context, _ ReplyRequest) (ReplyDecision, error) {
				return ReplyDecision{Decision: DecisionHold, Reply: "At this commit the tier function checks only the first toggle, so no such gate is present here.", React: false}, nil
			}, 0, ""},
		{"intent claim rebutted with evidence",
			"This toggle should apply to the first tier too, that is the intended rollout.",
			func(_ context.Context, _ ReplyRequest) (ReplyDecision, error) {
				return ReplyDecision{Decision: DecisionHold, Reply: "The gate on a.go:12 covers the first tier only when the second toggle is on, so the rollout order still matters.", Cited: holdCite, React: false}, nil
			}, 1, db.PublishedStateContested},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r, gh, ledger := respondFixture(ReplyModeRespond, c.decide)
			gh.threads["acme/example#7"][1].Body = c.pushback
			rep, err := r.Run(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			row := ledger.rows[0]
			if len(gh.posted) != c.posted || ledger.states["a.go:1:abc"] != c.state || len(rep.Errors) != 0 {
				t.Fatalf("posted=%q states=%v rep=%+v", gh.posted, ledger.states, rep)
			}
			if c.posted == 0 && (row.Decision != DecisionAbstain || row.Outcome != "abstained" || fmt.Sprint(gh.reactions) != "[101]") {
				t.Fatalf("an unverified claim is acknowledged, not rebutted: row=%+v reactions=%v", row, gh.reactions)
			}
			for _, body := range gh.posted {
				if strings.Contains(body, "could not complete verification") {
					t.Fatalf("the canned notice is gone: %q", body)
				}
			}
		})
	}
}

func TestReplyReactor_ConcessionRefreshesTheSummaryOnce(t *testing.T) {
	r, gh, ledger := respondFixture(ReplyModeRespond, func(_ context.Context, _ ReplyRequest) (ReplyDecision, error) {
		return ReplyDecision{Decision: DecisionConcede, Reply: "You're right, the caller guards it. Withdrawn."}, nil
	})
	var refreshed []string
	r.OnDismissed = func(_ context.Context, owner, repo string, number int) {
		refreshed = append(refreshed, fmt.Sprintf("%s/%s#%d", owner, repo, number))
	}
	r.Run(context.Background())
	if len(gh.posted) != 1 || ledger.states["a.go:1:abc"] != db.PublishedStateDismissed {
		t.Fatalf("precondition: concession posted and recorded; posted=%v states=%v", gh.posted, ledger.states)
	}
	if fmt.Sprint(refreshed) != "[acme/example#7]" {
		t.Fatalf("the summary refresh runs once for the PR after the row is dismissed: %v", refreshed)
	}
}

func TestReplyReactor_HoldDoesNotRefreshTheSummary(t *testing.T) {
	r, _, _ := respondFixture(ReplyModeRespond, func(_ context.Context, _ ReplyRequest) (ReplyDecision, error) {
		return ReplyDecision{Decision: DecisionHold, Reply: "Line 12 reaches here with nil.", Cited: []EvidenceRef{{File: "a.go", Line: 12}}}, nil
	})
	called := 0
	r.OnDismissed = func(context.Context, string, string, int) { called++ }
	r.Run(context.Background())
	if called != 0 {
		t.Fatalf("a hold dismisses nothing, so nothing refreshes: %d", called)
	}
}

func TestReplyReactor_SkipsMutedPRsWithoutListingThem(t *testing.T) {
	r, gh, ledger := reactorFixture("react")
	r.Muted = func(_ context.Context, _, _ string, number int, _ int64) (bool, error) { return number == 7, nil }
	rep, err := r.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if rep.PRsSkipped["muted"] != 1 || rep.PRsScanned != 0 || len(gh.listed) != 0 || len(ledger.rows) != 0 {
		t.Fatalf("a muted PR is neither listed nor reacted to: skipped=%v scanned=%d listed=%v rows=%d", rep.PRsSkipped, rep.PRsScanned, gh.listed, len(ledger.rows))
	}
}

// externalThreadFixture is a PR where Greptile raised a point the author
// answered after PRism's last round: nothing of PRism's is in the thread.
func externalThreadFixture(authorReply string, withdrawn bool) (*ReplyReactor, *fakeReplyGH, *fakeReplyLedger) {
	r, gh, ledger := respondFixture(ReplyModeReact, nil)
	t0 := r.Now()
	thread := []ThreadComment{
		{ID: 300, AuthorID: 9, Author: "greptile-apps[bot]", Path: "store/models.py", Line: 241, Body: "**Older buyers get wrong badges**\n\n`record_fanclub_bulk` reads buyers only from `purchaser_id`, even when the read switch is off, so older purchases with a null `purchaser_id` are missed.", CreatedAt: t0.Add(-30 * time.Minute)},
		{ID: 301, InReplyToID: 300, AuthorID: 42, Author: "pilot", Path: "store/models.py", Line: 241, Body: authorReply, CreatedAt: t0.Add(-20 * time.Minute)},
	}
	if withdrawn {
		thread = append(thread, ThreadComment{ID: 302, InReplyToID: 300, AuthorID: 9, Author: "greptile-apps[bot]", Path: "store/models.py", Line: 241, Body: "Understood, no change is needed here; withdrawing the finding.", CreatedAt: t0.Add(-19 * time.Minute)})
	}
	gh.threads["acme/example#7"] = append(gh.threads["acme/example#7"][:1], thread...)
	return r, gh, ledger
}

func TestReplyReactor_ScanRemembersAWithdrawnExternalThreadTheAuthorAnswered(t *testing.T) {
	r, _, ledger := externalThreadFixture("Not an issue, the purchaser_id backfill is complete in prod and new rows get it on save.", true)
	if _, err := r.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(ledger.settled) != 1 {
		t.Fatalf("settled = %+v", ledger.settled)
	}
	if p := ledger.settled[0]; p.CommentID != 300 || p.Source != db.SettledSourceWithdrawn || p.Author != "pilot" || p.File != "store/models.py" || !strings.Contains(p.Subjects, "purchaser_id") || !strings.Contains(p.Reason, "backfill") {
		t.Fatalf("settled point = %+v", p)
	}
	if _, err := r.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(ledger.settled) != 1 {
		t.Fatalf("a thread is recorded once: %+v", ledger.settled)
	}
}

func TestReplyReactor_ScanRemembersAResolvedExternalThreadOnlyWhenTheAuthorStoodByTheCode(t *testing.T) {
	r, gh, ledger := externalThreadFixture("Fixed in a82796ac.", false)
	gh.resolvedRoots = map[int64]bool{300: true}
	if _, err := r.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(ledger.settled) != 0 {
		t.Fatalf("a fix the author resolved is not a settlement: %+v", ledger.settled)
	}

	r, gh, ledger = externalThreadFixture("This is intentional, the read switch is already on in prod.", false)
	gh.resolvedRoots = map[int64]bool{300: true}
	if _, err := r.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(ledger.settled) != 1 || ledger.settled[0].Source != db.SettledSourceResolved {
		t.Fatalf("settled = %+v", ledger.settled)
	}

	r, gh, ledger = externalThreadFixture("This is intentional, the read switch is already on in prod.", false)
	r.CrossPRSettled = false
	gh.resolvedRoots = map[int64]bool{300: true}
	if _, err := r.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(ledger.settled) != 0 {
		t.Fatalf("the kill switch stops recording: %+v", ledger.settled)
	}
}

func TestReplyReactor_LegacyConcededFixClaimDismissesWithoutASettledPoint(t *testing.T) {
	r, gh, ledger := respondFixture(ReplyModeRespond, func(_ context.Context, _ ReplyRequest) (ReplyDecision, error) {
		return ReplyDecision{Decision: DecisionConcede, Reply: "Confirmed fixed.", React: true}, nil
	})
	r.Legacy = true
	gh.threads["acme/example#7"][1].Body = "Fixed in a82796ac, the guard now runs before the deref."
	if _, err := r.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if ledger.states["a.go:1:abc"] != db.PublishedStateDismissed || len(ledger.settled) != 0 {
		t.Fatalf("a conceded fix is dismissed under legacy but never remembered as a stand: states=%v settled=%+v", ledger.states, ledger.settled)
	}
}
