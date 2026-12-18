package publisher

import (
	"context"
	"errors"
	"fmt"
	"log"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"pr-review-server/db"
	"pr-review-server/pkg/reviewer/payload"
)

type ReviewCommentInput struct {
	Path      string
	Line      int
	StartLine int
	Body      string
}

type IssueComment struct {
	ID   int64
	Body string
}

type GitHub interface {
	CreateReview(ctx context.Context, owner, repo string, number int, commitSHA, body string, comments []ReviewCommentInput) (int64, []int64, error)
	CreateIssueComment(ctx context.Context, owner, repo string, number int, body string) (int64, error)
	EditIssueComment(ctx context.Context, owner, repo string, commentID int64, body string) error
	ListIssueComments(ctx context.Context, owner, repo string, number int) ([]IssueComment, error)
}

// ThreadReplier is the optional slice of GitHub the ledger policy uses to
// speak inside a thread it already owns (a reopen or a severity change) or
// matched (the one delta reply under another reviewer's root). A GitHub
// without it changes the ledger silently.
type ThreadReplier interface {
	PostReply(ctx context.Context, owner, repo string, number int, rootCommentID int64, body string) (int64, error)
}

// ReviewComment is one review comment on the PR as the publisher re-lists
// them right before it posts, so a reviewer who commented seconds earlier is
// reconciled against instead of duplicated.
type ReviewComment struct {
	ID                int64
	Author            string
	Body              string
	Path              string
	Line              int
	StartLine         int
	OriginalLine      int
	OriginalStartLine int
	InReplyToID       int64
	CreatedAt         time.Time
}

// ReviewCommentLister is the optional slice of GitHub that lists the PR's
// review comments. With it the ledger policy refreshes Round.External
// immediately before CreateReview; without it the round's own listing is
// what it reconciles against.
type ReviewCommentLister interface {
	ListReviewComments(ctx context.Context, owner, repo string, number int) ([]ReviewComment, error)
}

type Ledger interface {
	UpsertPublishedFinding(*db.PublishedFinding) error
	GetPublishedFindingsForPR(owner, repo string, number int) ([]db.PublishedFinding, error)
}

// ReplyLister is the optional slice of the ledger that lists the author's
// replies on a PR, so the summary can mark findings the author disputed.
type ReplyLister interface {
	ListPublishedRepliesForPR(owner, repo string, number int) ([]db.PublishedReply, error)
}

type Publisher struct {
	GH     GitHub
	Ledger Ledger
	Policy Policy
	Now    func() time.Time
	// DuplicateShadow (PUBLISH_JEV_DUPLICATE_SHADOW), when set, has Jev read
	// each inline comment a round posts against the comments already on the
	// pull request and logs the ones it takes for duplicates. Log only.
	DuplicateShadow DuplicateAsker
}

type Report struct {
	SummaryCommentID int64
	ReviewID         int64
	InlinePosted     int
	Annotations      int
	StillOpen        int
	Fixed            int
	Confidence       int
	Hygiene          Hygiene
	// HunksUnknown counts absent open rows kept open because the compare
	// to their last-seen head carried no hunks at all. A compare that has
	// hunks but none for the cited file also keeps the row open, uncounted.
	HunksUnknown int
	// Reopened counts fixed rows that came back; ThreadReplies the in-thread
	// notes posted for reopens and severity changes (and for fixes under
	// Policy.ResolveNotes), ThreadReplyFailures the ones GitHub rejected.
	// Ledger policy only.
	Reopened            int
	ThreadReplies       int
	ThreadReplyFailures int
	// ThreadsResolved and ThreadsUnresolved count the GitHub threads the round
	// closed on a fix and reopened on a return; ThreadResolveFailures the
	// calls GitHub rejected or the threads it did not list.
	ThreadsResolved       int
	ThreadsUnresolved     int
	ThreadResolveFailures int
	// SettledOnGitHub counts open findings whose thread someone resolved on
	// GitHub, which the round settled instead of listing.
	SettledOnGitHub int
	// ExternalMatched counts the findings this round matched to another
	// reviewer's root instead of posting; ExternalReplies the delta replies
	// posted under those roots, ExternalReplyFailures the ones GitHub
	// rejected.
	ExternalMatched       int
	ExternalReplies       int
	ExternalReplyFailures int
	// Held lists the findings the output hygiene gate kept off GitHub this
	// round, with the reason (see HoldReason).
	Held []HeldFinding
	// Refuted counts the posted findings the repo-evidence verifier refuted
	// this round: each got a withdrawal reply, its thread resolved and its
	// row dismissed, and none counts as fixed.
	Refuted int
	// ExternalSettled counts the findings matched to another reviewer's
	// resolved thread and dropped without a link or a reply; SettledDropped
	// the findings that restated one of PRism's own settled rows from
	// elsewhere; BodyCovered the folded notes the pull request body already
	// stated.
	ExternalSettled int
	SettledDropped  int
	BodyCovered     int
	// CrossPRSettled counts the findings dropped this round because the
	// author settled their point on an earlier pull request of the repo,
	// or in another reviewer's thread on this one.
	CrossPRSettled int
	// Decisions is what the round did with each finding it was handed,
	// keyed by the finding's own id (before ledger aliasing). Ledger
	// policy only; nil otherwise.
	Decisions *Decisions
}

