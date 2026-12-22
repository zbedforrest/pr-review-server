package poller

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"pr-review-server/db"
	"pr-review-server/gcs"
	"pr-review-server/github"
	"pr-review-server/pkg/health"
	"pr-review-server/pkg/jev"
	"pr-review-server/pkg/publisher"
	"pr-review-server/pkg/reviewer/payload"
	"pr-review-server/pkg/reviewer/reconcile"
	"pr-review-server/pkg/reviewer/runconfig"
)

// GitHub publication is gated per PR author so the pilot can widen team by
// team from the settings API without a deploy. "*" enables everyone.
const (
	SettingPublishEnabledAuthors    = "publish_enabled_authors"
	settingPublishInlineCap         = "publish_inline_cap"
	settingPublishInlinePRCap       = "publish_inline_pr_cap"
	settingPublishInlineMinSeverity = "publish_inline_min_severity"
	settingPublishShowUnverified    = "publish_show_unverified"
)

// publishTargetReady decides whether a finished review may be posted: the PR
// must be open and not a draft (benchmark replays review merged PRs, and a
// bot comment on unfinished work is noise) and its head must still be the reviewed commit
// (a newer push gets its own review; posting the old one would anchor
// comments to lines that just changed).
func publishTargetReady(state string, draft bool, headSHA, reviewedSHA string) (bool, string) {
	if !strings.EqualFold(state, "open") {
		return false, "pull request is not open"
	}
	if draft {
		return false, "pull request is a draft"
	}
	if headSHA == "" || !strings.EqualFold(headSHA, reviewedSHA) {
		return false, "pull request head moved past the reviewed commit"
	}
	return true, ""
}

// BuildPublishRound assembles everything the publisher needs from the review
// sidecar plus what is already on the PR: every other reviewer's root
// thread is parsed for the publisher to reconcile against so nothing is
// posted twice, and the file patches bound which lines may take an inline
// comment.
func BuildPublishRound(pr github.PullRequest, pl payload.Payload, comments []github.ReviewCommentInfo, patches map[string]string, previous []db.PublishedFinding, baseURL string) publisher.Round {
	return BuildPublishRoundWith(pr, pl, comments, patches, previous, baseURL, publisher.DefaultPolicy())
}

// BuildPublishRoundWith is BuildPublishRound under an explicit policy. The
// legacy policy aliases reworded findings here, against GitHub's comments;
// the ledger policy hands those comments to the publisher, which aliases
// against the ledger itself. With ExternalReconcile off, only Greptile roots
// are parsed and a match tags the finding instead of suppressing it.
func BuildPublishRoundWith(pr github.PullRequest, pl payload.Payload, comments []github.ReviewCommentInfo, patches map[string]string, previous []db.PublishedFinding, baseURL string, pol publisher.Policy) publisher.Round {
	// Only active claims reach GitHub, so only they take part in aliasing and
	// reconciliation; an inactive record with first-pass wording must not
	// steal a prior comment's identity from the agent finding it merged into.
	active := make([]payload.Finding, 0, len(pl.Findings))
	for _, f := range pl.Findings {
		if f.Active || pl.SchemaVersion != payload.CurrentSchemaVersion {
			active = append(active, f)
		}
	}
	pl.Findings = active

	external := make([]reconcile.ExternalComment, 0, len(comments))
	for _, c := range comments {
		external = append(external, reconcile.ExternalComment{
			ID: c.ID, Author: c.Author, Body: c.Body, Path: c.Path,
			Line: c.Line, StartLine: c.StartLine, OriginalLine: c.OriginalLine, OriginalStartLine: c.OriginalStartLine,
			InReplyToID: c.InReplyToID, CreatedAt: c.CreatedAt,
		})
	}
	// Re-reviews reword findings; restatements of comments PRism already posted
	// keep their published identity so they are neither reposted nor counted
	// as new and fixed.
	ledgerCommentIDs := make(map[int64]bool, len(previous))
	for _, row := range previous {
		if row.CommentID != 0 {
			ledgerCommentIDs[row.CommentID] = true
		}
	}
	own := reconcile.ParseOwnComments(external, ledgerCommentIDs)
	ownAuthors := map[string]bool{}
	for _, c := range external {
		if ledgerCommentIDs[c.ID] {
			ownAuthors[c.Author] = true
		}
	}
	inlineComments := map[string]int64{}
	priorComments := make(map[string]publisher.PriorComment, len(own))
	rootFinding := make(map[int64]string, len(own))
	for _, o := range own {
		inlineComments[o.FindingID] = o.CommentID
		priorComments[o.FindingID] = publisher.PriorComment{StartLine: o.StartLine, Line: o.Line, Text: o.Text}
		rootFinding[o.CommentID] = o.FindingID
	}
	// PRism's own replies in a thread (concessions, verifications) name the
	// code they accept; the settled-point alias reads them with the root.
	// The marker alone is not ownership (a quote-reply copies it): the
	// author must have posted one of the ledger's roots.
	for _, c := range external {
		id, ok := rootFinding[c.InReplyToID]
		if !ok || !ownAuthors[c.Author] || !reconcile.IsOwnReply(c.Body) {
			continue
		}
		prior := priorComments[id]
		prior.OwnReplies = append(prior.OwnReplies, c.Body)
		priorComments[id] = prior
	}
	if pol.LegacyLedger {
		aliases := reconcile.AliasPriorLegacy(pl.Findings, own)
		for i := range pl.Findings {
			if prior, ok := aliases[pl.Findings[i].ID]; ok {
				pl.Findings[i].ID = prior
			}
		}
	}

	// The Greptile reconcile still runs beside the external roots: a finding
	// that restates a Greptile root but misses the external bar keeps its
	// source tag, and the publisher drops a Greptile-only point once a row
	// claims that root.
	var externalRoots []reconcile.ExternalFinding
	if pol.ExternalReconcile && !pol.LegacyLedger {
		externalRoots = reconcile.ParseExternalComments(external, ledgerCommentIDs)
	}
	tags := map[string]string{}
	var greptileOnly []publisher.GreptileOnlyRef
	res := reconcile.Reconcile(pl.Findings, reconcile.ParseGreptileComments(external))
	for _, t := range res.Findings {
		if t.SourceTag != reconcile.SourceTagPrismOnly {
			tags[t.Finding.ID] = t.SourceTag
		}
	}
	for _, g := range res.GreptileOnly {
		greptileOnly = append(greptileOnly, publisher.GreptileOnlyRef{
			Title: g.Title, File: g.File, Line: g.StartLine, Severity: g.Severity, CommentID: g.CommentID,
		})
	}
	commentable := make(map[string]map[int]bool, len(patches))
	addedLines := make(map[string]map[int]bool, len(patches))
	hunks := make(map[string][]publisher.Hunk, len(patches))
	for file, patch := range patches {
		commentable[file] = publisher.CommentableLines(patch)
		addedLines[file] = publisher.ChangedLines(patch)
		hunks[file] = publisher.ParseHunks(patch)
	}

	r := publisher.Round{
		Owner: pr.Owner, Repo: pr.Repo, Number: pr.Number, HeadSHA: pr.CommitSHA, Author: pr.Author,
		Findings:        pl.Findings,
		SourceTags:      tags,
		GreptileOnly:    greptileOnly,
		External:        externalRoots,
		ExternalThreads: reconcile.BuildExternalThreads(external, externalRoots, pr.Author),
		Previous:        previous,
		Commentable:     commentable,
		AddedLines:      addedLines,
		Hunks:           hunks,
		InlineComments:  inlineComments,
		PriorComments:   priorComments,

		RequiredCheckViolated: pl.RequiredChecks != nil && pl.RequiredChecks.Violated > 0,
		ProfileFooter:         profileFooter(pl.ReviewRun),
		Scope:                 pl.Scope,
	}
	if base := strings.TrimRight(baseURL, "/"); base != "" {
		r.AgentLinkBase = fmt.Sprintf("%s/go/agent?o=%s&r=%s&n=%d", base, pr.Owner, pr.Repo, pr.Number)
		r.BadgeBaseURL = base + "/badge"
		r.DashboardURL = reportLink(base, pr)
	}
	return r
}

// ReportLinkPinnedEnv switches the summary's "Full report" link back to the
// PR's latest review ("false", "0", "off", "no"); on by default.
const ReportLinkPinnedEnv = "REPORT_LINK_PINNED"