type LineageDecision struct {
	FindingID string `json:"finding_id"`
	LineageID string `json:"lineage_id,omitempty"`
	Action    string `json:"action"`
	Reason    string `json:"reason,omitempty"`
	CommentID int64  `json:"comment_id,omitempty"`
}

// Decisions splits a round's findings by outcome for the HTML report.
// Dropped holds the findings that reached no surface this round (settled,
// deduped against a terminal row or another reviewer's thread, covered by
// the PR body); Inline the ones that have an inline thread.
type Decisions struct {
	Dropped map[string]bool
	Inline  map[string]bool
	// Unbacked are held or refuted findings whose earlier thread is still open.
	Unbacked  map[string]bool
	ByLineage map[string]LineageDecision
}

const summaryFingerprint = "summary"

// ErrHeadAlreadyPublished is returned by Publish when the summary row already
// records a completed round for the head; a re-run of the same commit (API or
// legacy trigger) would otherwise repost and resolve rows with no code change.
var ErrHeadAlreadyPublished = errors.New("publisher: head already published")

// ErrSummaryMoved is returned by RefreshSummary when a newer round rewrote
// the summary while the refresh was being built; the refresh is dropped so it
// cannot overwrite the newer round's summary with a stale one.
var ErrSummaryMoved = errors.New("publisher: summary moved to a newer round during refresh")

// HeadPublished reports whether a publication round for head completed. The
// summary row is written after the inline comments, so its LastSeenSHA names
// the last head that was published in full.
func HeadPublished(previous []db.PublishedFinding, head string) bool {
	if head == "" {
		return false
	}
	for _, row := range previous {
		if row.Kind == db.PublishedKindSummary && strings.EqualFold(row.LastSeenSHA, head) {
			return true
		}
	}
	return false
}

func (p *Publisher) now() time.Time {
	if p.Now != nil {
		return p.Now()
	}
	return time.Now()
}

// Publish posts one review round. The ledger decision table (see doc.go) is
// the default; Policy.LegacyLedger selects the pre-memory publisher.
func (p *Publisher) Publish(ctx context.Context, r Round) (Report, error) {
	// The guard reads the ledger afresh even when the caller supplied rows,
	// so a round that completed since the caller loaded them is seen.
	if r.Previous == nil || !p.Policy.RepublishSameCommit {
		prev, err := p.Ledger.GetPublishedFindingsForPR(r.Owner, r.Repo, r.Number)
		if err != nil {
			return Report{}, fmt.Errorf("load published findings: %w", err)
		}
		if !p.Policy.RepublishSameCommit && HeadPublished(prev, r.HeadSHA) {
			return Report{}, ErrHeadAlreadyPublished
		}
		if r.Previous == nil {
			r.Previous = prev
		}
	}
	r.authorDisputed = p.authorDisputed(r)
	if p.Policy.LegacyLedger {
		return p.publishLegacy(ctx, r)
	}
	return p.publishLedger(ctx, r)
}

func (p *Publisher) publishLegacy(ctx context.Context, r Round) (Report, error) {
	var summaryRow *db.PublishedFinding
	published := map[string]*db.PublishedFinding{}
	for i := range r.Previous {
		row := &r.Previous[i]
		switch row.Kind {
		case db.PublishedKindSummary:
			summaryRow = row
		case db.PublishedKindFinding, db.PublishedKindAnnotation:
			if row.State == db.PublishedStateOpen {
				published[row.Fingerprint] = row
			}
		}
	}
	prior := priorRows(r.Previous)
	r.Findings = WithoutDismissed(r.Findings, r.Previous)
	r.LegacyTitles = p.Policy.LegacyTitles
	r.LegacyClamp = p.Policy.LegacyClamp
	r.SupportBar = p.Policy.SupportBar
	r.InlineMinSeverity = p.Policy.InlineMinSeverity
	if r.RoundNumber == 0 {
		r.RoundNumber = 1
		if summaryRow != nil {
			r.RoundNumber = summaryRow.Rounds + 1
		}
	}
	alreadyPublished := make(map[string]bool, len(published))
	for id, row := range published {
		if row.Kind == db.PublishedKindFinding {
			alreadyPublished[id] = true
		}
	}

	var rep Report
	held, refuted := p.holdFindings(&r, &rep, func(id string) bool {
		row, ok := published[id]
		return ok && row.CommentID != 0 && row.State == db.PublishedStateOpen
	})
	// The legacy ledger has no withdrawal; a refuted root stays open and
	// listed, since its thread is still open on GitHub.
	r.Findings = append(r.Findings, sortedFindings(refuted)...)
	selectFindings := r.Findings
	if p.Policy.SupportBar {
		selectFindings, r.reanchored = Reanchor(r.Findings, r.AddedLines, r.Hunks, r.Commentable)
	}
	sel := Select(selectFindings, alreadyPublished, r.Commentable, p.Policy.forRound(r.Previous, stillReported(r.Findings, held, published)))
	r.ShowUnverified = p.Policy.ShowUnverified
	// The counts see a held finding as present but not shown: absence by
	// the gate is not a fix, and the summary never announces what it lists
	// nowhere.
	r.held = make(map[string]bool, len(held))
	for id := range held {
		r.held[id] = true
	}
	d := r.diff()
	r.transitions = &d
	rep.InlinePosted, rep.Annotations, rep.StillOpen, rep.Fixed = len(sel.Inline), len(sel.Annotations), d.StillOpen, d.Fixed
	rep.Confidence = Confidence(r.backed(r.Findings), r.RequiredCheckViolated)
	now := p.now()

	postedThisRound, err := p.postInline(ctx, r, sel, prior, now, &rep, nil)
	if err != nil {
		return rep, err
	}

	if r.InlineComments == nil {
		r.InlineComments = map[string]int64{}
	}
	for id, row := range published {
		if row.Kind == db.PublishedKindFinding && row.CommentID != 0 {
			r.InlineComments[id] = row.CommentID
		}
	}
	for id, cid := range postedThisRound {
		r.InlineComments[id] = cid
	}

	summaryLedger, err := p.writeSummary(ctx, r, sel, summaryRow, now, &rep)
	if err != nil {
		return rep, err
	}

	written := map[string]bool{}
	for _, f := range sel.Inline {
		written[f.ID] = true
	}
	for _, f := range sel.Annotations {
		if written[f.ID] {
			continue
		}
		row := &db.PublishedFinding{
			RepoOwner: r.Owner, RepoName: r.Repo, PRNumber: r.Number,
			Kind: db.PublishedKindAnnotation, Fingerprint: f.ID,
			SourceTag: r.sourceTag(f.ID), Severity: f.Severity,
			ReviewedSHA: r.HeadSHA, LastSeenSHA: r.HeadSHA,
			State: db.PublishedStateOpen, PublishedAt: now, Line: f.Line,
			RunID: r.RunID, LineageID: f.LineageID,
		}
		if prev, ok := published[f.ID]; ok {
			// A finding already posted inline keeps its comment; an annotation
			// row just advances its last-seen sha.
			row.Kind, row.ReviewedSHA, row.PublishedAt = prev.Kind, prev.ReviewedSHA, prev.PublishedAt
			row.CommentID, row.ReviewID, row.ThreadNodeID = prev.CommentID, prev.ReviewID, prev.ThreadNodeID
			if prev.RunID != "" {
				row.RunID = prev.RunID
			}
			if prev.LineageID != "" {
				row.LineageID = prev.LineageID
			}
		}
		if err := p.Ledger.UpsertPublishedFinding(row); err != nil {
			return rep, fmt.Errorf("record annotation %s: %w", f.ID, err)
		}
		rep.Hygiene.noteWritten(f, prior[f.ID])
		written[f.ID] = true
	}

	present := map[string]bool{}
	for id := range held {
		present[id] = true
	}
	for _, f := range r.activeClaims() {
		present[f.ID] = true
		row, ok := published[f.ID]
		if !ok || written[f.ID] || row.LastSeenSHA == r.HeadSHA {
			continue
		}
		refreshed := *row
		refreshed.LastSeenSHA = r.HeadSHA
		// W1-1 will clamp severity per the ledger; until then the row follows
		// the latest assertion, so an escalation is counted once.
		if severityRank(f.Severity) > severityRank(row.Severity) {
			refreshed.Severity = f.Severity
		}
		if err := p.Ledger.UpsertPublishedFinding(&refreshed); err != nil {
			return rep, fmt.Errorf("refresh finding %s: %w", f.ID, err)
		}
		rep.Hygiene.noteWritten(f, row)
	}
	for id, row := range published {
		if written[id] || present[id] {
			continue
		}
		resolved := *row
		resolved.State = db.PublishedStateResolved
		if err := p.Ledger.UpsertPublishedFinding(&resolved); err != nil {
			return rep, fmt.Errorf("resolve finding %s: %w", id, err)
		}
		rep.Hygiene.noteResolved(row, r.HeadSHA, r.changedFilesSince(row.LastSeenSHA))
	}
	// Written last: HeadPublished reads this row as proof the round completed.
	if err := p.Ledger.UpsertPublishedFinding(summaryLedger); err != nil {
		return rep, fmt.Errorf("record summary comment: %w", err)
	}
	return rep, nil
}