// reportLink points the summary at the report of the head it was posted
// for, on the page route: that file outlives the PR row (closed PRs, new
// heads) and signed-out readers get the login page instead of a bare 401.
func reportLink(base string, pr github.PullRequest) string {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(ReportLinkPinnedEnv))) {
	case "false", "0", "off", "no":
	default:
		if pr.CommitSHA != "" {
			return base + "/reviews/" + url.PathEscape(gcs.ReviewFileName(pr.Owner, pr.Repo, pr.Number, pr.CommitSHA))
		}
	}
	return fmt.Sprintf("%s/api/review/%s/%s/%d?format=html", base, pr.Owner, pr.Repo, pr.Number)
}

// optOutURL is the dashboard anchor where an author leaves the comment pilot.
func optOutURL(baseURL string) string {
	if base := strings.TrimRight(baseURL, "/"); base != "" {
		return base + "/#prism-comments"
	}
	return ""
}

// liveRound is the round for anything that reaches GitHub, the posting path
// and the summary refresh alike, so both render the same settle footer and
// the same daily-cap footer.
func (p *Poller) liveRound(pr github.PullRequest, pl payload.Payload, comments []github.ReviewCommentInfo, patches map[string]string, previous []db.PublishedFinding, pol publisher.Policy) publisher.Round {
	round := BuildPublishRoundWith(pr, pl, comments, patches, previous, p.cfg.BaseURL, pol)
	if p.spansEnabled() && pl.ReviewRun != nil {
		round.RunID = pl.ReviewRun.RunID
	}
	round.SettleFooter = p.settleFooter()
	round.PushesCapped = p.pushesCapped(pr.Owner, pr.Repo, pr.Number, time.Now().UTC())
	return round
}

// settleFooter is the footer for a live round, filled by liveRound because
// BuildPublishRound has no settings: off under the kill switch, and with
// the settle sentence only in respond mode, the one mode where an author's
// reply is answered on the thread.
func (p *Poller) settleFooter() string {
	if p.cfg.DisableSettleFooter {
		return ""
	}
	mode, _ := p.db.GetSetting(settingPublishReplyMode)
	return publisher.SettleFooter(optOutURL(p.cfg.BaseURL), strings.EqualFold(strings.TrimSpace(mode), publisher.ReplyModeRespond))
}

// profileFooter derives the summary footer's attribution from the sidecar's
// run info: nothing for an exact full run or a legacy sidecar, otherwise the
// profile name, marked custom when the label recorded any deviation.
func profileFooter(run *payload.ReviewRunInfo) string {
	if run == nil || run.Profile == "" {
		return ""
	}
	custom := strings.HasPrefix(run.ProfileLabel, "Custom")
	if run.Profile == runconfig.ProfileFull && !custom {
		return ""
	}
	footer := "PRism " + runconfig.ProfileLabel(run.Profile)
	if custom {
		footer += " (custom)"
	}
	return footer
}

// ghPublishAdapter bridges the concrete GitHub client to the publisher's
// interface; the two packages keep separate input structs to avoid a cycle.
type ghPublishAdapter struct{ c *github.Client }

var (
	_ publisher.ThreadResolver      = ghPublishAdapter{}
	_ publisher.ReviewCommentLister = ghPublishAdapter{}
)

func (a ghPublishAdapter) CreateReview(ctx context.Context, owner, repo string, number int, commitSHA, body string, comments []publisher.ReviewCommentInput) (int64, []int64, error) {
	inputs := make([]github.ReviewCommentInput, len(comments))
	for i, c := range comments {
		inputs[i] = github.ReviewCommentInput{Path: c.Path, Line: c.Line, StartLine: c.StartLine, Body: c.Body}
	}
	return a.c.CreateReview(ctx, owner, repo, number, commitSHA, body, inputs)
}

func (a ghPublishAdapter) CreateIssueComment(ctx context.Context, owner, repo string, number int, body string) (int64, error) {
	return a.c.CreateIssueComment(ctx, owner, repo, number, body)
}

func (a ghPublishAdapter) EditIssueComment(ctx context.Context, owner, repo string, commentID int64, body string) error {
	return a.c.EditIssueComment(ctx, owner, repo, commentID, body)
}

func (a ghPublishAdapter) PostReply(ctx context.Context, owner, repo string, number int, rootCommentID int64, body string) (int64, error) {
	return a.c.CreateReviewCommentReply(ctx, owner, repo, number, rootCommentID, body)
}

func (a ghPublishAdapter) ListReviewThreads(ctx context.Context, owner, repo string, number int) ([]publisher.ReviewThread, error) {
	return listReviewThreads(ctx, a.c, owner, repo, number)
}

func (a ghPublishAdapter) ResolveThread(ctx context.Context, owner, repo, threadNodeID string) error {
	return a.c.ResolveThread(ctx, owner, repo, threadNodeID)
}

func (a ghPublishAdapter) UnresolveThread(ctx context.Context, owner, repo, threadNodeID string) error {
	return a.c.UnresolveThread(ctx, owner, repo, threadNodeID)
}

func listReviewThreads(ctx context.Context, c *github.Client, owner, repo string, number int) ([]publisher.ReviewThread, error) {
	infos, err := c.ListReviewThreads(ctx, owner, repo, number)
	if err != nil {
		return nil, err
	}
	out := make([]publisher.ReviewThread, len(infos))
	for i, t := range infos {
		out[i] = publisher.ReviewThread{NodeID: t.NodeID, RootCommentID: t.RootCommentID, Resolved: t.Resolved, Outdated: t.Outdated, ResolvedByUser: t.ResolvedByUser, ResolvedBy: t.ResolvedBy}
	}
	return out, nil
}

func (a ghPublishAdapter) ListReviewComments(ctx context.Context, owner, repo string, number int) ([]publisher.ReviewComment, error) {
	infos, err := a.c.ListReviewComments(ctx, owner, repo, number)
	if err != nil {
		return nil, err
	}
	out := make([]publisher.ReviewComment, len(infos))
	for i, c := range infos {
		out[i] = publisher.ReviewComment{ID: c.ID, Author: c.Author, Body: c.Body, Path: c.Path, Line: c.Line, StartLine: c.StartLine, OriginalLine: c.OriginalLine, OriginalStartLine: c.OriginalStartLine, InReplyToID: c.InReplyToID, CreatedAt: c.CreatedAt}
	}
	return out, nil
}

func (a ghPublishAdapter) ListIssueComments(ctx context.Context, owner, repo string, number int) ([]publisher.IssueComment, error) {
	infos, err := a.c.ListIssueComments(ctx, owner, repo, number)
	if err != nil {
		return nil, err
	}
	out := make([]publisher.IssueComment, len(infos))
	for i, c := range infos {
		out[i] = publisher.IssueComment{ID: c.ID, Body: c.Body}
	}
	return out, nil
}

func (p *Poller) publishPolicy() publisher.Policy {
	pol := publisher.DefaultPolicy()
	pol.LegacyLedger = p.legacyLedger
	pol.ResolveThreads = !p.threadsOff
	pol.ExternalReconcile = !p.externalOff
	pol.SettledAlias = !p.settledAliasOff
	pol.NoteReconcile = !p.noteReconcileOff
	pol.NoteSentenceMatch = !p.sentenceMatchOff
	pol.BodyCheck = p.bodyCheckOn
	pol.CrossPRSettled = !p.crossPRSettledOff
	if v, err := p.db.GetSetting(settingPublishInlineCap); err == nil {
		if n, convErr := strconv.Atoi(strings.TrimSpace(v)); convErr == nil && n >= 0 {
			pol.InlineCap = n
		}
	}
	if v, err := p.db.GetSetting(settingPublishInlinePRCap); err == nil {
		if n, convErr := strconv.Atoi(strings.TrimSpace(v)); convErr == nil && n >= 0 {
			pol.InlinePRCap = n
		}
	}
	if v, err := p.db.GetSetting(settingPublishInlineMinSeverity); err == nil && strings.TrimSpace(v) != "" {
		pol.InlineMinSeverity = strings.ToLower(strings.TrimSpace(v))
	}
	if v, err := p.db.GetSetting(settingPublishShowUnverified); err == nil {
		if b, convErr := strconv.ParseBool(strings.TrimSpace(v)); convErr == nil {
			pol.ShowUnverified = b
		}
	}
	if p.cfg != nil {
		pol.LegacyTitles = p.cfg.PublishLegacyTitles
		pol.RepublishSameCommit = p.cfg.PublishRepublishSameCommit
		if p.cfg.PublishNoInlinePRBudget {
			pol.InlinePRCap = 0
		}
		pol.PriorIDAlias = !p.cfg.PublishNoPriorIDAlias
		pol.ResolveNotes = p.cfg.PublishResolveNotes
		pol.FixedByFile = p.cfg.PublishFixedByFile
		pol.LegacyStatusNotes = p.cfg.PublishLegacyStatusNotes
		pol.LegacyClamp = p.cfg.PublishLegacyClamp
		pol.NoScopeGuard = p.cfg.PublishNoScopeGuard
		pol.LibraryClaimHold = !p.cfg.PublishNoLibraryClaimHold
		pol.RegressionEvidence = !p.cfg.PublishNoRegressionEvidence
		pol.SupportBar = p.cfg.PublishSupportBar
	}
	return pol
}