// postInline creates the review that carries this round's inline comments
// and records one open finding row per comment, noting the hygiene of each
// post against the row the ledger held before. It returns the comment id
// each posted finding received. With a thread index the new rows also get
// the node id of the thread each comment opened.
func (p *Publisher) postInline(ctx context.Context, r Round, sel Selection, prior map[string]*db.PublishedFinding, now time.Time, rep *Report, threads *threadIndex) (map[string]int64, error) {
	postedThisRound := map[string]int64{}
	if len(sel.Inline) == 0 {
		return postedThisRound, nil
	}
	inputs := make([]ReviewCommentInput, 0, len(sel.Inline))
	for _, f := range sel.Inline {
		var start, line int
		var placed bool
		if r.reanchored[f.ID] {
			line = f.Line
		} else {
			start, line, placed = anchorInline(f, r.Commentable[f.File])
		}
		body := renderInline(f, r.sourceTag(f.ID), r.AgentLinkBase, r.BadgeBaseURL, r.SettleFooter, r.LegacyTitles, r.LegacyClamp)
		if !placed {
			body = demoteSuggestions(body)
		}
		inputs = append(inputs, ReviewCommentInput{Path: f.File, Line: line, StartLine: start, Body: body})
	}
	reviewID, commentIDs, err := p.GH.CreateReview(ctx, r.Owner, r.Repo, r.Number, r.HeadSHA, "", inputs)
	if err != nil {
		return postedThisRound, fmt.Errorf("create review: %w", err)
	}
	rep.ReviewID = reviewID
	if threads != nil {
		threads.reload(ctx)
	}
	for i, f := range sel.Inline {
		var commentID int64
		if i < len(commentIDs) {
			commentID = commentIDs[i]
		}
		postedThisRound[f.ID] = commentID
		provenance := ""
		if p.Policy.SupportBar && isCheckedFirstPass(f) {
			provenance = f.Provenance
		}
		if err := p.Ledger.UpsertPublishedFinding(&db.PublishedFinding{
			RepoOwner: r.Owner, RepoName: r.Repo, PRNumber: r.Number,
			Kind: db.PublishedKindFinding, Fingerprint: f.ID,
			SourceTag: r.sourceTag(f.ID), Severity: f.Severity,
			ReviewedSHA: r.HeadSHA, LastSeenSHA: r.HeadSHA,
			CommentID: commentID, ReviewID: reviewID, ThreadNodeID: threads.nodeIDOf(ctx, commentID),
			State: db.PublishedStateOpen, PublishedAt: now, Line: f.Line,
			CommentText: f.Comment, FindingKind: findingKindOf(f), Subjects: subjectsColumn(f),
			RunID: r.RunID, LineageID: f.LineageID, Provenance: provenance,
		}); err != nil {
			return postedThisRound, fmt.Errorf("record finding %s: %w", f.ID, err)
		}
		// Notes follow the ledger write: a post whose row failed is a publish
		// error, and the retry counts it when it reposts.
		rep.Hygiene.notePosted(f, prior[f.ID])
		rep.Hygiene.noteWritten(f, prior[f.ID])
	}
	return postedThisRound, nil
}