// Publication outcomes, recorded on the automatic-review intent a run served.
// A skipped outcome means the PR was not in a publishable state (draft,
// closed, head moved) and the head may be reviewed again when it is.
const (
	publicationPosted        = "posted"
	publicationAlreadyPosted = "already_posted"
	publicationNotAllowed    = "not_allowed"
	publicationMuted         = "muted"
	publicationUnavailable   = "unavailable"
	publicationSkippedPrefix = "skipped: "
	publicationFailedPrefix  = "failed: "
	// publicationSkippedUnchangedPrefix settles a pushed head whose diff the
	// last automatic review already covered; the head is not owed a run.
	publicationSkippedUnchangedPrefix = "skipped: diff unchanged since "
)

// publishGitHubReview posts a completed review to the PR and reports what it
// posted; the report is nil when no round was attempted, and the outcome
// says why. The publish gate (publish_enabled_authors minus the opt-out
// list) is the only gate on posting: an automatic review of any other author
// stays on the dashboard, whatever auto_review_authors says. Best-effort by design: the review is already
// saved and visible on the dashboard, so any failure here is logged and
// never fails the run.
func (p *Poller) publishGitHubReview(ctx context.Context, pr github.PullRequest, sidecar []byte) (*publisher.Report, string) {
	return p.publishGitHubReviewWith(ctx, pr, sidecar, false)
}