// writeSummary renders the sticky summary, edits the existing comment (found
// through the ledger or its marker) or creates it, and returns the summary
// row for this round. The caller writes that row after every other ledger
// write: HeadPublished reads it as proof the round completed.
func (p *Publisher) writeSummary(ctx context.Context, r Round, sel Selection, summaryRow *db.PublishedFinding, now time.Time, rep *Report) (*db.PublishedFinding, error) {
	summary, d := renderSummary(r, sel)
	if r.RoundNumber > 1 && rep != nil {
		rep.StillOpen, rep.Fixed = d.StillOpen, d.Fixed
	}
	summaryLedger := &db.PublishedFinding{
		RepoOwner: r.Owner, RepoName: r.Repo, PRNumber: r.Number,
		Kind: db.PublishedKindSummary, Fingerprint: summaryFingerprint,
		ReviewedSHA: r.HeadSHA, LastSeenSHA: r.HeadSHA, Rounds: r.RoundNumber,
		State: db.PublishedStateOpen, PublishedAt: now,
	}
	summaryCommentID := int64(0)
	if summaryRow != nil {
		summaryCommentID = summaryRow.CommentID
		summaryLedger.ReviewedSHA = summaryRow.ReviewedSHA
	} else if existing, err := p.GH.ListIssueComments(ctx, r.Owner, r.Repo, r.Number); err == nil {
		for _, c := range existing {
			if strings.Contains(c.Body, SummaryMarker) {
				summaryCommentID = c.ID
				break
			}
		}
	}
	if summaryCommentID != 0 {
		if err := p.GH.EditIssueComment(ctx, r.Owner, r.Repo, summaryCommentID, summary); err != nil {
			if !isNotFound(err) {
				return nil, fmt.Errorf("edit summary comment: %w", err)
			}
			summaryCommentID = 0
		}
	}
	if summaryCommentID == 0 {
		id, err := p.GH.CreateIssueComment(ctx, r.Owner, r.Repo, r.Number, summary)
		if err != nil {
			return nil, fmt.Errorf("create summary comment: %w", err)
		}
		summaryCommentID = id
	}
	rep.SummaryCommentID = summaryCommentID
	summaryLedger.CommentID = summaryCommentID
	return summaryLedger, nil
}