// publishGitHubReviewWith is publishGitHubReview with draftOK, which lets a
// review the author asked for by mention post while the PR is still a draft.
func (p *Poller) publishGitHubReviewWith(ctx context.Context, pr github.PullRequest, sidecar []byte, draftOK bool) (*publisher.Report, string) {
	gate, err := p.publishGate()
	if err != nil {
		log.Printf("[PUBLISH] %s/%s#%d: read publish allowlist: %v", pr.Owner, pr.Repo, pr.Number, err)
		return nil, publicationFailedPrefix + "read publish allowlist"
	}
	if !gate.Allowed(pr.Author) {
		label := "author=" + pr.Author
		if gate.OptedOut(pr.Author) && p.authorAllowed(gate.enabled, pr.Author) {
			p.recordHygieneEvent(pr, health.ActionOptedOut, label)
			label += " reason=opted_out"
		}
		p.recordHygieneEvent(pr, health.ActionPublishDenied, label)
		return nil, publicationNotAllowed
	}
	ledger, ok := p.db.(publisher.Ledger)
	if !ok || p.ghClientConcrete == nil {
		log.Printf("[PUBLISH] %s/%s#%d: publication enabled but no ledger or GitHub client available", pr.Owner, pr.Repo, pr.Number)
		return nil, publicationUnavailable
	}
	pl, err := payload.Decode(sidecar)
	if err != nil {
		log.Printf("[PUBLISH] %s/%s#%d: sidecar unreadable: %v", pr.Owner, pr.Repo, pr.Number, err)
		return nil, publicationFailedPrefix + "sidecar unreadable"
	}
	previous, err := ledger.GetPublishedFindingsForPR(pr.Owner, pr.Repo, pr.Number)
	if err != nil {
		log.Printf("[PUBLISH] %s/%s#%d: load ledger: %v", pr.Owner, pr.Repo, pr.Number, err)
		return nil, publicationFailedPrefix + "load ledger"
	}
	// An API or legacy re-run of a reviewed commit must not post a second
	// round: it would repeat the comments and resolve rows with no code change.
	if !p.cfg.PublishRepublishSameCommit && publisher.HeadPublished(previous, pr.CommitSHA) {
		log.Printf("[PUBLISH] %s/%s#%d: skipped, head %s was already published", pr.Owner, pr.Repo, pr.Number, shortSHA(pr.CommitSHA))
		return nil, publicationAlreadyPosted
	}
	ghPR, _, err := p.ghClientConcrete.GetPR(ctx, pr.Owner, pr.Repo, pr.Number)
	if err != nil {
		log.Printf("[PUBLISH] %s/%s#%d: fetch pull request: %v", pr.Owner, pr.Repo, pr.Number, err)
		return nil, publicationFailedPrefix + "fetch pull request"
	}
	if ok, reason := publishTargetReady(ghPR.GetState(), ghPR.GetDraft() && !draftOK, ghPR.GetHead().GetSHA(), pr.CommitSHA); !ok {
		log.Printf("[PUBLISH] %s/%s#%d: skipped, %s", pr.Owner, pr.Repo, pr.Number, reason)
		return nil, publicationSkippedPrefix + reason
	}
	if muted, err := p.prMuted(ctx, pr.Owner, pr.Repo, pr.Number, ghPR.GetUser().GetID()); err != nil {
		log.Printf("[PUBLISH] %s/%s#%d: read mute: %v", pr.Owner, pr.Repo, pr.Number, err)
		return nil, publicationFailedPrefix + "read mute"
	} else if muted {
		log.Printf("[PUBLISH] %s/%s#%d: skipped, the author muted PRism on this PR", pr.Owner, pr.Repo, pr.Number)
		return nil, publicationMuted
	}
	comments, err := p.ghClientConcrete.ListReviewComments(ctx, pr.Owner, pr.Repo, pr.Number)
	if err != nil {
		log.Printf("[PUBLISH] %s/%s#%d: list review comments: %v", pr.Owner, pr.Repo, pr.Number, err)
		return nil, publicationFailedPrefix + "list review comments"
	}
	patches, files, err := p.ghClientConcrete.GetPRFilePatchesAndNames(ctx, pr.Owner, pr.Repo, pr.Number)
	if err != nil {
		log.Printf("[PUBLISH] %s/%s#%d: list file patches: %v", pr.Owner, pr.Repo, pr.Number, err)
		return nil, publicationFailedPrefix + "list file patches"
	}

	pol := p.publishPolicy()
	round := p.liveRound(pr, pl, comments, patches, previous, pol)
	round.PRBody = ghPR.GetBody()
	round.Changes = p.changeLookup(ctx, pr)
	round.DiffFiles = make(map[string]bool, len(files))
	for _, file := range files {
		round.DiffFiles[file] = true
	}
	pub := &publisher.Publisher{GH: ghPublishAdapter{p.ghClientConcrete}, Ledger: ledger, Policy: pol}
	if p.cfg.PublishJevDuplicateShadow {
		if client := jev.New(jev.Config{APIKey: p.cfg.OpenRouterAPIKey}); client != nil {
			pub.DuplicateShadow = client
		}
	}
	report, err := pub.Publish(ctx, round)
	if errors.Is(err, publisher.ErrHeadAlreadyPublished) {
		log.Printf("[PUBLISH] %s/%s#%d: skipped, head %s was published by a concurrent round", pr.Owner, pr.Repo, pr.Number, shortSHA(pr.CommitSHA))
		return nil, publicationAlreadyPosted
	}
	if err != nil {
		log.Printf("[PUBLISH] %s/%s#%d: %v", pr.Owner, pr.Repo, pr.Number, err)
		// Confidence is scored before the first write, so a failed round still
		// reports the number the sticky comment may already show.
		return &report, publicationFailedPrefix + "publish"
	}
	p.recordHygiene(pr, report.Hygiene)
	log.Printf("[PUBLISH] %s/%s#%d: summary=%d review=%d inline=%d annotations=%d still_open=%d fixed=%d confidence=%d threads_resolved=%d threads_unresolved=%d thread_failures=%d external_matched=%d external_replies=%d external_reply_failures=%d settled_on_github=%d",
		pr.Owner, pr.Repo, pr.Number, report.SummaryCommentID, report.ReviewID, report.InlinePosted, report.Annotations, report.StillOpen, report.Fixed, report.Confidence,
		report.ThreadsResolved, report.ThreadsUnresolved, report.ThreadResolveFailures, report.ExternalMatched, report.ExternalReplies, report.ExternalReplyFailures, report.SettledOnGitHub)
	return &report, publicationPosted
}