// RefreshSummary re-renders the sticky summary from the round the ledger last
// published, posting and recording nothing else. The reply path calls it after
// a concession so the summary stops listing the conceded finding at once
// instead of at the next push. The round is the one BuildPublishRound makes
// from the stored payload of the published head; the ledger supplies the
// round number, the inline links and the new / still open split, and the
// fixed count is carried over from the summary as it stands.
func (p *Publisher) RefreshSummary(ctx context.Context, r Round) error {
	if r.Previous == nil {
		prev, err := p.Ledger.GetPublishedFindingsForPR(r.Owner, r.Repo, r.Number)
		if err != nil {
			return fmt.Errorf("load published findings: %w", err)
		}
		r.Previous = prev
	}
	r.authorDisputed = p.authorDisputed(r)
	var summaryRow *db.PublishedFinding
	for i := range r.Previous {
		if r.Previous[i].Kind == db.PublishedKindSummary {
			summaryRow = &r.Previous[i]
		}
	}
	if summaryRow == nil || summaryRow.CommentID == 0 {
		return nil
	}
	if r.HeadSHA == "" {
		r.HeadSHA = summaryRow.LastSeenSHA
	}
	r.RoundNumber = summaryRow.Rounds
	rows := priorRows(r.Previous)
	p.aliasToLedger(&r, rows)
	// The same passes as the round, so a restatement the round dropped
	// without a row of its own stays out of the re-rendered summary.
	var threads *threadIndex
	if p.Policy.NoteReconcile {
		threads = newThreadIndex(p.GH, p.Policy, r.Owner, r.Repo, r.Number)
	}
	rememberExternal(ctx, &r, rows, threads, p.Policy.NoteReconcile)
	rememberSettled(&r, rows)
	if p.Policy.NoteReconcile && p.Policy.ExternalReconcile {
		r.Findings = withoutSettledNotes(ctx, r, rows, threads, p.Policy)
	}
	if p.Policy.SettledAlias {
		r.Findings, _ = withoutSettled(r, rows)
	}
	// A thread resolved on GitHub is settled at the next round; until then
	// the refresh keeps it out of the list and the counts. Without the
	// reconcile listing the refresh makes no thread call and leaves it.
	for _, row := range rows {
		if row.State == db.PublishedStateOpen && resolvedOnGitHub(ctx, threads, row) {
			r.Findings = withoutID(r.Findings, row.Fingerprint)
		}
	}
	// A refresh writes no row; the match only keeps the finding out and
	// names the earlier thread until the next round records it.
	p.withoutSettledElsewhere(&r, rows, p.now())
	if p.Policy.BodyCheck {
		r.Findings, _ = withoutBodyCovered(r, rows)
	}
	r.Findings = withoutConceded(WithoutDismissed(r.Findings, r.Previous), r.Previous)
	r.LegacyTitles = p.Policy.LegacyTitles
	r.LegacyClamp = p.Policy.LegacyClamp
	r.ShowUnverified = p.Policy.ShowUnverified
	r.SupportBar = p.Policy.SupportBar
	r.InlineMinSeverity = p.Policy.InlineMinSeverity
	if r.InlineComments == nil {
		r.InlineComments = map[string]int64{}
	}
	for _, row := range r.Previous {
		if row.Kind == db.PublishedKindFinding && row.CommentID != 0 {
			r.InlineComments[row.Fingerprint] = row.CommentID
		}
	}
	existing, err := p.GH.ListIssueComments(ctx, r.Owner, r.Repo, r.Number)
	if err != nil {
		return fmt.Errorf("read summary comment: %w", err)
	}
	found, current := false, ""
	var priorDiff roundDiff
	hasPriorDiff := false
	for _, c := range existing {
		if c.ID == summaryRow.CommentID {
			found, current = true, c.Body
			priorDiff, hasPriorDiff = parseSinceLastReview(c.Body)
		}
	}
	if !found {
		return nil
	}
	_, refuted := p.holdFindings(&r, nil, func(id string) bool {
		row, ok := rows[id]
		return ok && row.CommentID != 0 && row.State == db.PublishedStateOpen
	})
	// A refresh makes no transition, so a root the verifier refuted stays
	// listed until a round withdraws it.
	r.Findings = append(r.Findings, sortedFindings(refuted)...)
	for i := range r.Findings {
		if row, ok := rows[r.Findings[i].ID]; ok && row.State == db.PublishedStateOpen && row.Severity != "" {
			r.Findings[i].Severity = row.Severity
		}
	}
	d := r.ledgerTransitions()
	if hasPriorDiff && d.New+d.StillOpen == len(r.currentFindings()) && priorDiff.New+priorDiff.StillOpen == d.New+d.StillOpen {
		d.New, d.StillOpen = priorDiff.New, priorDiff.StillOpen
	}
	r.fixedRows = fixedInRound(r.Previous, r.RoundNumber)
	d.Fixed = len(r.fixedRows)
	if d.Fixed == 0 {
		// Rows fixed before fixed rows recorded their round (and legacy
		// resolved rows) cannot be named; keep the count the summary showed.
		d.Fixed = priorDiff.Fixed
	}
	r.transitions = &d
	body := RenderSummary(r, Selection{})
	if RenderHygieneEnabled() && sameBody(body, current) {
		return nil
	}
	if moved, err := p.summaryMoved(r, summaryRow); err != nil {
		return err
	} else if moved {
		return ErrSummaryMoved
	}
	return p.GH.EditIssueComment(ctx, r.Owner, r.Repo, summaryRow.CommentID, body)
}

// sameBody compares a rendered summary with the one GitHub shows, which
// comes back with its line endings and trailing whitespace normalised.
func sameBody(rendered, current string) bool {
	norm := func(s string) string {
		return strings.TrimSpace(strings.ReplaceAll(s, "\r\n", "\n"))
	}
	return norm(rendered) == norm(current)
}

// holdFindings applies the output hygiene gate (HoldReason) to the round:
// a held finding leaves r.Findings, is recorded on the report when there is
// one, and is returned so the ledger policy can keep its row alive. The
// gate runs after aliasing, so a held finding that restates a posted root
// keeps that root open instead of reading as fixed. A finding whose thread
// is already open on GitHub (threadOpen) has nothing to hold: it stays in
// the round so the summary lists and counts it as still open, unless the
// verifier refuted it; such a finding leaves the round too and is returned
// apart, so the ledger policy can withdraw it.
func (p *Publisher) holdFindings(r *Round, rep *Report, threadOpen func(id string) bool) (held, refuted map[string]payload.Finding) {
	held, refuted = map[string]payload.Finding{}, map[string]payload.Finding{}
	kept := make([]payload.Finding, 0, len(r.Findings))
	for _, f := range r.Findings {
		reason := HoldReason(f, p.Policy)
		open := threadOpen != nil && threadOpen(f.ID)
		if open && reason != "" {
			if r.unbacked == nil {
				r.unbacked = map[string]bool{}
			}
			r.unbacked[f.ID] = true
		}
		if open && reason == HoldVerifierDrop {
			refuted[f.ID] = f
			continue
		}
		if reason == "" || open {
			kept = append(kept, f)
			continue
		}
		held[f.ID] = f
		if rep != nil {
			rep.Held = append(rep.Held, HeldFinding{ID: f.ID, File: f.File, Line: f.Line, Reason: reason})
			rep.Hygiene.noteHeld(f, reason)
		}
	}
	r.Findings = kept
	return held, refuted
}