// maxComparesPerRound bounds the compare calls one publication round may
// make: rows keep their last-seen head until something fixes them, so a
// long-lived PR accumulates bases, and after a rebase every one of them
// fails. Bases past the cap read as unknown, which fixes nothing.
const maxComparesPerRound = 8

// changeLookup resolves the inter-push diff between a ledger row's last-seen
// head and the reviewed head through the GitHub compare API, once per base
// for the round. An unreliable compare (rebase, truncation, API failure)
// reads as unknown, so nothing is judged fixed from it.
func (p *Poller) changeLookup(ctx context.Context, pr github.PullRequest) func(base string) (publisher.ChangeSet, bool) {
	type answer struct {
		cs publisher.ChangeSet
		ok bool
	}
	cache := map[string]answer{}
	capped := false
	return func(base string) (publisher.ChangeSet, bool) {
		if hit, seen := cache[base]; seen {
			return hit.cs, hit.ok
		}
		if len(cache) >= maxComparesPerRound {
			if !capped {
				capped = true
				log.Printf("[PUBLISH] %s/%s#%d: more than %d distinct last-seen heads; the rest read as unchanged", pr.Owner, pr.Repo, pr.Number, maxComparesPerRound)
			}
			return publisher.ChangeSet{}, false
		}
		token := ""
		if p.ghClientConcrete != nil {
			token, _ = p.ghClientConcrete.CurrentToken(ctx)
		}
		var files []string
		var patches map[string]string
		var ok bool
		if p.compareFilesFn != nil {
			files, ok = p.compareFilesFn(ctx, pr.Owner, pr.Repo, base, pr.CommitSHA, token)
		} else {
			files, patches, ok = githubCompareChanges(ctx, pr.Owner, pr.Repo, base, pr.CommitSHA, token)
		}
		a := answer{ok: ok}
		if ok {
			a.cs.Files = make(map[string]bool, len(files))
			for _, f := range files {
				a.cs.Files[f] = true
			}
			// A compare that came with patch data carries hunks even when no
			// file had a patch, so a patch-less file proves nothing; a source
			// without patches at all leaves every absent finding open.
			if patches != nil {
				a.cs.Lines = make(map[string]map[int]bool, len(patches))
				a.cs.Hunks = make(map[string][]publisher.Hunk, len(patches))
				for f, patch := range patches {
					a.cs.Lines[f] = publisher.ChangedLines(patch)
					a.cs.Hunks[f] = publisher.ParseHunks(patch)
				}
			}
		}
		cache[base] = a
		return a.cs, a.ok
	}
}

// refreshPublishedSummary re-renders a PR's sticky summary from the stored
// review of its last published head, after the reply path dismissed a
// finding. It posts nothing new and passes the same publish gate as a round.
func (p *Poller) refreshPublishedSummary(ctx context.Context, owner, repo string, number int) error {
	ledger, ok := p.db.(publisher.Ledger)
	if !ok || p.ghClientConcrete == nil {
		return nil
	}
	previous, err := ledger.GetPublishedFindingsForPR(owner, repo, number)
	if err != nil {
		return fmt.Errorf("load ledger: %w", err)
	}
	head := ""
	for _, row := range previous {
		if row.Kind == db.PublishedKindSummary && row.CommentID != 0 {
			head = row.LastSeenSHA
		}
	}
	if head == "" {
		return nil
	}
	cached, err := p.db.GetPR(owner, repo, number)
	if err != nil {
		return fmt.Errorf("load pull request: %w", err)
	}
	if cached == nil {
		return nil
	}
	gate, err := p.publishGate()
	if err != nil {
		return fmt.Errorf("read publish allowlist: %w", err)
	}
	if !gate.Allowed(cached.Author) {
		return nil
	}
	ghPR, _, err := p.ghClientConcrete.GetPR(ctx, owner, repo, number)
	if err != nil {
		return fmt.Errorf("fetch pull request: %w", err)
	}
	if ok, reason := publishTargetReady(ghPR.GetState(), ghPR.GetDraft(), head, head); !ok {
		log.Printf("[PUBLISH] %s/%s#%d: summary refresh skipped, %s", owner, repo, number, reason)
		return nil
	}
	if muted, err := p.prMuted(ctx, owner, repo, number, ghPR.GetUser().GetID()); err != nil {
		return fmt.Errorf("read mute: %w", err)
	} else if muted {
		log.Printf("[PUBLISH] %s/%s#%d: summary refresh skipped, the author muted PRism on this PR", owner, repo, number)
		return nil
	}
	pl, err := p.loadReviewPayload(ctx, owner, repo, number, head)
	if err != nil {
		return err
	}
	comments, err := p.ghClientConcrete.ListReviewComments(ctx, owner, repo, number)
	if err != nil {
		return fmt.Errorf("list review comments: %w", err)
	}
	patches, err := p.ghClientConcrete.GetPRFilePatches(ctx, owner, repo, number)
	if err != nil {
		return fmt.Errorf("list file patches: %w", err)
	}
	pr := github.PullRequest{Owner: owner, Repo: repo, Number: number, CommitSHA: head, Author: cached.Author}
	pol := p.publishPolicy()
	round := p.liveRound(pr, *pl, comments, patches, previous, pol)
	round.PRBody = ghPR.GetBody()
	pub := &publisher.Publisher{GH: ghPublishAdapter{p.ghClientConcrete}, Ledger: ledger, Policy: pol}
	return pub.RefreshSummary(ctx, round)
}

// headPublished reports whether a publication round for this head already
// reached GitHub: every ledger row records the last head it was posted or
// refreshed for, and finding rows are written before the summary, so any
// match is evidence even when the round died before its summary. Without a
// ledger nothing is known, so nothing is assumed.
func (p *Poller) headPublished(owner, repo string, number int, head string) (bool, error) {
	ledger, ok := p.db.(publisher.Ledger)
	if !ok {
		return false, nil
	}
	rows, err := ledger.GetPublishedFindingsForPR(owner, repo, number)
	if err != nil {
		return false, err
	}
	for _, row := range rows {
		if strings.EqualFold(row.LastSeenSHA, head) {
			return true, nil
		}
	}
	return false, nil
}

// mergeConfidence is the score the dashboard stores for a completed review.
// The published report wins because Publish scores the dismissal-filtered,
// alias-rewritten round the sticky comment shows; it only counts once that
// comment exists, since Publish scores before its first GitHub write. A review
// that skipped or failed the publish is scored from the sidecar minus the
// ledger's concessions; aliases need GitHub's comments, so a reworded conceded
// finding can still count here.
func (p *Poller) mergeConfidence(pr github.PullRequest, published *publisher.Report, sidecar []byte) (int, error) {
	if published != nil && published.SummaryCommentID != 0 {
		return published.Confidence, nil
	}
	pl, err := payload.Decode(sidecar)
	if err != nil {
		return 0, fmt.Errorf("decode sidecar: %w", err)
	}
	return p.sidecarConfidence(pr, &pl)
}

func (p *Poller) sidecarConfidence(pr github.PullRequest, pl *payload.Payload) (int, error) {
	findings := pl.Findings
	if ledger, ok := p.db.(publisher.Ledger); ok {
		previous, err := ledger.GetPublishedFindingsForPR(pr.Owner, pr.Repo, pr.Number)
		if err != nil {
			return 0, fmt.Errorf("load ledger: %w", err)
		}
		findings = publisher.WithoutDismissed(findings, previous)
	}
	pol := p.publishPolicy()
	backed := make([]payload.Finding, 0, len(findings))
	for _, f := range findings {
		if publisher.HoldReason(f, pol) == "" {
			backed = append(backed, f)
		}
	}
	return publisher.Confidence(backed, pl.RequiredChecks != nil && pl.RequiredChecks.Violated > 0), nil
}

// storeMergeConfidence writes the score for the completed projection runID
// owns. A failure here is benign (the review itself is already saved) so it
// only warns.
func (p *Poller) storeMergeConfidence(runID string, pr github.PullRequest, confidence int, scoreErr error) {
	if scoreErr != nil {
		log.Printf("[REVIEWER] WARN: merge confidence for run %s skipped: %v", runID, scoreErr)
	} else if stored, setErr := p.db.SetPRMergeConfidence(pr.Owner, pr.Repo, pr.Number, runID, confidence); setErr != nil {
		log.Printf("[REVIEWER] WARN: merge confidence for run %s not stored: %v", runID, setErr)
	} else if !stored {
		log.Printf("[REVIEWER] WARN: merge confidence for run %s skipped, PR %d projection is owned by a newer run", runID, pr.Number)
	}
}