// sortedFindings lists a map's findings by id, so a round reads the same
// whatever order the map yields.
func sortedFindings(m map[string]payload.Finding) []payload.Finding {
	out := make([]payload.Finding, 0, len(m))
	for _, f := range m {
		out = append(out, f)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

func (p *Publisher) summaryMoved(r Round, built *db.PublishedFinding) (bool, error) {
	rows, err := p.Ledger.GetPublishedFindingsForPR(r.Owner, r.Repo, r.Number)
	if err != nil {
		return false, fmt.Errorf("reload published findings: %w", err)
	}
	for _, row := range rows {
		if row.Kind == db.PublishedKindSummary {
			return row.Rounds != built.Rounds || !strings.EqualFold(row.LastSeenSHA, built.LastSeenSHA), nil
		}
	}
	return true, nil
}

// ledgerTransitions splits the shown findings the way the round diff did:
// findings first published at this head are new, older open rows are still
// open, and a folded note first posted at this head is neither.
// Fixed rows are not in the ledger as a per-round fact, so it stays 0 here.
func (r Round) ledgerTransitions() roundDiff {
	current := map[string]bool{}
	for _, f := range r.currentFindings() {
		current[f.ID] = true
	}
	var d roundDiff
	for _, row := range r.Previous {
		if (row.Kind != db.PublishedKindFinding && row.Kind != db.PublishedKindAnnotation) || row.State != db.PublishedStateOpen || !current[row.Fingerprint] {
			continue
		}
		if strings.EqualFold(row.ReviewedSHA, r.HeadSHA) {
			d.New++
		} else {
			d.StillOpen++
		}
	}
	return d
}

var sinceLastReviewRe = regexp.MustCompile(`\*\*Since last review:\*\* (\d+) new · (\d+) still open · (\d+) fixed`)

func parseSinceLastReview(body string) (roundDiff, bool) {
	m := sinceLastReviewRe.FindStringSubmatch(body)
	if m == nil {
		return roundDiff{}, false
	}
	n, _ := strconv.Atoi(m[1])
	s, _ := strconv.Atoi(m[2])
	f, _ := strconv.Atoi(m[3])
	return roundDiff{New: n, StillOpen: s, Fixed: f}, true
}

// WithoutDismissed drops findings the ledger records as settled by exact
// fingerprint: dismissed, contested or external rows. The ledger policy
// applies the same rule after aliasing (see doc.go); this exact form serves
// the legacy publisher and the dashboard's confidence score.
func WithoutDismissed(findings []payload.Finding, previous []db.PublishedFinding) []payload.Finding {
	dismissed := map[string]bool{}
	for _, row := range previous {
		if terminalState(row.State) && (row.Kind == db.PublishedKindFinding || row.Kind == db.PublishedKindAnnotation) {
			dismissed[row.Fingerprint] = true
		}
	}
	if len(dismissed) == 0 {
		return findings
	}
	kept := make([]payload.Finding, 0, len(findings))
	for _, f := range findings {
		if !dismissed[f.ID] {
			kept = append(kept, f)
		}
	}
	return kept
}

// withoutConceded drops findings whose row a conceded fix claim marked
// fixed, so a refresh stops listing them as the reply path resolves their
// thread; the next round counts the fix.
func withoutConceded(findings []payload.Finding, previous []db.PublishedFinding) []payload.Finding {
	fixed := map[string]bool{}
	for _, row := range previous {
		if fixedState(row.State) && (row.Kind == db.PublishedKindFinding || row.Kind == db.PublishedKindAnnotation) {
			fixed[row.Fingerprint] = true
		}
	}
	if len(fixed) == 0 {
		return findings
	}
	kept := make([]payload.Finding, 0, len(findings))
	for _, f := range findings {
		if !fixed[f.ID] {
			kept = append(kept, f)
		}
	}
	return kept
}

func isNotFound(err error) bool {
	return err != nil && strings.Contains(err.Error(), "404")
}

// fixedInRound are the finding rows a round moved to fixed, by a fix or by a
// concession the round recorded.
func fixedInRound(rows []db.PublishedFinding, round int) []db.PublishedFinding {
	var out []db.PublishedFinding
	for _, row := range rows {
		if row.State == db.PublishedStateFixed && row.Rounds == round && round > 0 && isFindingRow(&row) {
			out = append(out, row)
		}
	}
	return out
}

// authorDisputed is the fingerprints of CRITICAL findings the author ruled
// on in a reply, or the reply model conceded or withdrew. The marker is
// cosmetic, so a read error only drops it.
func (p *Publisher) authorDisputed(r Round) map[string]bool {
	lister, ok := p.Ledger.(ReplyLister)
	if !ok {
		return nil
	}
	replies, err := lister.ListPublishedRepliesForPR(r.Owner, r.Repo, r.Number)
	if err != nil {
		log.Printf("[PUBLISH] WARN: %s/%s#%d: list author replies: %v", r.Owner, r.Repo, r.Number, err)
		return nil
	}
	critical := map[string]bool{}
	for _, row := range r.Previous {
		if isFindingRow(&row) && criticalRow(row) {
			critical[row.Fingerprint] = true
		}
	}
	var out map[string]bool
	for _, reply := range replies {
		if reply.Outcome != OutcomeDisputedVerdict && !(critical[reply.Fingerprint] && concededPushback(reply)) {
			continue
		}
		if out == nil {
			out = map[string]bool{}
		}
		out[reply.Fingerprint] = true
	}
	return out
}

// concededPushback reports whether a posted reply conceded or withdrew a
// finding other than by accepting a fix claim.
func concededPushback(reply db.PublishedReply) bool {
	return reply.Outcome == "posted" && (reply.Decision == DecisionConcede || reply.Decision == DecisionWithdraw) && reply.Class != string(ReplyResolution)
}
